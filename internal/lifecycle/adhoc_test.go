package lifecycle_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const leader = "6f1c1f0e-aaaa-bbbb-cccc-000000000001"

// agentConfig is an agent-configuration document with one external MCP
// server that needs the platform's credential and one that needs none.
const agentConfig = `{"version":3,"later":{"kept":true},"surfaces":[
 {"configuration":{"surface":"workspace.agent","initialPrompt":"hi"},"externalMcpServers":[
  {"key":"paid","url":"https://paid","headerName":"Authorization","headerValue":"Bearer platform-secret"},
  {"key":"half","url":"https://half","headerValue":"half-secret"},
  {"key":"open","url":"https://open","headerName":"","headerValue":""}]},
 {"configuration":{"surface":"project.agent"}}]}`

type configs struct {
	raw string
	err error
}

func (c configs) Fetch(context.Context) (lifecycle.AgentConfigurationResult, error) {
	return lifecycle.AgentConfigurationResult{Raw: c.raw}, c.err
}

func adhocSlot(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	w, err := e.Service.CreateAdhocSlot(ctx, lt.RepoID, leader, false)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// claimed is an ad-hoc workspace whose person claimed and started it: RUNNING.
func claimed(t *testing.T, e *lt.Env) (store.Workspace, leases.Lease) {
	t.Helper()
	w := adhocSlot(t, e)
	if _, err := e.Service.StartAdhoc(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	l := e.System.Last()
	e.System.Set(l.ID, leases.StateRunning, func(l *leases.Lease) { l.Host = "laptop" })
	e.Service.ReconcileLeases(ctx)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, w.ID), e.System.Lease(l.ID)
}

// The lease is ADHOC for the leader, and its spec holds only what qits-system
// admits and no secret of another workspace.
func TestAnAdhocLeaseIsForItsLeader(t *testing.T) {
	e := lt.New(t, "")
	e.Service.AgentConfigurations = configs{raw: agentConfig}
	w := adhocSlot(t, e)
	if !w.Adhoc || str(w.Leader) != leader || w.LeaseID != nil || w.Host != nil {
		t.Fatalf("slot: %+v", w)
	}
	got, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LeaseID == nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || got.TargetID != nil {
		t.Fatalf("started: %+v", got)
	}
	var req leases.CreateLease
	e.System.Snapshot(func(s *lt.System) { req = s.Created[0] })
	if req.SlotType != leases.SlotAdhoc || req.Holder != leader || req.WorkKey == "" || req.ProjectID != lt.ProjectID {
		t.Fatalf("asked for: %+v", req)
	}
	raw, _ := json.Marshal(req.Spec)
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(raw, &keys)
	if want := []string{"env", "image", "limits", "user"}; !slices.Equal(slices.Sorted(maps.Keys(keys)), want) {
		t.Fatalf("spec keys: %v", slices.Sorted(maps.Keys(keys)))
	}
	// A new variable here is one more thing on a person's machine: check that it is no shared secret.
	want := []string{"GIT_AUTHOR_EMAIL", "GIT_AUTHOR_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_NAME",
		"GIT_CONFIG_GLOBAL", "KIMI_CODE_HOME", "MAVEN_OPTS", "QITS_DOMAIN", "QITS_GIT_AUTH_HOST", "QITS_PLATFORM_MCP_URL",
		"QITS_TOKEN", "QITS_TOKEN_SUBJECT", "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH", "QITS_WORKSPACE_DAEMON_API_BASE_PATH",
		"QITS_WORKSPACE_DAEMON_API_BIND_ADDRESS", "QITS_WORKSPACE_DAEMON_API_TOKEN",
		"QITS_WORKSPACE_DAEMON_AUTO_PUSH_ENABLED", "QITS_WORKSPACE_DAEMON_GIT_BASE_URL",
		"QITS_WORKSPACE_DAEMON_PROJECT_ID", "QITS_WORKSPACE_DAEMON_REPOSITORY_ID", "QITS_WORKSPACE_DAEMON_REPO_NAME",
		"QITS_WORKSPACE_DAEMON_URL", "QITS_WORKSPACE_DAEMON_WORKSPACE_ID", "TZ", "npm_config_store_dir"}
	if env := slices.Sorted(maps.Keys(req.Spec.Env)); !slices.Equal(env, want) {
		t.Fatalf("env: %v", env)
	}
	env := req.Spec.Env
	if env["QITS_WORKSPACE_DAEMON_API_BIND_ADDRESS"] != "0.0.0.0" || env["QITS_TOKEN"] != str(got.CommissionedToken) {
		t.Fatalf("env: %v", env)
	}
	own := env["QITS_WORKSPACE_DAEMON_API_TOKEN"]
	if own == "" || own == e.Service.Settings.DaemonAPIToken || own != str(got.DaemonApiToken) || len(own) < 40 {
		t.Fatalf("daemon token %q, row %q", own, str(got.DaemonApiToken))
	}
	for k, v := range env {
		if strings.Contains(v, e.Service.Settings.DaemonAPIToken) && k != "QITS_WORKSPACE_DAEMON_URL" {
			t.Errorf("%s holds the service's daemon token", k)
		}
		if strings.Contains(v, "secret") && k == "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION" {
			t.Errorf("%s holds a credential: %s", k, v)
		}
	}
	doc := env["QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION"]
	if !strings.Contains(doc, `"open"`) || strings.Contains(doc, `"paid"`) || strings.Contains(doc, `"half"`) || !strings.Contains(doc, `"later":{"kept":true}`) {
		t.Fatalf("document: %s", doc)
	}
	// Asked again before it is claimed: the same lease.
	again, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil || *again.LeaseID != *got.LeaseID || str(again.DaemonApiToken) != own {
		t.Fatalf("again: %+v %v", again, err)
	}
}

// A document that is not understood is not sent at all.
func TestAnUnreadableAgentConfigurationStaysHere(t *testing.T) {
	for _, raw := range []string{`nonsense secret`, `{"surfaces":"secret"}`, `{"surfaces":["secret"]}`,
		`{"surfaces":[{"externalMcpServers":{"headerValue":"secret"}}]}`,
		`{"surfaces":[{"externalMcpServers":["secret"]}]}`} {
		e := lt.New(t, "")
		e.Service.AgentConfigurations = configs{raw: raw}
		w := adhocSlot(t, e)
		if _, err := e.Service.StartAdhoc(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		if got := str(row(t, e, w.ID).AgentConfigurationError); !strings.Contains(got, "not a readable document") || strings.Contains(got, "secret") {
			t.Errorf("%s: the mark is %q", raw, got)
		}
		e.System.Snapshot(func(s *lt.System) {
			for k, v := range s.Created[0].Spec.Env {
				if strings.Contains(v, "secret") && k != "QITS_TOKEN" || strings.HasPrefix(k, "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION") {
					t.Errorf("%s: %s=%s", raw, k, v)
				}
			}
		})
	}
}

// Claimed, running, ended: the host shows, the row stops, its token goes and
// its daemon is cut off; a start asks for a new lease with fresh secrets.
func TestAnAdhocWorkspaceComesBackWithFreshSecrets(t *testing.T) {
	e := lt.New(t, "")
	w, l := claimed(t, e)
	if str(w.Host) != "laptop" || w.TargetID != nil {
		t.Fatalf("running: %+v", w)
	}
	view, err := e.Service.Get(ctx, w.ID)
	if err != nil || !enum.Or(view.Adhoc) || view.Leader != leader || view.Host != "laptop" {
		t.Fatalf("view: %+v %v", view, err)
	}
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), str(w.DaemonApiToken)) || strings.Contains(string(raw), str(w.CommissionedToken)) {
		t.Fatalf("a view holds a secret: %s", raw)
	}
	e.System.Set(l.ID, leases.StateEnded)
	e.Service.ReconcileLeases(ctx)
	stopped := row(t, e, w.ID)
	if stopped.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || stopped.LeaseID != nil || stopped.CommissionedToken != nil || stopped.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("ended: %+v", stopped)
	}
	if !slices.Contains(e.Daemons.Dropped, w.ID) {
		t.Fatal("the daemon of an ended lease keeps its socket")
	}
	again, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.LeaseID == nil || again.LeaseID.String() == l.ID || str(again.DaemonApiToken) == str(w.DaemonApiToken) ||
		str(again.CommissionedToken) == str(w.CommissionedToken) || again.Host != nil {
		t.Fatalf("again: %+v", again)
	}
}

