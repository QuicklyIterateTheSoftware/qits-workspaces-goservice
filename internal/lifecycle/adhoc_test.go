package lifecycle_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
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

// leaseSpec is what the lease of an ad-hoc workspace tells its leader's CLI.
func leaseSpec(t *testing.T, e *lt.Env, leaseID string) apigen.ClaimedLeaseSpec {
	t.Helper()
	var spec apigen.ClaimedLeaseSpec
	if err := json.Unmarshal(keptRow(t, e, leaseID).Spec, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// The lease is for the leader, and its spec holds only what their machine needs
// and no secret of another workspace.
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
	if got.LeaseID == nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() {
		t.Fatalf("started: %+v", got)
	}
	l := keptRow(t, e, got.LeaseID.String())
	if l.Holder != leader || l.WorkspaceID != w.ID {
		t.Fatalf("for %s, workspace %d", l.Holder, l.WorkspaceID)
	}
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(l.Spec, &keys)
	if want := []string{"env", "image", "limits", "user"}; !slices.Equal(slices.Sorted(maps.Keys(keys)), want) {
		t.Fatalf("spec keys: %v", slices.Sorted(maps.Keys(keys)))
	}
	// A new variable here is one more thing on a person's machine: check that it is no shared secret.
	want := []string{"GIT_AUTHOR_EMAIL", "GIT_AUTHOR_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_NAME",
		"GIT_CONFIG_GLOBAL", "MAVEN_OPTS", "QITS_DOMAIN", "QITS_GIT_AUTH_HOST", "QITS_PLATFORM_MCP_URL",
		"QITS_TOKEN", "QITS_TOKEN_SUBJECT", "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION",
		"QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION_PATH", "QITS_WORKSPACE_DAEMON_API_BASE_PATH",
		"QITS_WORKSPACE_DAEMON_API_BIND_ADDRESS", "QITS_WORKSPACE_DAEMON_API_TOKEN",
		"QITS_WORKSPACE_DAEMON_AUTO_PUSH_ENABLED", "QITS_WORKSPACE_DAEMON_GIT_BASE_URL",
		"QITS_WORKSPACE_DAEMON_PROJECT_ID", "QITS_WORKSPACE_DAEMON_REPOSITORY_ID", "QITS_WORKSPACE_DAEMON_REPO_NAME",
		"QITS_WORKSPACE_DAEMON_URL", "QITS_WORKSPACE_DAEMON_WORKSPACE_ID", "TZ", "npm_config_store_dir"}
	env := leaseSpec(t, e, l.ID.String()).Env
	if names := slices.Sorted(maps.Keys(env)); !slices.Equal(names, want) {
		t.Fatalf("env: %v", names)
	}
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
		w, id := waiting(t, e)
		if got := str(row(t, e, w.ID).AgentConfigurationError); !strings.Contains(got, "not a readable document") || strings.Contains(got, "secret") {
			t.Errorf("%s: the mark is %q", raw, got)
		}
		for k, v := range leaseSpec(t, e, id).Env {
			if strings.Contains(v, "secret") && k != "QITS_TOKEN" || strings.HasPrefix(k, "QITS_WORKSPACE_DAEMON_AGENT_CONFIGURATION") {
				t.Errorf("%s: %s=%s", raw, k, v)
			}
		}
	}
}

// Claimed, running, ended: the host shows, the row stops, its token goes and
// its daemon is cut off; a start asks for a new lease with fresh secrets.
func TestAnAdhocWorkspaceComesBackWithFreshSecrets(t *testing.T) {
	e := lt.New(t, "")
	w, id := runningHere(t, e)
	if str(w.Host) != "laptop" {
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
	mustReport(t, e, id, "ENDED", "EXITED")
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
	if again.LeaseID == nil || again.LeaseID.String() == id || str(again.DaemonApiToken) == str(w.DaemonApiToken) ||
		str(again.CommissionedToken) == str(w.CommissionedToken) || again.Host != nil {
		t.Fatalf("again: %+v", again)
	}
}

// Discarding ends the lease and purges no volume: there is none on a node.
func TestAnAdhocDiscard(t *testing.T) {
	e := lt.New(t, "")
	w, id := runningHere(t, e)
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed", true); err != nil {
		t.Fatal(err)
	}
	mustReport(t, e, id, "ENDED", "ENDED")
	never := adhocSlot(t, e)
	if err := e.Service.DiscardAdhoc(ctx, never.ID, "", false); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.Status != apigen.WorkspaceStatusAbandoned.String() || got.LeaseID != nil || !slices.Contains(e.Daemons.Dropped, w.ID) {
		t.Fatalf("discarded: %+v", got)
	}
	if len(e.Nodes.WorkspacePuts()) != 0 {
		t.Fatalf("nodes-control asked: %+v", e.Nodes.WorkspacePuts())
	}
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
		"discard": e.Service.DiscardAdhoc(ctx, plain.ID, "x", true)} {
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != 404 {
			t.Errorf("ad-hoc %s of a plain workspace: %v", name, err)
		}
	}
	if len(e.Nodes.WorkspacePuts()) != 0 {
		t.Fatalf("nodes-control asked: %+v", e.Nodes.WorkspacePuts())
	}
}

