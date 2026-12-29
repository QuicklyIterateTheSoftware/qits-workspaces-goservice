package lifecycle_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var ctx = context.Background()

func q(e *lt.Env) *store.Queries { return store.New(e.Service.DB) }

func slot(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	w, err := q(e).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func row(t *testing.T, e *lt.Env, id int64) store.Workspace {
	t.Helper()
	w, err := q(e).GetWorkspace(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

func refusal(t *testing.T, err error, status int, code string) *lifecycle.Refusal {
	t.Helper()
	r, ok := lifecycle.AsRefusal(err)
	if !ok || r.Status != status || r.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
	return r
}

func event(t *testing.T, e *lt.Env, name string) map[string]any {
	t.Helper()
	for _, ev := range e.Bus.Snapshot() {
		if ev.Name == name {
			raw, _ := json.Marshal(ev.Payload)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			return m
		}
	}
	t.Fatalf("no %s in %v", name, e.Names())
	return nil
}

func str(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// started runs a slot through its start until its lease is RUNNING and its
// daemon provisioned: the row is RUNNING.
func started(t *testing.T, e *lt.Env) (store.Workspace, leases.Lease) {
	t.Helper()
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	l := e.System.Last()
	target := uuid.NewString()
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.TargetID = target })
	e.Service.ReconcileLeases(ctx)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, w.ID), e.System.Lease(l.ID)
}

// pinnedImage is the image docker/Dockerfile's WORKSPACE_IMAGE line names,
// read from the file as the bump train edits it, with the domain filled in.
func pinnedImage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../docker/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if ref, ok := strings.CutPrefix(line, "ARG WORKSPACE_IMAGE="); ok {
			return strings.ReplaceAll(strings.TrimSpace(ref), "${QITS_DOMAIN}", lt.Domain)
		}
	}
	t.Fatal("docker/Dockerfile has no ARG WORKSPACE_IMAGE line")
	return ""
}

// A workspace launches the image docker/Dockerfile pins (qits-3931): the
// version config.Load reads from the embedded pin is the one in the lease.
func TestAWorkspaceLaunchesThePinnedImage(t *testing.T) {
	for _, name := range config.Required {
		t.Setenv(name, "x")
	}
	t.Setenv("QITS_DOMAIN", lt.Domain)
	t.Setenv(config.ImageVersionOverride, "")
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	e := lt.New(t, "")
	e.Service.Settings.ImageVersion = c.Lifecycle.ImageVersion
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	var req leases.CreateLease
	e.System.Snapshot(func(s *lt.System) { req = s.Created[0] })
	if want := pinnedImage(t); req.Spec.Image != want {
		t.Fatalf("launched %q, want the pin %q", req.Spec.Image, want)
	}
}

// A start asks qits-system for a WORKSPACE lease with the slot's spec, holds
// a fresh token, and leaves the row QUEUED with the lease's detail.
func TestStartAsksForALease(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	pid, err := e.Service.Start(ctx, w.ID)
	if err != nil || pid == "" {
		t.Fatalf("start: %q %v", pid, err)
	}
	var req leases.CreateLease
	e.System.Snapshot(func(s *lt.System) { req = s.Created[0] })
	id := strconv.FormatInt(w.ID, 10)
	if req.SlotType != leases.SlotWorkspace || req.OwnerRef != id || req.WorkKey != "ws-"+id ||
		req.ProjectID != "" || req.Priority != 0 {
		t.Fatalf("request: %+v", req)
	}
	env := req.Spec.Env
	want := map[string]string{
		"QITS_WORKSPACE_DAEMON_URL":           "wss://workspaces.qits." + lt.Domain + "/workspaces/daemon/" + id,
		"QITS_WORKSPACE_DAEMON_API_BASE_PATH": "/workspaces/container/" + id + "/",
		"QITS_WORKSPACE_DAEMON_PROJECT_ID":    lt.ProjectID,
		"QITS_WORKSPACE_DAEMON_REPO_NAME":     "invoices",
		"QITS_TOKEN":                          "qits_tok_1",
		"QITS_GIT_AUTH_HOST":                  "githost.qits." + lt.Domain,
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
	for _, k := range []string{"HOME", "CLAUDE_CONFIG_DIR", "BUILDKIT_HOST"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s is sent", k)
		}
	}
	if req.Spec.Image != pinnedImage(t) || req.Spec.User != "1000" ||
		req.Spec.Limits.Memory != "6g" || *req.Spec.Limits.OOMScoreAdj != 600 {
		t.Fatalf("spec: %+v %+v", req.Spec, req.Spec.Limits)
	}
	if req.Spec.Project != lt.ProjectID {
		t.Fatalf("spec project %q: the container would see every project's session files", req.Spec.Project)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || str(got.RuntimeError) != lt.QueuedDetail || got.QueuedAt == nil ||
		got.LeaseID == nil || got.LeaseID.String() != e.System.Last().ID || str(got.CommissionedToken) != "qits_tok_1" {
		t.Fatalf("row: %+v", got)
	}
	if e.Tokens.Projects[0] != lt.ProjectID {
		t.Fatalf("token project: %v", e.Tokens.Projects)
	}
	if a, _ := e.Service.ActiveProcess(ctx, w.ID); a != pid {
		t.Fatalf("active process %q, want %q", a, pid)
	}
	p, _ := e.Service.Processes.Find(pid)
	frames, _ := p.Frames()
	var lines []string
	for _, f := range frames {
		if f.Kind == "line" {
			lines = append(lines, f.Line)
		}
	}
	if !slices.Equal(lines, []string{"Asking for a workspace slot.", "Waiting: " + lt.QueuedDetail}) {
		t.Fatalf("lines: %q", lines)
	}
	// A second start joins the first.
	if again, err := e.Service.Start(ctx, w.ID); err != nil || again != pid {
		t.Fatalf("a second start: %q %v", again, err)
	}
}

// A new lease carries the platform CA bundle held at its start, as Java's RunnerWorkspaceSpecs
// does (qits-2634); with none held the variable is left out.
func TestALeaseCarriesTheTrustAnchors(t *testing.T) {
	e := lt.New(t, "")
	bundle := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	held := ""
	e.Service.TrustAnchors = func() string { return held }
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.System.Last().Spec.Env["QITS_TRUST_ANCHORS"]; ok {
		t.Fatal("sent with no bundle held")
	}
	held = bundle
	other := slot(t, e)
	if _, err := e.Service.Start(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.System.Last().Spec.Env["QITS_TRUST_ANCHORS"]; got != bundle {
		t.Fatalf("QITS_TRUST_ANCHORS = %q", got)
	}
}

// A lease granted and then RUNNING moves the row through PROVISIONING; the
// daemon's report makes it RUNNING and announces WorkspaceStarted.
func TestALeaseRunsTheWorkspace(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	pid, _ := e.Service.Start(ctx, w.ID)
	l := e.System.Last()
	target := uuid.NewString()
	e.System.Set(l.ID, leases.StateGranted, func(l *leases.Lease) { l.TargetID = target; l.Detail = "pulling the image" })
	e.Service.ReconcileLeases(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.TargetID == nil || got.TargetID.String() != target ||
		str(got.RuntimeError) != "pulling the image" || got.QueuedAt != nil {
		t.Fatalf("granted: %+v", got)
	}
	e.System.Set(l.ID, leases.StateRunning)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.RuntimeError != nil {
		t.Fatalf("running, awaiting the daemon: %+v", got)
	}
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.ProvisionLine(w.ID, "cloning")
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	eventually(t, "WorkspaceStarted", func() bool { return slices.Contains(e.Names(), "WorkspaceStarted") })
	if p := event(t, e, "WorkspaceStarted"); p["workspaceId"] != strconv.FormatInt(w.ID, 10) ||
		p["repositoryId"] != lt.RepoID || p["repoName"] != "invoices" {
		t.Fatalf("payload: %v", p)
	}
	p, _ := e.Service.Processes.Find(pid)
	eventually(t, "the process is done", func() bool { done, ok := p.Done(); return done && ok })
}

// A daemon that never dials home fails the row, saying so.
func TestADaemonThatNeverDialsFailsTheRow(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	e.System.Set(e.System.Last().ID, leases.StateRunning)
	e.Service.ReconcileLeases(ctx)
	eventually(t, "FAILED", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() })
	if got := str(row(t, e, w.ID).RuntimeError); got != "no workspace-daemon dialed home within 2000ms" {
		t.Fatalf("error: %s", got)
	}
	eventually(t, "WorkspaceFailed", func() bool { return slices.Contains(e.Names(), "WorkspaceFailed") })
}

// A daemon whose self-provision fails fails the row with its message.
func TestAFailedSelfProvisionFailsTheRow(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	e.System.Set(e.System.Last().ID, leases.StateRunning)
	e.Service.ReconcileLeases(ctx)
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, false, "clone failed")
	eventually(t, "FAILED", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() })
	if got := str(row(t, e, w.ID).RuntimeError); got != "workspace-daemon self-provision failed: clone failed" {
		t.Fatalf("error: %s", got)
	}
}

