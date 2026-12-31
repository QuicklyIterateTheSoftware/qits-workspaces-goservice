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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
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
// version config.Load reads from the embedded pin is the one in the container.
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
	e := onNodes(t, lt.NodeNas)
	e.Service.Settings.ImageVersion = c.Lifecycle.ImageVersion
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if want, got := pinnedImage(t), e.Nodes.WorkspacePuts()[0].Request.Image; got != want {
		t.Fatalf("launched %q, want the pin %q", got, want)
	}
}

// A new container carries the platform CA bundle held at its start, as Java's RunnerWorkspaceSpecs
// does (qits-2634); with none held the variable is left out.
func TestAContainerCarriesTheTrustAnchors(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	bundle := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	held := ""
	e.Service.TrustAnchors = func() string { return held }
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.Nodes.WorkspacePuts()[0].Request.Secrets["QITS_TRUST_ANCHORS"]; ok {
		t.Fatal("sent with no bundle held")
	}
	held = bundle
	other := slot(t, e)
	if _, err := e.Service.Start(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.Nodes.WorkspacePuts()[1].Request.Secrets["QITS_TRUST_ANCHORS"]; got != bundle {
		t.Fatalf("QITS_TRUST_ANCHORS = %q", got)
	}
}

// A daemon that never dials home fails the row, saying so.
func TestADaemonThatNeverDialsFailsTheRow(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	eventually(t, "FAILED", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() })
	if got := str(row(t, e, w.ID).RuntimeError); got != "no workspace-daemon dialed home within 2000ms" {
		t.Fatalf("error: %s", got)
	}
	eventually(t, "WorkspaceFailed", func() bool { return slices.Contains(e.Names(), "WorkspaceFailed") })
}

// A daemon whose self-provision fails fails the row with its message.
func TestAFailedSelfProvisionFailsTheRow(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := slot(t, e)
	_, _ = e.Service.Start(ctx, w.ID)
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, false, "clone failed")
	eventually(t, "FAILED", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() })
	if got := str(row(t, e, w.ID).RuntimeError); got != "workspace-daemon self-provision failed: clone failed" {
		t.Fatalf("error: %s", got)
	}
}

// A deployment with no public domain fails the start before any container.
func TestNoPublicDomainFailsTheStart(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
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
	if len(e.Nodes.WorkspacePuts()) != 0 || len(e.Tokens.Minted) != 0 {
		t.Fatal("a container or a token was asked for")
	}
	if p := event(t, e, "WorkspaceFailed"); !strings.HasPrefix(p["runtimeError"].(string), "EDGE_PLANE_UNCONFIGURED") {
		t.Fatalf("payload: %v", p)
	}
	p, _ := e.Service.Processes.Find(pid)
	if done, ok := p.Done(); !done || ok {
		t.Fatal("the process did not fail")
	}
}

// No token, no container: the row FAILED with WORKSPACE_TOKEN_UNAVAILABLE.
func TestNoTokenFailsTheStart(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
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
	e := onNodes(t, lt.NodeNas)
	w := slot(t, e)
	e.Repos.ProjectsDown = true
	_, _ = e.Service.Start(ctx, w.ID)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.Contains(str(got.RuntimeError), "the lease spec could not be composed") ||
		got.CommissionedTokenID != nil || got.ContainerID != nil || len(e.Tokens.Minted) != 1 {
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
	if got := row(t, e, w.ID); got.ContainerID == nil || got.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() ||
		e.Nodes.WorkspacePuts()[0].Request.Environment["QITS_WORKSPACE_DAEMON_PROJECT_ID"] != lt.ProjectID {
		t.Fatalf("the next start: %+v %s", got, str(got.RuntimeError))
	}
}

// No project, no container (qits-4739): the row FAILED says so, the token is given
// back, and a start works again once the githost names the project.
func TestARepositoryWithoutAProjectGetsNoContainer(t *testing.T) {
	for _, project := range []string{"", "no-project-id"} {
		e := onNodes(t, lt.NodeNas)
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
			!strings.Contains(str(got.RuntimeError), lt.RepoID) || got.CommissionedTokenID != nil || got.ContainerID != nil {
			t.Fatalf("project %q: row %+v %s", project, got, str(got.RuntimeError))
		}
		if len(e.Nodes.WorkspacePuts()) != 0 {
			t.Fatalf("project %q: asked for %+v", project, e.Nodes.WorkspacePuts())
		}
		if !slices.Contains(e.Tokens.DeletedIDs(), e.Tokens.Minted[0].ID) {
			t.Fatalf("project %q: the token was kept", project)
		}
		repo.ProjectID = known
		e.Repos.Byid[lt.RepoID] = repo
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		if puts := e.Nodes.WorkspacePuts(); len(puts) != 1 || puts[0].Request.Environment["QITS_WORKSPACE_DAEMON_PROJECT_ID"] != known {
			t.Fatalf("project %q: no container once the project is known: %+v", project, puts)
		}
	}
}

func agentOn(t *testing.T, e *lt.Env, rowID int64, withCommand bool) uuid.UUID {
	t.Helper()
	return e.Agent(t, uuid.New(), rowID, "contract-00000001-9", withCommand)
}

// Recreate refuses while an agent's worktrees cannot be checked, and
// otherwise gives up the old container and queues the new start.
func TestRecreate(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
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
	if !e.Nodes.GaveUp(w.ContainerID.String()) {
		t.Fatal("old container was not given up")
	}
	e.Nodes.Forget(w.ContainerID.String())
	e.Service.StartWaiting(ctx)
	got := row(t, e, w.ID)
	if got.ContainerID == nil || *got.ContainerID == *w.ContainerID || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("row: %+v", got)
	}
}

