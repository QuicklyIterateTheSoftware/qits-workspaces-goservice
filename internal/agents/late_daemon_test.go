package agents_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A workspace FAILED since its daemon did not connect in time, and whose container may still come up
// (qits-5438): its agents stay, and nothing starts it again meanwhile.

func (e *env) late(on bool) { e.life.read(func(f *fakeLife) { f.late = on }) }

// lifeStarts are the starts of slot the lifecycle was asked for.
func (e *env) lifeStarts(slot int64) (n int) {
	e.life.read(func(f *fakeLife) {
		for _, id := range f.starts {
			if id == slot {
				n++
			}
		}
	})
	return n
}

func (e *env) runtime(slot int64, status string) {
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError = status, nil
		if status == apigen.WorkspaceRuntimeStatusFailed.String() {
			w.RuntimeError = ptr("no workspace-daemon dialed home within 30000ms")
		}
	})
}

func TestAnAgentWithNoWorktreeStaysWhileItsDaemonIsLate(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-late", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	e.leaseWaits()
	e.late(true)
	e.runtime(slot, apigen.WorkspaceRuntimeStatusFailed.String())
	before, starts := e.row(id), e.lifeStarts(slot)
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot || r.RunState != apigen.AgentRunStateRunning.String() ||
		r.ProvisionFailures != 0 || r.StartRefusal != nil || !r.PlacedAt.Equal(*before.PlacedAt) || e.lifeStarts(slot) != starts {
		t.Fatalf("it did not stay as it was: %+v", r)
	}
	// Then the daemon connects, and the agent is started once its workspace runs, with nobody asking.
	e.daemon.setLive(slot, true)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	for _, status := range []string{
		apigen.WorkspaceRuntimeStatusQueued.String(),
		apigen.WorkspaceRuntimeStatusProvisioning.String(),
	} {
		e.runtime(slot, status)
		e.pass()
		if len(e.daemon.starts()) != 0 {
			t.Fatalf("started while workspace is %s", status)
		}
	}
	e.runtime(slot, apigen.WorkspaceRuntimeStatusRunning.String())
	e.svc.Kick() // as the lifecycle does
	e.idle()
	if !e.svc.IsStarted(uuid.MustParse(id)) || len(e.daemon.starts()) != 1 || e.lifeStarts(slot) != starts {
		t.Fatalf("not started: %v", e.daemon.starts())
	}
}

func TestAnAgentWithNoWorktreeIsQueuedForAnotherOnceItsLateDaemonIsGivenUp(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-given-up", "go")
	slot := *d.Agent.WorkspaceRowID
	e.leaseWaits()
	e.late(true)
	e.runtime(slot, apigen.WorkspaceRuntimeStatusFailed.String())
	e.pass()
	if n := len(e.payloads(agents.EventRequeued)); n != 0 {
		t.Fatalf("%d AgentRequeued within the time", n)
	}
	e.late(false)
	e.pass()
	if r := e.row(d.Agent.AgentID); r.ProvisionFailures != 1 || len(e.payloads(agents.EventRequeued)) != 1 {
		t.Fatalf("not requeued: %+v", r)
	}
}

// A project agent waits QUEUED while its project's one workspace is started over in place.
func TestAProjectWorkspaceIsNotStartedInPlaceWhileItsDaemonIsLate(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	w, err := e.q.InsertProjectSlot(context.Background(), store.InsertProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	e.late(true)
	e.runtime(w.ID, apigen.WorkspaceRuntimeStatusFailed.String())
	e.pass()
	e.pass()
	if a := e.agentRow(desk); a.RunState != apigen.AgentRunStateQueued.String() || e.lifeStarts(w.ID) != 0 {
		t.Fatalf("the desk is %s, %d starts within the time", a.RunState, e.lifeStarts(w.ID))
	}
	e.late(false)
	e.pass()
	if e.lifeStarts(w.ID) != 1 {
		t.Fatalf("%d starts after the time", e.lifeStarts(w.ID))
	}
}

func TestAnAgentWithAWorktreeDoesNotStartItsWorkspaceWhileItsDaemonIsLate(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-late-worktree", "go")
	e.daemon.setLive(slot, false)
	e.late(true)
	e.runtime(slot, apigen.WorkspaceRuntimeStatusFailed.String())
	before := e.lifeStarts(slot)
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(id), "go on", false, ""); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if r := e.row(id); e.lifeStarts(slot) != before || r.StartRefusal != nil || r.PendingText == nil {
		t.Fatalf("%d starts within the time: %+v", e.lifeStarts(slot)-before, r)
	}
	e.late(false)
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("%d starts after the time", e.lifeStarts(slot)-before)
	}
}

func TestTheCleanupDoesNotStartAWorkspaceWhileItsDaemonIsLate(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-late-cleanup", "go")
	e.daemon.setLive(slot, false)
	long := time.Now().Add(-time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.ObsoleteAt = apigen.AgentStateObsolete.String(), ptr("DONE"), &long
		a.LastActivityAt, a.PendingText = &long, nil
	})
	e.late(true)
	e.runtime(slot, apigen.WorkspaceRuntimeStatusFailed.String())
	before := e.lifeStarts(slot)
	e.pass()
	if e.lifeStarts(slot) != before || len(e.payloads(agents.EventCleanupDeferred)) != 0 {
		t.Fatalf("%d starts within the time, deferred %v", e.lifeStarts(slot)-before, e.payloads(agents.EventCleanupDeferred))
	}
	e.late(false)
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("%d starts after the time", e.lifeStarts(slot)-before)
	}
}