// A RUNNING lease this process did not start (a restart) says that the container runs, and nothing of the
// checkout: the row is RUNNING once the daemon says so (qits-5566).
func TestAnUnexpectedRunningLeaseWaitsForItsDaemon(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	l := leases.Lease{ID: uuid.NewString(), OwnerApp: lifecycle.OwnerApp, OwnerRef: strconv.FormatInt(w.ID, 10),
		State: leases.StateRunning, RequestedAt: time.Now()}
	e.System.Add(l)
	id := uuid.MustParse(l.ID)
	now := time.Now()
	tok := "t1"
	if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: apigen.WorkspaceStatusActive.String(),
		RuntimeStatus: apigen.WorkspaceRuntimeStatusQueued.String(), LeaseID: &id, QueuedAt: &now, CommissionedTokenID: &tok}); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.QueuedAt != nil {
		t.Fatalf("row: %+v", got)
	}
	if slices.Contains(e.Names(), "WorkspaceStarted") {
		t.Fatalf("events: %v", e.Names())
	}
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
	if !slices.Contains(e.Names(), "WorkspaceStarted") {
		t.Fatalf("events: %v", e.Names())
	}
}

// A deployment with no public domain fails the start before any lease.
func TestNoPublicDomainFailsTheStart(t *testing.T) {
	e := lt.New(t, "")
	e.Service.Settings.Domain = "localhost"
	w := slot(t, e)
	pid, err := e.Service.Start(ctx, w.ID)
	if err != nil || pid == "" {
		t.Fatalf("start: %v", err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != "EDGE_PLANE_UNCONFIGURED: QITS_DOMAIN 'localhost' is not a public domain" {
		t.Fatalf("row: %+v %s", got, str(got.RuntimeError))
	}
	if len(e.System.Leases) != 0 || len(e.Tokens.Minted) != 0 {
		t.Fatal("a lease or a token was asked for")
	}
	if p := event(t, e, "WorkspaceFailed"); !strings.HasPrefix(p["runtimeError"].(string), "EDGE_PLANE_UNCONFIGURED") {
		t.Fatalf("payload: %v", p)
	}
	p, _ := e.Service.Processes.Find(pid)
	if done, ok := p.Done(); !done || ok {
		t.Fatal("the process did not fail")
	}
}

// No token, no lease: the row FAILED with WORKSPACE_TOKEN_UNAVAILABLE.
func TestNoTokenFailsTheStart(t *testing.T) {
	e := lt.New(t, "")
	e.Tokens.Fail = errors.New("qits-idp answered 503")
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != "WORKSPACE_TOKEN_UNAVAILABLE: qits-idp answered 503" {
		t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// While qits-projects cannot tell the project's UUID a start fails as it does without qits-idp, never as
// one whose project is unknown, and the next one works. What needs no UUID goes on (qits-4950).
func TestAStartWaitsForTheProjectAndNothingElseDoes(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	e.Repos.ProjectsDown = true
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.HasPrefix(str(got.RuntimeError), "WORKSPACE_TOKEN_UNAVAILABLE: ") ||
		got.CommissionedTokenID != nil || got.LeaseID != nil || len(e.Tokens.Minted) != 0 {
		t.Fatalf("row %+v %s", got, str(got.RuntimeError))
	}
	if list, err := e.Service.List(ctx, lt.RepoID); err != nil || len(list) != 1 {
		t.Errorf("the list: %+v %v", list, err)
	}
	if project, found, err := e.Service.ProjectOf(ctx, w.ID); project != "billing" || !found || err != nil {
		t.Errorf("a desk is told the project %q %v %v", project, found, err)
	}
	other, err := e.Service.CreateSlot(ctx, lt.RepoID)
	if err != nil {
		t.Errorf("a new slot: %v", err)
	} else if err := e.Service.Discard(ctx, other.ID, ""); err != nil {
		t.Errorf("a discard: %v", err)
	}
	e.Repos.ProjectsDown = false
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got, asked := row(t, e, w.ID), e.System.Last(); got.LeaseID == nil || got.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() || asked.Spec.Project != lt.ProjectID {
		t.Fatalf("the next start: %+v %s", got, str(got.RuntimeError))
	}
}

// No project, no lease (qits-4739): the row FAILED says so, the token is given
// back, and a start works again once the githost names the project.
func TestARepositoryWithoutAProjectGetsNoLease(t *testing.T) {
	for _, project := range []string{"", "no-project-id"} {
		e := lt.New(t, "")
		w := slot(t, e)
		repo := e.Repos.Byid[lt.RepoID]
		known := repo.ProjectID
		repo.ProjectID = project
		e.Repos.Byid[lt.RepoID] = repo
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		got := row(t, e, w.ID)
		if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.HasPrefix(str(got.RuntimeError), "WORKSPACE_PROJECT_UNKNOWN: ") ||
			!strings.Contains(str(got.RuntimeError), lt.RepoID) || got.CommissionedTokenID != nil || got.LeaseID != nil {
			t.Fatalf("project %q: row %+v %s", project, got, str(got.RuntimeError))
		}
		e.System.Snapshot(func(s *lt.System) {
			if len(s.Created) != 0 {
				t.Fatalf("project %q: asked for %+v", project, s.Created)
			}
		})
		if !slices.Contains(e.Tokens.DeletedIDs(), e.Tokens.Minted[0].ID) {
			t.Fatalf("project %q: the token was kept", project)
		}
		repo.ProjectID = known
		e.Repos.Byid[lt.RepoID] = repo
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.System.Last(); got.Spec == nil || got.Spec.Project != known {
			t.Fatalf("project %q: no lease once the project is known: %+v", project, got)
		}
	}
}

// qits-system refusing the lease for good fails the row TARGET_REFUSED and
// gives the token back.
func TestAPermanentRefusalFailsTheRow(t *testing.T) {
	e := lt.New(t, "")
	e.System.RefuseCreate = &lt.Refusal{Status: 403, Code: "NOT_A_TENANT", Message: "qits-workspaces-goservice may lease no slot"}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != "TARGET_REFUSED: qits-workspaces-goservice may lease no slot" ||
		got.CommissionedTokenID != nil {
		t.Fatalf("row: %+v %s", got, str(got.RuntimeError))
	}
	if !slices.Contains(e.Tokens.DeletedIDs(), e.Tokens.Minted[0].ID) {
		t.Fatal("the token was kept")
	}
}

// A qits-system that cannot be asked is 409 TARGET_UNAVAILABLE; the row
// stays STOPPED and says why.
func TestAnUnreachableSystemIs409(t *testing.T) {
	e := lt.New(t, lt.DownURL(t))
	w := slot(t, e)
	_, err := e.Service.Start(ctx, w.ID)
	r := refusal(t, err, 409, "TARGET_UNAVAILABLE")
	want := "Workspace " + strconv.FormatInt(w.ID, 10) + " cannot start: qits-system did not take the lease call (qits-system could not be asked: Connection refused)"
	if r.Message != want {
		t.Fatalf("message %q", r.Message)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil ||
		str(got.RuntimeError) != "TARGET_UNAVAILABLE: qits-system could not be asked: Connection refused" {
		t.Fatalf("row: %+v %s", got, str(got.RuntimeError))
	}
}

// A refusal that may clear (409) is TARGET_UNAVAILABLE too.
func TestAConflictIs409(t *testing.T) {
	e := lt.New(t, "")
	e.System.RefuseCreate = &lt.Refusal{Status: 409, Code: "LEASE_EXISTS", Message: "a live lease holds the owner ref"}
	w := slot(t, e)
	_, err := e.Service.Start(ctx, w.ID)
	if r := refusal(t, err, 409, "TARGET_UNAVAILABLE"); !strings.HasSuffix(r.Message, "(a live lease holds the owner ref)") {
		t.Fatalf("message %q", r.Message)
	}
}

// An exited container stops the row, ends its lease and announces
// WorkspaceStopped naming the slot's live agents.
func TestAnExitedLeaseStopsTheRow(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	agent := agentOn(t, e, w.ID, true)
	code := 137
	e.System.Set(l.ID, leases.StateExited, func(l *leases.Lease) { l.ExitCode = &code })
	e.Service.ReconcileLeases(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil {
		t.Fatalf("row: %+v", got)
	}
	if ends := e.System.EndsOf(l.ID); !slices.Contains(ends, "the container exited, so its lease ends") {
		t.Fatalf("ends: %v", ends)
	}
	p := event(t, e, "WorkspaceStopped")
	if p["reason"] != "the container exited with code 137" || p["affectedAgentIds"].([]any)[0] != agent.String() {
		t.Fatalf("payload: %v", p)
	}
	e.Agents.Read(func(a *lt.Agents) {
		if len(a.Stopped) != 1 || a.Kicks == 0 {
			t.Fatalf("agents: %+v", a)
		}
	})
}

// A failed lease fails the row with its detail.
func TestAFailedLeaseFailsTheRow(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	e.System.Set(l.ID, leases.StateFailed, func(l *leases.Lease) { l.Detail = "image pull failed" })
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != "image pull failed" {
		t.Fatalf("row: %+v", got)
	}
	if ends := e.System.EndsOf(l.ID); !slices.Contains(ends, "the target failed the lease") {
		t.Fatalf("ends: %v", ends)
	}
}

// The OOM killer's rise is told to the slot's live agents, once.
func TestAnOOMRiseIsToldToTheAgents(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	agent := agentOn(t, e, w.ID, true)
	kills := int64(2)
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.OOMKills = &kills; l.OOMScope = "LEASE" })
	e.Service.ReconcileLeases(ctx)
	e.Service.ReconcileLeases(ctx)
	got := row(t, e, w.ID)
	if got.OomKills == nil || *got.OomKills != 2 || str(got.OomScope) != "LEASE" {
		t.Fatalf("row: %+v", got)
	}
	e.Agents.Read(func(a *lt.Agents) {
		said := a.Delivered[agent.String()]
		if len(said) != 1 || !strings.HasPrefix(said[0], "fyi: the OOM killer took 2 process(es) in your workspace on ") {
			t.Fatalf("delivered: %v", said)
		}
	})
}

func agentOn(t *testing.T, e *lt.Env, rowID int64, withCommand bool) uuid.UUID {
	t.Helper()
	return e.Agent(t, uuid.New(), rowID, "contract-00000001-9", withCommand)
}

// Stop ends the lease naming who, writes the row STOPPED and announces it.
func TestStopEndsTheLease(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	e.System.Ending = -1
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if ends := e.System.EndsOf(l.ID); !slices.Equal(ends, []string{"stop-container by alice"}) {
		t.Fatalf("ends: %v", ends)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.LeaseID == nil {
		t.Fatalf("row: %+v", got)
	}
	if p := event(t, e, "WorkspaceStopped"); p["stoppedBy"] != "alice" || p["reason"] != "stop-container by alice" {
		t.Fatalf("payload: %v", p)
	}
	// The lease's ENDED later clears it off the row and announces nothing more.
	e.System.Set(l.ID, leases.StateEnded)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.LeaseID != nil || got.TargetID != nil {
		t.Fatalf("after ENDED: %+v", got)
	}
	n := 0
	for _, name := range e.Names() {
		if name == "WorkspaceStopped" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("WorkspaceStopped %d times", n)
	}
}

// A 404 for a lease that qits-system still lists is no end of it: a wrong path, or another version. The
// workspace keeps its state, its lease and its token, and the stop works once qits-system does (qits-4382).
func TestA404ForAListedLeaseEndsNothing(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetPause(e.Service, 10*time.Millisecond)
	w, l := started(t, e)
	before := row(t, e, w.ID)
	e.System.Misroute(true)
	if r := refusal(t, e.Service.Stop(ctx, w.ID, "alice"), 409, "TARGET_UNAVAILABLE"); !strings.Contains(r.Message, "qits-system answered 404") {
		t.Fatalf("message %q", r.Message)
	}
	refusal(t, e.Service.Delete(ctx, w.ID, "alice"), 409, "TARGET_UNAVAILABLE")
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.LeaseID == nil || got.LeaseID.String() != l.ID ||
		got.CommissionedTokenID == nil || *got.CommissionedTokenID != *before.CommissionedTokenID {
		t.Fatalf("row: %+v", got)
	}
	e.System.Misroute(false)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("row: %+v", got)
	}
}

// A resolved workspace's lease that answered such a 404 is let go by the reconcile, not forgotten.
func TestADiscardedWorkspacesListedLeaseIsEndedLater(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	e.System.Misroute(true)
	if err := e.Service.Discard(ctx, w.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.LeaseID == nil {
		t.Fatal("a lease qits-system still lists was taken as ended")
	}
	e.System.Misroute(false)
	e.Service.ReconcileLeases(ctx)
	e.Service.ReconcileLeases(ctx)
	if got := e.System.Lease(l.ID); got.State.Live() && got.State != leases.StateEnding {
		t.Fatalf("the lease was never ended: %+v", got)
	}
}

// A lease qits-system does not hold any more ends the workspace, as before.
func TestAStopOfAForgottenLeaseStops(t *testing.T) {
	for name, do := range map[string]func(*lt.Env, int64) error{
		"stop":   func(e *lt.Env, id int64) error { return e.Service.Stop(ctx, id, "alice") },
		"delete": func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
	} {
		e := lt.New(t, "")
		w, _ := started(t, e)
		e.System.Snapshot(func(s *lt.System) { s.Leases = nil })
		if err := do(e, w.ID); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := row(t, e, w.ID)
		if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.LeaseID != nil || got.CommissionedTokenID != nil {
			t.Fatalf("%s: row %+v", name, got)
		}
	}
}

// A stop qits-system cannot be asked about is 409 "cannot stop".
func TestStopWithoutSystemIs409(t *testing.T) {
	e := lt.New(t, lt.DownURL(t))
	w := slot(t, e)
	id := uuid.New()
	if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: apigen.WorkspaceStatusActive.String(),
		RuntimeStatus: apigen.WorkspaceRuntimeStatusRunning.String(), LeaseID: &id}); err != nil {
		t.Fatal(err)
	}
	err := e.Service.Stop(ctx, w.ID, "alice")
	if r := refusal(t, err, 409, "TARGET_UNAVAILABLE"); !strings.Contains(r.Message, "cannot stop: ") {
		t.Fatalf("message %q", r.Message)
	}
}

// Delete waits for the lease to end, purges the work volume and clears the
// row, which stays ACTIVE.
func TestDeletePurgesTheVolume(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetPause(e.Service, 10*time.Millisecond)
	w, l := started(t, e)
	e.System.Ending = 3
	if err := e.Service.Delete(ctx, w.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	if ends := e.System.EndsOf(l.ID); !slices.Equal(ends, []string{"delete-container by bob"}) {
		t.Fatalf("ends: %v", ends)
	}
	e.System.Snapshot(func(s *lt.System) {
		if !slices.Equal(s.Purged, []string{"ws-" + strconv.FormatInt(w.ID, 10)}) {
			t.Fatalf("purged: %v", s.Purged)
		}
	})
	got := row(t, e, w.ID)
	if got.Status != apigen.WorkspaceStatusActive.String() || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.LeaseID != nil ||
		got.TargetID != nil || got.CommissionedTokenID != nil {
		t.Fatalf("row: %+v", got)
	}
}

// A volume still in use is 504; a lease that will not end is 504 too.
func TestDeleteTimesOut(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	e.System.PurgeConflict = true
	refusal(t, e.Service.Delete(ctx, w.ID, ""), 504, "TARGET_TIMEOUT")

	e2 := lt.New(t, "")
	lifecycle.SetPause(e2.Service, time.Millisecond)
	w2, _ := started(t, e2)
	e2.System.Ending = -1
	start := time.Now()
	lifecycle.SetClock(e2.Service, func() time.Time { return time.Now().Add(time.Since(start) * 1000) })
	err := e2.Service.Delete(ctx, w2.ID, "")
	if r := refusal(t, err, 504, "TARGET_TIMEOUT"); !strings.Contains(r.Message, "did not finish ending in time") {
		t.Fatalf("message %q", r.Message)
	}
}

// Recreate refuses while an agent's worktrees cannot be checked, and
// otherwise deletes and starts afresh with a new lease.
func TestRecreate(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	agent := agentOn(t, e, w.ID, true)
	e.Daemons.Disconnect(w.ID)
	_, err := e.Service.Recreate(ctx, w.ID, "", "alice")
	r := refusal(t, err, 400, "AGENT_DAEMON_UNREACHABLE")
	want := "Cannot recreate workspace '" + w.WorkspaceID + "': its daemon cannot be asked whether the worktrees of agent " +
		agent.String() + " (work item contract-00000001-9) (the daemon is not connected) hold unpushed work. Wait for the daemon to connect, or discard the agent, first."
	if r.Message != want {
		t.Fatalf("message:\n%s\nwant\n%s", r.Message, want)
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID})
	e.Daemons.Answers = map[string]lifecycle.CleanupAnswer{agent.String(): {Found: true, Check: lifecycle.CleanupCheck{
		Dirty: []string{"invoices"}, Unpushed: []lifecycle.Unpushed{{Repository: "invoices", Branch: "ticket/x", Commits: 2}}}}}
	_, err = e.Service.Recreate(ctx, w.ID, "", "alice")
	if r := refusal(t, err, 400, "AGENT_HAS_LEFTOVER_WORK"); !strings.Contains(r.Message, "uncommitted changes in invoices; 2 unpushed commit(s) in invoices on ticket/x") {
		t.Fatalf("message %q", r.Message)
	}
	e.Daemons.Answers = nil
	done, err := e.Service.Recreate(ctx, w.ID, "", "alice")
	if err != nil || done.ProcessID == "" || done.RequestedAt != nil {
		t.Fatalf("recreate: %v", err)
	}
	if ends := e.System.EndsOf(l.ID); !slices.Equal(ends, []string{"recreate by alice"}) {
		t.Fatalf("ends: %v", ends)
	}
	got := row(t, e, w.ID)
	if got.LeaseID == nil || got.LeaseID.String() == l.ID || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() {
		t.Fatalf("row: %+v", got)
	}
}

// Discard abandons the row, gives its token back, ends its lease, and the
// ENDED purges its volume.
func TestDiscardReleasesTheLease(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	token := str(row(t, e, w.ID).CommissionedTokenID)
	resolved := int64(0)
	e.Service.OnResolved = func(_ context.Context, id int64) { resolved = id }
	e.System.Ending = 0
	if err := e.Service.Discard(ctx, w.ID, "Abandoned from the slot page."); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.Status != apigen.WorkspaceStatusAbandoned.String() || got.ResolvedAt == nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
		str(got.Result) != "Abandoned from the slot page." || got.CommissionedTokenID != nil || got.LeaseID != nil {
		t.Fatalf("row: %+v", got)
	}
	if !slices.Contains(e.Tokens.DeletedIDs(), token) || resolved != w.ID {
		t.Fatal("token kept, or resolution not told")
	}
	if ends := e.System.EndsOf(l.ID); !slices.Equal(ends, []string{"released: workspace resolved"}) {
		t.Fatalf("ends: %v", ends)
	}
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Purged) != 1 {
			t.Fatalf("purged: %v", s.Purged)
		}
	})
	evs, _ := q(e).ListWorkspaceEvents(ctx, w.ID)
	if len(evs) != 1 || evs[0].Type != apigen.WorkspaceEventTypeAbandoned.String() {
		t.Fatalf("events: %+v", evs)
	}
	if _, err := e.Service.Get(ctx, w.ID); err == nil {
		t.Fatal("a resolved row is still served")
	}
}

