package agents_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A recreate whose start waits (qits-5432): the workspace is STOPPED longer than in an ordinary recreate.
// Its agent stays RUNNING there, shows why it waits, and is started again by the new container's daemon.
func TestTheAgentOfAWaitingWorkspaceComesBack(t *testing.T) {
	e := newEnv(t)
	agentID, slot := e.placed("w-waiting", "go")
	id := uuid.MustParse(agentID)
	e.daemon.setLive(slot, false)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID, w.TargetID = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
		w.QueuedAt, w.RuntimeError = ptr(e.row(agentID).CreatedAt), ptr("waiting to start")
	})
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "alice", "recreate by alice")
	for range 3 {
		e.pass()
	}
	if a := e.row(agentID); a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil || *a.WorkspaceID != slot || e.svc.IsStarted(id) {
		t.Fatalf("while it waits: %+v", a)
	}
	if got, err := e.svc.Get(context.Background(), id); err != nil || phase(got) != "PROVISIONING" || got.PhaseDetail == nil || *got.PhaseDetail != "waiting to start" {
		t.Fatalf("shown: %s %v %v", phase(got), got.PhaseDetail, err)
	}
	e.up(slot)
	e.pass()
	if !e.svc.IsStarted(id) || len(e.daemon.starts()) != 2 {
		t.Fatalf("not started again: %d starts", len(e.daemon.starts()))
	}
}