// Discard abandons the row, gives its token back, and gives up its container.
func TestDiscardReleasesTheContainer(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	token := str(row(t, e, w.ID).CommissionedTokenID)
	resolved := int64(0)
	e.Service.OnResolved = func(_ context.Context, id int64) { resolved = id }
	if err := e.Service.Discard(ctx, w.ID, "Abandoned from the slot page."); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.Status != apigen.WorkspaceStatusAbandoned.String() || got.ResolvedAt == nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
		str(got.Result) != "Abandoned from the slot page." || got.CommissionedTokenID != nil || got.ContainerID != nil {
		t.Fatalf("row: %+v", got)
	}
	if !slices.Contains(e.Tokens.DeletedIDs(), token) || resolved != w.ID {
		t.Fatal("token kept, or resolution not told")
	}
	if !e.Nodes.GaveUp(w.ContainerID.String()) {
		t.Fatal("container was not given up")
	}
	evs, _ := q(e).ListWorkspaceEvents(ctx, w.ID)
	if len(evs) != 1 || evs[0].Type != apigen.WorkspaceEventTypeAbandoned.String() {
		t.Fatalf("events: %+v", evs)
	}
	if _, err := e.Service.Get(ctx, w.ID); err == nil {
		t.Fatal("a resolved row is still served")
	}
}

// A live row with no lease, no container and no daemon is STOPPED after the grace.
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

type fakeEgressLogins struct {
	claude egress.ClaudeStatus
	agy    egress.AgyStatus
}

func (f *fakeEgressLogins) ClaudeCredential(context.Context) (egress.ClaudeStatus, error) {
	return f.claude, nil
}
func (f *fakeEgressLogins) AgyCredential(context.Context) (egress.AgyStatus, error) {
	return f.agy, nil
}

// Sign-ins: ReconcileLogins polls qits-egress for Claude and Antigravity and
// tracks when a shared login becomes unavailable or healthy again.
func TestLogins(t *testing.T) {
	e := lt.New(t, "")
	eg := &fakeEgressLogins{
		claude: egress.ClaudeStatus{Held: true, Usable: false},
		agy:    egress.AgyStatus{Held: false, Usable: false},
	}
	e.Service.Egress = eg
	e.Service.ReconcileLogins(ctx)
	a, ok := e.Service.Logins().Absent("", apigen.AgentHarnessClaude.String())
	if !ok || a.TargetName != "qits-egress" || a.Harness != "claude" {
		t.Fatalf("claude absence: %+v %v", a, ok)
	}
	if _, ok := e.Service.Logins().Absent("", apigen.AgentHarnessAgy.String()); ok {
		t.Fatal("unheld agy should not be reported absent")
	}

	// Agy held but unusable -> absent; claude usable -> cleared.
	eg.claude = egress.ClaudeStatus{Held: true, Usable: true}
	eg.agy = egress.AgyStatus{Held: true, Usable: false}
	e.Service.ReconcileLogins(ctx)
	if _, ok := e.Service.Logins().Absent("", apigen.AgentHarnessClaude.String()); ok {
		t.Fatal("claude still absent after becoming usable")
	}
	a, ok = e.Service.Logins().Absent("", apigen.AgentHarnessAgy.String())
	if !ok || a.TargetName != "qits-egress" || a.Harness != "agy" {
		t.Fatalf("agy absence: %+v %v", a, ok)
	}

	// Agy usable again -> cleared.
	eg.agy = egress.AgyStatus{Held: true, Usable: true}
	e.Service.ReconcileLogins(ctx)
	if _, ok := e.Service.Logins().Absent("", apigen.AgentHarnessAgy.String()); ok {
		t.Fatal("agy still absent after becoming usable")
	}
	e.Agents.Read(func(a *lt.Agents) {
		if a.Logins != 3 {
			t.Fatalf("logins changed %d times, want 3", a.Logins)
		}
	})
}

// The commission reconcile deletes old workspace tokens no live row or agent
// holds.
func TestReapTokens(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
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

// List and Get answer the rows as the DTO, with the daemon's facts
// while the row is RUNNING, and targetName populated from node.
func TestListAndGet(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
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
		!*got.DaemonOutdated || got.AgentActivity.String() != "BUSY" || str(got.DaemonVersion) != "1" || got.Node != lt.NodeNas || got.TargetName != lt.NodeNas {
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
	e := onNodes(t, lt.NodeNas)
	w, err := e.Service.CreateSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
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
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.Nodes.Forget(w.ContainerID.String())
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
	e := onNodes(t, lt.NodeNas)
	pages, live := feedtest.Listen(t)
	e.Service.Feed = pages
	w := startedOnNodes(t, e)
	agent := agentOn(t, e, w.ID, true).String()
	code := 137
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
	e.Service.ReconcileContainers(ctx)
	live.Hears(agent) // stopped
	live.Forget()
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	why := "image pull failed"
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.Problem = nodescontrol.StateFailed, &why })
	e.Service.ReconcileContainers(ctx)
	live.Hears(agent) // failed
	live.Forget()
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	live.Hears(agent) // started
}