// The reconcile reads a lease qits-system no longer holds as ENDED, and ends
// the leases no row names once they are older than two minutes.
func TestReconcile(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	gone := uuid.New()
	if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: apigen.WorkspaceStatusActive.String(),
		RuntimeStatus: apigen.WorkspaceRuntimeStatusRunning.String(), LeaseID: &gone}); err != nil {
		t.Fatal(err)
	}
	old := leases.Lease{ID: uuid.NewString(), OwnerRef: "999", State: leases.StateRunning, RequestedAt: time.Now().Add(-3 * time.Minute)}
	young := leases.Lease{ID: uuid.NewString(), OwnerRef: "998", State: leases.StateQueued, RequestedAt: time.Now()}
	e.System.Add(old)
	e.System.Add(young)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.LeaseID != nil {
		t.Fatalf("row: %+v", got)
	}
	if ends := e.System.EndsOf(old.ID); !slices.Equal(ends, []string{"orphan: no workspace row names it"}) {
		t.Fatalf("old: %v", ends)
	}
	if ends := e.System.EndsOf(young.ID); len(ends) != 0 {
		t.Fatalf("young: %v", ends)
	}
}

// A live row with no lease and no daemon is STOPPED after the grace.
func TestLeaselessRowsStopAfterTheGrace(t *testing.T) {
	e := lt.New(t, "")
	now := time.Now()
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	w := slot(t, e)
	kept := slot(t, e)
	for _, id := range []int64{w.ID, kept.ID} {
		if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: id, Status: apigen.WorkspaceStatusActive.String(),
			RuntimeStatus: apigen.WorkspaceRuntimeStatusRunning.String()}); err != nil {
			t.Fatal(err)
		}
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: kept.ID})
	e.Service.ReconcileLeases(ctx)
	if row(t, e, w.ID).RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatal("stopped before the grace")
	}
	now = now.Add(5*time.Minute + time.Second)
	e.Service.ReconcileLeases(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || str(got.RuntimeError) !=
		"the container is gone: the workspace holds no lease and no workspace-daemon has connected for 5m" {
		t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	if row(t, e, kept.ID).RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatal("a row with a live daemon was stopped")
	}
}