// EXITED and FAILED leases are ended here: they would keep the owner ref.
func TestAnAdhocLeaseThatStoppedIsEnded(t *testing.T) {
	for state, want := range map[leases.LeaseState]string{
		leases.StateExited: apigen.WorkspaceRuntimeStatusStopped.String(), leases.StateFailed: apigen.WorkspaceRuntimeStatusFailed.String()} {
		e := lt.New(t, "")
		w, l := claimed(t, e)
		e.System.Set(l.ID, state)
		e.Service.ReconcileLeases(ctx)
		if got := row(t, e, w.ID); got.RuntimeStatus != want || got.CommissionedToken != nil {
			t.Errorf("%s: %+v", state, got)
		}
		if len(e.System.EndsOf(l.ID)) == 0 {
			t.Errorf("%s: the lease was not ended", state)
		}
	}
}

// A stop ends the lease and keeps everything; a start waits only a moment for
// a machine that has not stopped yet, and says so.
func TestAnAdhocStopThenStart(t *testing.T) {
	e := lt.New(t, "")
	w, l := claimed(t, e)
	e.System.Snapshot(func(s *lt.System) { s.Ending = -1 })
	if err := e.Service.StopAdhoc(ctx, w.ID, "me"); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.LeaseID == nil {
		t.Fatalf("stopping: %+v", got)
	}
	start := time.Now()
	clock := start
	lifecycle.SetPause(e.Service, time.Millisecond)
	lifecycle.SetClock(e.Service, func() time.Time { clock = clock.Add(time.Second); return clock })
	_, err := e.Service.StartAdhoc(ctx, w.ID)
	r := refusal(t, err, 409, lifecycle.CodeStillStopping)
	if !strings.Contains(r.Message, "laptop") {
		t.Fatalf("message: %s", r.Message)
	}
	lifecycle.SetClock(e.Service, time.Now)
	e.System.Set(l.ID, leases.StateEnded)
	if got, err := e.Service.StartAdhoc(ctx, w.ID); err != nil || got.LeaseID == nil || got.LeaseID.String() == l.ID {
		t.Fatalf("start: %+v %v", got, err)
	}
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Purged) != 0 {
			t.Fatalf("purged: %v", s.Purged)
		}
	})
}