// A start that got no lease is refused with the reason.
func TestAnAdhocStartWithoutALease(t *testing.T) {
	e := here(t)
	w := adhocSlot(t, e)
	if _, err := e.Service.DB.Exec(ctx, "alter table adhoc_lease rename to away"); err != nil {
		t.Fatal(err)
	}
	_, err := e.Service.StartAdhoc(ctx, w.ID)
	refusal(t, err, 409, "TARGET_UNAVAILABLE")
	if _, err := e.Service.CreateAdhocSlot(ctx, "nowhere", leader, false); err == nil {
		t.Fatal("a workspace of an unknown repository")
	}
}

// A person's daemon that claims the newest build makes nobody else outdated.
func TestAnAdhocDaemonOutdatesNobody(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	mine, _ := runningHere(t, e)
	old, far := time.Now().Add(-time.Hour), time.Now().Add(1000*time.Hour)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: old, BuildTime: &old})
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: mine.ID, ConnectedAt: old, BuildTime: &far})
	if got, err := e.Service.Get(ctx, w.ID); err != nil || got.DaemonOutdated != nil {
		t.Fatalf("view: %+v %v", got, err)
	}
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

// A node-placed ad-hoc workspace (qits-6151) is placed, watched (including node-away), stopped, and
// discarded through nodes-control while remaining isolated from generic workspace verbs.
func TestNodePlacedAdhocWorkspaceLifecycle(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w, err := e.Service.CreateAdhocSlotOnNodes(ctx, lt.RepoID, leader)
	if err != nil {
		t.Fatal(err)
	}
	if !w.Adhoc || str(w.Home) != apigen.WorkspaceHomeNodes.String() || w.AdminAgents || str(w.Leader) != leader || w.LeaseID != nil {
		t.Fatalf("slot: %+v", w)
	}
	// Generic workspace API verbs still refuse a node-placed ad-hoc workspace.
	if _, err := e.Service.Start(ctx, w.ID); err == nil {
		t.Fatal("generic Start should refuse an ad-hoc workspace")
	} else {
		refusal(t, err, 409, lifecycle.CodeAdhocWorkspace)
	}

	started, err := e.Service.StartAdhoc(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.LeaseID != nil || started.ContainerID == nil || str(started.Node) != lt.NodeLab ||
		started.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("started on nodes: %+v", started)
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusRunning.String() })

	// Container watch tracks node-away on node-placed ad-hoc workspaces.
	cid := started.ContainerID.String()
	e.Nodes.Set(cid, func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
	e.Service.ReconcileContainers(ctx)
	away := row(t, e, w.ID)
	if away.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || !strings.HasPrefix(str(away.RuntimeError), "node away") {
		t.Fatalf("node away: status=%s err=%q", away.RuntimeStatus, str(away.RuntimeError))
	}
	e.Nodes.Set(cid, func(c *nodescontrol.Container) { c.State = nodescontrol.StateRunning })
	e.Service.ReconcileContainers(ctx)
	if back := row(t, e, w.ID); back.RuntimeError != nil {
		t.Fatalf("back from away: %q", str(back.RuntimeError))
	}

	// StopAdhoc stops the container on nodes-control (no local lease involved).
	if err := e.Service.StopAdhoc(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	stopped := row(t, e, w.ID)
	if stopped.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || stopped.ContainerID == nil {
		t.Fatalf("stopped: %+v", stopped)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Contains(n.Stops, cid) {
			t.Fatalf("expected StopContainer(%s), got stops=%v", cid, n.Stops)
		}
	})

	// DiscardAdhoc gives the container up on nodes-control.
	if err := e.Service.DiscardAdhoc(ctx, w.ID, "removed", true); err != nil {
		t.Fatal(err)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Contains(n.GiveUps, cid) {
			t.Fatalf("expected GiveUpContainer(%s), got give-ups=%v", cid, n.GiveUps)
		}
	})
}