// The lease listener applies this service's WORKSPACE leases and selects no
// other owner's.
func TestTheLeaseListener(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	l := e.System.Last()
	var lease eventstream.Listener
	for _, x := range e.Service.Listeners() {
		if x.ConsumerID == lifecycle.LeaseListenerID {
			lease = x
		}
	}
	frame := func(owner, slotType, leaseID, state string) eventstream.Frame {
		raw, _ := json.Marshal(map[string]any{"leaseId": leaseID, "ownerApp": owner, "ownerRef": "x",
			"slotType": slotType, "targetId": uuid.NewString(), "state": state})
		return eventstream.Frame{ID: uuid.NewString(), Name: "TargetLeaseChanged", Payload: string(raw), OccurredAt: time.Now()}
	}
	for _, f := range []eventstream.Frame{
		frame("qits-workspaces", "WORKSPACE", l.ID, "GRANTED"),
		frame(lifecycle.OwnerApp, "CI", l.ID, "GRANTED"),
		frame(lifecycle.OwnerApp, "ADHOC", l.ID, "GRANTED"),
	} {
		if lease.Selects(f) {
			t.Fatalf("selected %s", f.Payload)
		}
	}
	bad := frame(lifecycle.OwnerApp, "WORKSPACE", "not-a-uuid", "GRANTED")
	if err := lease.Handle(ctx, nil, bad); err != nil {
		t.Fatal(err)
	}
	f := frame(lifecycle.OwnerApp, "WORKSPACE", l.ID, "GRANTED")
	if !lease.Selects(f) {
		t.Fatal("own lease not selected")
	}
	if err := lease.Handle(ctx, nil, f); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("row: %+v", got)
	}
}