// Discarding ends the lease and purges no volume: there is none on a node.
func TestAnAdhocDiscard(t *testing.T) {
	e := lt.New(t, "")
	w, l := claimed(t, e)
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed"); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileLeases(ctx)
	never := adhocSlot(t, e)
	if err := e.Service.DiscardAdhoc(ctx, never.ID, ""); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.Status != apigen.WorkspaceStatusAbandoned.String() || got.LeaseID != nil || len(e.System.EndsOf(l.ID)) == 0 || !slices.Contains(e.Daemons.Dropped, w.ID) {
		t.Fatalf("discarded: %+v", got)
	}
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Purged) != 0 {
			t.Fatalf("purged: %v", s.Purged)
		}
	})
}

// The verbs of the API and the scheduler never touch an ad-hoc workspace, and
// the ad-hoc ones never another.
func TestTheVerbsKeepToTheirWorkspaces(t *testing.T) {
	e := lt.New(t, "")
	w := adhocSlot(t, e)
	start := func(id int64) error { _, err := e.Service.Start(ctx, id); return err }
	recreate := func(id int64) error { _, err := e.Service.Recreate(ctx, id, "", "x"); return err }
	for name, err := range map[string]error{"start": start(w.ID), "recreate": recreate(w.ID),
		"stop": e.Service.Stop(ctx, w.ID, "x"), "delete": e.Service.Delete(ctx, w.ID, "x"),
		"discard": e.Service.Discard(ctx, w.ID, "x")} {
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != 409 || r.Code != lifecycle.CodeAdhocWorkspace {
			t.Errorf("%s: %v", name, err)
		}
	}
	plain := slot(t, e)
	startAdhoc := func(id int64) error { _, err := e.Service.StartAdhoc(ctx, id); return err }
	for name, err := range map[string]error{"start": startAdhoc(plain.ID), "stop": e.Service.StopAdhoc(ctx, plain.ID, "x"),
		"discard": e.Service.DiscardAdhoc(ctx, plain.ID, "x")} {
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != 404 {
			t.Errorf("ad-hoc %s of a plain workspace: %v", name, err)
		}
	}
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Created) != 0 || len(s.Ends) != 0 {
			t.Fatalf("asked for %v, ended %v", s.Created, s.Ends)
		}
	})
}

// A start that got no lease is refused with the reason.
func TestAnAdhocStartWithoutALease(t *testing.T) {
	e := lt.New(t, "")
	w := adhocSlot(t, e)
	e.System.Snapshot(func(s *lt.System) {
		s.RefuseCreate = &lt.Refusal{Status: 400, Code: "BAD_SPEC", Message: "no such image"}
	})
	_, err := e.Service.StartAdhoc(ctx, w.ID)
	if r := refusal(t, err, 409, "TARGET_UNAVAILABLE"); !strings.Contains(r.Message, "no such image") {
		t.Fatalf("message: %s", r.Message)
	}
	down := lt.New(t, lt.DownURL(t))
	w = adhocSlot(t, down)
	_, err = down.Service.StartAdhoc(ctx, w.ID)
	refusal(t, err, 409, "TARGET_UNAVAILABLE")
	if _, err := down.Service.CreateAdhocSlot(ctx, "nowhere", leader, false); err == nil {
		t.Fatal("a workspace of an unknown repository")
	}
}

