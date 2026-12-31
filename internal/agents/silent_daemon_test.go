package agents_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const silentError = "workspace-daemon self-provision failed: no result within 900000ms"

func (e *env) makeSilent(slot int64) {
	e.t.Helper()
	e.down(slot, failed, silentError)
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = ptr("token-silent") })
}

// During a deploy, when the silent daemon is connected to the other process (so this process does not see it in its
// daemon registry), neither drive nor bringUp starts a new container over it during the 5-minute grace (qits-5974).
func TestASilentDaemonAtTheOtherProcessGetsItsGrace(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-silent-other", "go")
	// Daemon is connected to the OTHER process, not this one.
	e.daemon.setLive(slot, false)
	e.makeSilent(slot)

	before := e.lifeStarts(slot)
	e.pass()
	if r := e.row(id); e.lifeStarts(slot) != before || r.StartRefusal != nil {
		t.Fatalf("drive did not hold for silent daemon on other process: starts=%d refusal=%v", e.lifeStarts(slot)-before, r.StartRefusal)
	}

	// A message delivery (bringUp) also holds for the silent daemon.
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(id), "please continue", false, ""); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if r := e.row(id); e.lifeStarts(slot) != before || r.StartRefusal != nil || r.PendingText == nil {
		t.Fatalf("bringUp did not hold for silent daemon on other process: starts=%d refusal=%v", e.lifeStarts(slot)-before, r.StartRefusal)
	}

	// Once endDeadStarts clears the token at minute 20, retries begin.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("starts=%d after token cleared, want %d", e.lifeStarts(slot), before+1)
	}
}

// An agent without a worktree stays on its workspace while the silent daemon may still be cloning (drive).
func TestAnAgentWithNoWorktreeStaysWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-silent-new", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	e.leaseWaits()
	e.daemon.setLive(slot, false)
	e.makeSilent(slot)

	starts := e.lifeStarts(slot)
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot || r.RunState != apigen.AgentRunStateRunning.String() ||
		r.ProvisionFailures != 0 || len(e.payloads(agents.EventRequeued)) != 0 || e.lifeStarts(slot) != starts {
		t.Fatalf("agent did not stay while daemon may still clone: %+v", r)
	}

	// Once the token is cleared, it is requeued as usual.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if r := e.row(id); r.ProvisionFailures != 1 || len(e.payloads(agents.EventRequeued)) != 1 {
		t.Fatalf("not requeued after token cleared: %+v", r)
	}
}

// A project workspace is not restarted in place while its silent daemon may still be cloning (restartInPlace).
func TestAProjectWorkspaceIsNotRestartedInPlaceWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	w, err := e.q.InsertProjectSlot(context.Background(), store.InsertProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	e.makeSilent(w.ID)
	e.pass()
	e.pass()
	if a := e.agentRow(desk); a.RunState != apigen.AgentRunStateQueued.String() || e.lifeStarts(w.ID) != 0 {
		t.Fatalf("desk=%s starts=%d while daemon may still clone", a.RunState, e.lifeStarts(w.ID))
	}
	e.setWorkspace(w.ID, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(w.ID) != 1 {
		t.Fatalf("starts=%d after token cleared, want 1", e.lifeStarts(w.ID))
	}
}

// Cleanup does not start or remove an obsolete agent on a failed slot while its silent daemon may still be cloning.
func TestTheCleanupHoldsWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-silent-cleanup", "go")
	e.daemon.setLive(slot, false)
	long := time.Now().Add(-time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.ObsoleteAt = apigen.AgentStateObsolete.String(), ptr("DONE"), &long
		a.LastActivityAt, a.PendingText = &long, nil
	})
	e.makeSilent(slot)
	before := e.lifeStarts(slot)
	e.pass()
	if e.lifeStarts(slot) != before || len(e.deferrals()) != 0 {
		t.Fatalf("cleanup acted while daemon may still clone: starts=%d deferrals=%v", e.lifeStarts(slot)-before, e.deferrals())
	}
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("cleanup did not start slot after token cleared: starts=%d", e.lifeStarts(slot)-before)
	}
}

// A queued worker does not discard its failed workspace while its silent daemon may still be cloning (workerSlotFor).
func TestAQueuedWorkerHoldsWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t, func(a *config.Agents) { a.Workers, a.GoalQuiet = true, 0 })
	e.projects.set(func(f *fakeProjects) {
		f.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}
	})
	id := e.newWorker("go").ID
	slot := *e.row(id).WorkspaceID
	// Put the worker back to QUEUED without ever having started in the slot, with the slot silent.
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.RunState = apigen.AgentRunStateQueued.String()
		a.WorkspaceID, a.PlacedAt, a.StartedWorkspaceID, a.StartedAt, a.LastActivityAt, a.CommandID, a.SessionID = nil, nil, nil, nil, nil, nil, nil
	})
	e.makeSilent(slot)

	e.pass()
	if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("worker workspace was discarded while daemon may still clone: status=%s", w.Status)
	}
	if r := e.row(id); r.RunState != apigen.AgentRunStateQueued.String() {
		t.Fatalf("worker runState=%s, want QUEUED", r.RunState)
	}

	// Once the token is cleared, workerSlotFor discards the failed workspace and creates a new one.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if w := e.workspace(slot); w.Status == apigen.WorkspaceStatusActive.String() {
		t.Fatalf("worker workspace was not discarded after token cleared")
	}
}