// Sign-ins: an ABSENT harness is held since it was first seen, an older
// report changes nothing, and the reconcile follows the target list.
func TestLogins(t *testing.T) {
	e := lt.New(t, "")
	var login eventstream.Listener
	for _, x := range e.Service.Listeners() {
		if x.ConsumerID == lifecycle.LoginListenerID {
			login = x
		}
	}
	target := uuid.NewString()
	send := func(claude, at string) {
		raw, _ := json.Marshal(map[string]any{"targetId": target, "targetName": "node-1", "claude": claude, "kimi": "PRESENT", "checkedAt": at})
		if err := login.Handle(ctx, nil, eventstream.Frame{ID: uuid.NewString(), Name: "TargetLoginChanged", Payload: string(raw), OccurredAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	send("ABSENT", "2026-01-01T00:00:10Z")
	a, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessClaude.String())
	if !ok || a.TargetName != "node-1" || a.Harness != "claude" || !a.Since.Equal(time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)) {
		t.Fatalf("absence: %+v %v", a, ok)
	}
	send("PRESENT", "2026-01-01T00:00:05Z") // older: ignored
	if _, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessClaude.String()); !ok {
		t.Fatal("an older report changed it")
	}
	if _, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessKimi.String()); ok {
		t.Fatal("kimi absent")
	}
	if _, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessAgy.String()); ok {
		t.Fatal("agy absent: a report without the agy field is UNKNOWN, not ABSENT")
	}
	// An explicit agy=ABSENT on TargetLoginChanged is recorded under "agy".
	rawAgy, _ := json.Marshal(map[string]any{"targetId": target, "targetName": "node-1", "claude": "ABSENT", "kimi": "PRESENT", "agy": "ABSENT", "checkedAt": "2026-01-01T00:00:20Z"})
	if err := login.Handle(ctx, nil, eventstream.Frame{ID: uuid.NewString(), Name: "TargetLoginChanged", Payload: string(rawAgy), OccurredAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	a, ok = e.Service.Logins().Absent(target, apigen.AgentHarnessAgy.String())
	if !ok || a.TargetName != "node-1" || a.Harness != "agy" || !a.Since.Equal(time.Date(2026, 1, 1, 0, 0, 20, 0, time.UTC)) {
		t.Fatalf("agy absence: %+v %v", a, ok)
	}
	// ReconcileLogins reads Login.Agy from qits-system's target list too.
	checkedAt := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	e.System.Snapshot(func(s *lt.System) {
		s.Targets = []leases.Target{{ID: target, Name: "node-1", Login: &leases.Login{Claude: "PRESENT", Kimi: "PRESENT", Agy: "ABSENT", CheckedAt: &checkedAt}}}
	})
	e.Service.ReconcileLogins(ctx)
	if _, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessClaude.String()); ok {
		t.Fatal("claude still absent after reconcile PRESENT")
	}
	if a, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessAgy.String()); !ok || a.Harness != "agy" || !a.Since.Equal(time.Date(2026, 1, 1, 0, 0, 20, 0, time.UTC)) {
		t.Fatalf("agy absence after reconcile: %+v %v", a, ok)
	}
	e.System.Snapshot(func(s *lt.System) { s.Targets = nil })
	e.Service.ReconcileLogins(ctx)
	if _, ok := e.Service.Logins().Absent(target, apigen.AgentHarnessAgy.String()); ok {
		t.Fatal("a target gone from the list still counts")
	}
	e.Agents.Read(func(a *lt.Agents) {
		if a.Logins != 4 {
			t.Fatalf("logins changed %d times", a.Logins)
		}
	})
}