// The listener hears ADHOC leases; the resolver refresh leaves them alone.
func TestTheSweepsKnowAdhocLeases(t *testing.T) {
	e := lt.New(t, "")
	w := adhocSlot(t, e)
	if _, err := e.Service.StartAdhoc(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	l := e.System.Last()
	raw, _ := json.Marshal(map[string]any{"leaseId": l.ID, "ownerApp": lifecycle.OwnerApp, "ownerRef": "x",
		"slotType": "ADHOC", "state": "GRANTED", "holder": leader, "host": strings.Repeat("h", 300)})
	f := eventstream.Frame{ID: uuid.NewString(), Name: "TargetLeaseChanged", Payload: string(raw), OccurredAt: time.Now()}
	for _, x := range e.Service.Listeners() {
		if x.ConsumerID == lifecycle.LeaseListenerID {
			if !x.Selects(f) {
				t.Fatal("not selected")
			}
			if err := x.Handle(ctx, nil, f); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || len(str(got.Host)) != 255 {
		t.Fatalf("granted: %+v", got)
	}
	e2 := lt.New(t, "")
	w2, l2 := claimed(t, e2)
	e2.System.Set(l2.ID, leases.StateRunning, func(l *leases.Lease) { l.ResolversStale = true })
	if p := e2.Service.RefreshStale(ctx); len(p.Refreshed)+len(p.Busy)+len(p.Refused) != 0 {
		t.Fatalf("refresh: %+v", p)
	}
	// An OOM report names the machine.
	agentOn(t, e2, w2.ID, true)
	kills := int64(1)
	e2.System.Set(l2.ID, leases.StateRunning, func(l *leases.Lease) { l.OOMKills = &kills })
	e2.Service.ReconcileLeases(ctx)
	e2.Agents.Read(func(a *lt.Agents) {
		for _, texts := range a.Delivered {
			if !strings.Contains(texts[0], "on laptop") {
				t.Errorf("text: %s", texts[0])
			}
		}
		if len(a.Delivered) != 1 {
			t.Errorf("delivered: %v", a.Delivered)
		}
	})
}

// A person's daemon that claims the newest build makes nobody else outdated.
func TestAnAdhocDaemonOutdatesNobody(t *testing.T) {
	e := lt.New(t, "")
	w, _ := started(t, e)
	mine, _ := claimed(t, e)
	old, far := time.Now().Add(-time.Hour), time.Now().Add(1000*time.Hour)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: old, BuildTime: &old})
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: mine.ID, ConnectedAt: old, BuildTime: &far})
	if got, err := e.Service.Get(ctx, w.ID); err != nil || got.DaemonOutdated != nil {
		t.Fatalf("view: %+v %v", got, err)
	}
}

// The daemon of a person's machine gets the longer wait, then the row fails.
func TestAnAdhocDaemonThatNeverDials(t *testing.T) {
	e := lt.New(t, "")
	w := adhocSlot(t, e)
	if _, err := e.Service.StartAdhoc(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.System.Set(e.System.Last().ID, leases.StateRunning)
	e.Service.ReconcileLeases(ctx)
	eventually(t, "FAILED", func() bool { return row(t, e, w.ID).RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() })
	if got := str(row(t, e, w.ID).RuntimeError); !strings.Contains(got, "3000ms") {
		t.Fatalf("error: %s", got)
	}
	// Its machine is told to stop the container.
	eventually(t, "the lease ended", func() bool { return len(e.System.EndsOf(e.System.Last().ID)) == 1 })
}

func TestAnAdhocWorkspaceIsMadeForAdminAgentsOrNot(t *testing.T) {
	e := lt.New(t, "")
	for _, admin := range []bool{true, false} {
		w, err := e.Service.CreateAdhocSlot(ctx, lt.RepoID, leader, admin)
		if err != nil || w.AdminAgents != admin {
			t.Fatalf("%v: %+v %v", admin, w, err)
		}
		if got, err := e.Service.Get(ctx, w.ID); err != nil || got.Admin != admin {
			t.Fatalf("%v: the view %+v %v", admin, got, err)
		}
	}
}
