package agents_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A maintenance window of its node stops the workspace: its agent stays as it is, nothing starts or ends the workspace meanwhile, and once
// the container runs again the agent is started again with its session (qits-5833).
func TestAnAgentGoesOnAfterAMaintenance(t *testing.T) {
	ctx := context.Background()
	e, l := newEnvOnNodes(t)
	d := e.dispatch("w-1", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	e.until("PROVISIONING", slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	l.Service.Provisioned(slot, true, "")
	running := func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()
	}
	e.until("RUNNING", slot, running)
	e.hello(slot, "2026.1229.1")
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("not started: %+v", e.row(id))
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })
	was, starts := e.workspace(slot), len(e.daemon.starts())

	until := time.Now().Add(3 * time.Hour)
	l.Nodes.Maintain(lt.NodeNas, &until, "kernel upgrade", true)
	l.Daemons.Disconnect(slot)
	e.gone(slot)
	for i := range 3 {
		l.Service.ReconcileContainers(ctx)
		e.later(time.Duration(i+1) * 30 * time.Minute)
		e.pass()
	}
	if w, a := e.workspace(slot), e.row(id); !running(w) || w.RuntimeError == nil || *w.ContainerID != *was.ContainerID || a.RunState != apigen.AgentRunStateRunning.String() ||
		a.WorkspaceID == nil || *a.WorkspaceID != slot || len(e.stoppedAgents()) != 0 {
		t.Fatalf("during it: %+v %+v", w, a)
	}
	l.Nodes.EndMaintenance(lt.NodeNas)
	l.Service.ReconcileContainers(ctx)
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	e.hello(slot, "2026.1229.1")
	e.pass()
	if got := e.workspace(slot); !running(got) || got.RuntimeError != nil || deref(got.CommissionedTokenID) != deref(was.CommissionedTokenID) {
		t.Fatalf("after it: %+v", got)
	}
	if n := len(e.daemon.starts()); n != starts+1 || !e.svc.IsStarted(uuid.MustParse(id)) || deref(e.row(id).SessionID) != "session-1" {
		t.Fatalf("started %d times more: %+v", n-starts, e.row(id))
	}
}