// A workspace says the name of its target once qits-system has told it, and the new one after a rename.
func TestAWorkspaceNamesItsTarget(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	named := func(want string) {
		t.Helper()
		got, err := e.Service.Get(ctx, w.ID)
		if target := row(t, e, w.ID).TargetID; err != nil || target == nil || got.TargetName != want {
			t.Fatalf("target %v %q (%v), want the name %q", target, got.TargetName, err, want)
		}
	}
	named("")
	for _, name := range []string{"node-1", "node-one"} {
		e.System.Snapshot(func(s *lt.System) { s.Targets = []leases.Target{{ID: strings.ToUpper(l.TargetID), Name: name}} })
		e.Service.ReconcileLogins(ctx)
		named(name)
	}
}

// A RUNNING lease with stale resolvers on an idle slot is refreshed once per
// generation; a busy slot is left for the next pass.
func TestStaleResolversAreRefreshed(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.ResolversStale = true })
	e.Daemons.Disconnect(w.ID)
	pass := e.Service.RefreshStale(ctx)
	if !slices.Equal(pass.Refreshed, []int64{w.ID}) {
		t.Fatalf("pass: %+v", pass)
	}
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.ResolversStale = true })
	if pass := e.Service.RefreshStale(ctx); len(pass.Refreshed) != 0 {
		t.Fatalf("refreshed again within the cooldown: %+v", pass)
	}
	agentOn(t, e, w.ID, true)
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.Generation += 5 })
	if pass := e.Service.RefreshStale(ctx); !slices.Equal(pass.Busy, []int64{w.ID}) {
		t.Fatalf("a slot whose agent cannot be checked: %+v", pass)
	}
}

// The commission reconcile deletes old workspace tokens no live row or agent
// holds.
func TestReapTokens(t *testing.T) {
	e := lt.New(t, "")
	w, _ := started(t, e)
	held := str(row(t, e, w.ID).CommissionedTokenID)
	old := time.Now().Add(-time.Hour)
	young := time.Now()
	e.Tokens.Held = []lifecycle.TokenView{
		{TokenID: held, ContextKind: "workspace", CreatedAt: &old},
		{TokenID: "stray", ContextKind: "workspace", CreatedAt: &old},
		{TokenID: "stray-admin", ContextKind: "workspace-admin", CreatedAt: &old},
		{TokenID: "fresh", ContextKind: "workspace", CreatedAt: &young},
		{TokenID: "other", ContextKind: "ci-run", CreatedAt: &old},
		{TokenID: "undated", ContextKind: "workspace"}, // it may be a start's, not on its row yet (qits-4380)
	}
	if n := e.Service.ReapTokens(ctx); n != 2 || !slices.Contains(e.Tokens.DeletedIDs(), "stray") || !slices.Contains(e.Tokens.DeletedIDs(), "stray-admin") {
		t.Fatalf("reaped %d: %v", n, e.Tokens.DeletedIDs())
	}
}

// List and Get answer the rows as the Java DTO, with the daemon's facts
// while the row is RUNNING.
func TestListAndGet(t *testing.T) {
	e := lt.New(t, "")
	w, _ := started(t, e)
	built := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := built.Add(time.Hour)
	activity := "BUSY"
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: built, Version: "1", BuildTime: &built, Activity: &activity})
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: 9999, ConnectedAt: built, Version: "2", BuildTime: &newer})
	got, err := e.Service.Get(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Placement.String() != "TARGET" || got.Admin || str(got.RepositoryMainBranch) != "master" || got.DaemonOutdated == nil ||
		!*got.DaemonOutdated || got.AgentActivity.String() != "BUSY" || str(got.DaemonVersion) != "1" {
		t.Fatalf("dto: %+v", got)
	}
	if _, err := e.Service.List(ctx, "no-such-repo"); err == nil || err.Error() != "Repository not found: no-such-repo" {
		t.Fatalf("an unknown repository: %v", err)
	}
	if _, err := e.Service.Get(ctx, 424242); err == nil || err.Error() != "Workspace not found: 424242" {
		t.Fatalf("an unknown row: %v", err)
	}
}

// CreateSlot inserts a slot, records CREATED and starts it unnarrated.
func TestCreateSlot(t *testing.T) {
	e := lt.New(t, "")
	w, err := e.Service.CreateSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() {
		t.Fatalf("row: %+v", got)
	}
	if a, _ := e.Service.ActiveProcess(ctx, w.ID); a != "" {
		t.Fatal("an unnarrated start has a process")
	}
	evs, _ := q(e).ListWorkspaceEvents(ctx, w.ID)
	if len(evs) != 1 || evs[0].Type != apigen.WorkspaceEventTypeCreated.String() {
		t.Fatalf("events: %+v", evs)
	}
	if _, err := e.Service.CreateSlot(ctx, "nope"); err == nil {
		t.Fatal("a slot for an unknown repository")
	}
}

// Run sweeps at once and stops with its context.
func TestRunStops(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	gone := uuid.New()
	if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: apigen.WorkspaceStatusActive.String(),
		RuntimeStatus: apigen.WorkspaceRuntimeStatusQueued.String(), LeaseID: &gone}); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.Service.Run(c); close(done) }()
	eventually(t, "the first sweep", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() })
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestPlaneAndDurations(t *testing.T) {
	for _, d := range []string{"", "localhost", "a.localhost", "nodot", " . "} {
		if err := lifecycle.NewPlane(d); err == nil {
			t.Errorf("%q is a plane", d)
		}
	}
	if err := lifecycle.NewPlane("Example.COM."); err != nil {
		t.Fatal(err)
	}
	for d, want := range map[time.Duration]string{5 * time.Minute: "5m", 90 * time.Minute: "1h30m", 45 * time.Second: "45s"} {
		if got := lifecycle.JavaDuration(d); got != want {
			t.Errorf("%v: %s", d, got)
		}
	}
	spec := lifecycle.ComposeSpec(lt.Settings(), lifecycle.Plane("example.test"), lifecycle.WorkspaceRow{ID: 1, WorkspaceID: "ws-1"}, lifecycle.RepositoryWithProject{}, " ", "")
	if _, ok := spec.Env["QITS_TOKEN"]; ok {
		t.Fatal("a row without a token sends one")
	}
	if _, ok := spec.Env["QITS_TRUST_ANCHORS"]; ok {
		t.Fatal("a blank bundle is sent")
	}
}

// A workspace is told the Go module prefix only where it is not the domain's
// (qits-4830).
func TestAWorkspaceIsToldAnotherModulePrefix(t *testing.T) {
	for prefix, told := range map[string]string{"": "", "qits.example.test": "", "qits.sources.example": "qits.sources.example"} {
		s := lt.Settings()
		s.GoModulePrefix = prefix
		spec := lifecycle.ComposeSpec(s, lifecycle.Plane("example.test"), lifecycle.WorkspaceRow{ID: 1, WorkspaceID: "ws-1"}, lifecycle.RepositoryWithProject{}, "", "")
		if got, ok := spec.Env["QITS_GO_MODULE_PREFIX"]; got != told || ok != (told != "") || spec.Env["QITS_DOMAIN"] != "example.test" {
			t.Errorf("prefix %q: told %q (%t)", prefix, got, ok)
		}
	}
}

// A daemon's cleanup check is read as Java reads it.
func TestCleanupAnswers(t *testing.T) {
	found := lifecycle.CleanupAnswerOf(200, []byte(`{"clean":false,"busy":true,"dirty":["invoices"],
		"unpushed":[{"repository":"invoices","branch":"ticket/x","commits":2}]}`))
	if !found.Found || found.Check.Clean || !found.Check.Busy || len(found.Check.Dirty) != 1 ||
		found.Check.Unpushed[0] != (lifecycle.Unpushed{Repository: "invoices", Branch: "ticket/x", Commits: 2}) {
		t.Fatalf("found: %+v", found)
	}
	for _, c := range []struct {
		status  int
		body    string
		unknown bool
		detail  string
	}{
		{404, `{"message":"No such agent"}`, true, "the daemon does not know the agent"},
		{404, `{"message":"Agent 0190f0a0-0000-7000-8000-000000000001 is not started in this workspace; POST agent-worktrees starts it"}`, true,
			"the daemon does not know the agent"},
		{404, `{"code":"NO_SUCH_AGENT","message":"reworded"}`, true, "the daemon does not know the agent"},
		// Its worktrees may hold unsaved work, whatever the sentence (qits-4385).
		{404, `{"code":"AGENT_NOT_STARTED","message":"Agent 0190f0a0-0000-7000-8000-000000000001 is not started in this workspace; POST agent-worktrees starts it"}`, false,
			"the daemon answered 404"},
		{404, `404 page not found`, false, "the daemon answered 404"},
		{404, `{"message":"no agent"}`, false, "the daemon answered 404"},
		{404, `{"message":"No such endpoint"}`, false, "the daemon has no cleanup check (404 No such endpoint)"},
		{500, ``, false, "the daemon answered 500"},
		{409, `{"clean":true}`, false, "the daemon answered 409"},
		{200, `{"dirty":[]}`, false, "the daemon's answer is no cleanup check"},
		{200, `not json`, false, "the daemon's answer is no cleanup check"},
	} {
		a := lifecycle.CleanupAnswerOf(c.status, []byte(c.body))
		if a.Found || a.UnknownAgent != c.unknown || a.Detail != c.detail {
			t.Errorf("%d %s: %+v", c.status, c.body, a)
		}
	}
}

// A cleanup check over the daemon client's limit is unanswered, with the limit as its reason:
// never a check of half the list (qits-4372).
func TestACleanupCheckOverTheLimitIsUnanswered(t *testing.T) {
	env := testkit.Start(t)
	w, err := store.New(env.Deps.DB).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"clean":true}` + strings.Repeat(" ", 16<<20))
	d := &daemontest.Daemon{Base: env.URL, WorkspaceID: strconv.FormatInt(w.ID, 10), Bearer: env.Idp.Mint(t, "qits:system"),
		API: http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { _, _ = rw.Write(body) })}
	d.Connect(t)
	d.Next(t)
	a := lifecycle.DaemonWire{Host: env.Deps.Daemons}.CleanupCheck(t.Context(), w.ID, uuid.NewString(), true)
	if a.Found || a.UnknownAgent || !strings.Contains(a.Detail, "over the limit of 16777216 bytes") {
		t.Fatalf("%+v", a)
	}
}

// The live stream names the agents of a workspace that started, stopped or
// failed (qits-5603).
func TestTheLiveStreamNamesTheAgentsOfAWorkspace(t *testing.T) {
	e := lt.New(t, "")
	pages, live := feedtest.Listen(t)
	e.Service.Feed = pages
	w, l := started(t, e)
	agent := agentOn(t, e, w.ID, true).String()
	code := 137
	e.System.Set(l.ID, leases.StateExited, func(l *leases.Lease) { l.ExitCode = &code })
	e.Service.ReconcileLeases(ctx)
	live.Hears(agent) // stopped
	live.Forget()
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	again := e.System.Last()
	e.System.Set(again.ID, leases.StateFailed, func(l *leases.Lease) { l.Detail = "image pull failed" })
	e.Service.ReconcileLeases(ctx)
	live.Hears(agent) // failed
	live.Forget()
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	last := e.System.Last()
	e.System.Set(last.ID, leases.StateRunning, func(l *leases.Lease) { l.TargetID = uuid.NewString() })
	e.Service.ReconcileLeases(ctx)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	live.Hears(agent) // started
}
