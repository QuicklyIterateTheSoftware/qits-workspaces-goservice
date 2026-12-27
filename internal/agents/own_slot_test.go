package agents_test

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent whose workspace failed to start is started again in the same one, which keeps its volume and
// the partial clone in it (qits-3002, qits-5440). Every row here is read from the database.

// orphanSlotGrace is how long an empty workspace stays from its creation on, and a little more.
const orphanSlotGrace = 3 * time.Minute

const cloneFailed = "workspace-daemon self-provision failed: git clone exited 128"

func (e *env) fails(slot int64, why string) {
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), &why
	})
}

// ofRepository writes which repository the slot is of.
func (e *env) ofRepository(slot int64, id, project, name *string) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), `update workspace set repository_id = $2, repository_project = $3, repository_name = $4,
		repository_named_at = case when $4::text is not null then now() end where id = $1`, slot, id, project, name); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) created() (n int) {
	e.life.read(func(f *fakeLife) { n = len(f.created) })
	return n
}

func (e *env) discarded(slot int64) (yes bool) {
	e.life.read(func(f *fakeLife) { yes = slices.Contains(f.discards, slot) })
	return yes
}

// later moves the service's clock on.
func (e *env) later(by time.Duration) {
	at := time.Now().Add(by)
	e.svc.SetClock(func() time.Time { return at })
}

// requeued dispatches an agent whose workspace failed with why, and passes until it is QUEUED again.
func (e *env) requeued(workID, why string) (string, int64) {
	e.t.Helper()
	d := e.dispatch(workID, "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, why)
	e.pass()
	if r := e.row(d.Agent.AgentID); r.RunState != apigen.AgentRunStateQueued.String() || r.WorkspaceID != nil || r.ProvisionFailures != 1 {
		e.t.Fatalf("not queued again: %+v", r)
	}
	return d.Agent.AgentID, slot
}

func TestAnAgentsFailedWorkspaceIsStartedAgainInPlace(t *testing.T) {
	for name, byName := range map[string]bool{"a repository with its UUID": false, "by its project and name in one row": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.dispatch("w-in-place", "go")
			id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
			if byName {
				e.ofRepository(slot, nil, ptr("qits"), ptr("invoices"))
			}
			e.fails(slot, cloneFailed)
			before, starts := e.created(), e.lifeStarts(slot)
			e.pass()
			if q := e.payloads(agents.EventRequeued); len(q) != 1 || !strings.Contains(q[0]["detail"].(string), "start it again in place") {
				t.Fatalf("AgentRequeued %v", q)
			}
			e.pass()
			if e.lifeStarts(slot) != starts+1 || e.discarded(slot) || e.created() != before {
				t.Fatalf("%d starts, discarded %v, %d new workspaces", e.lifeStarts(slot)-starts, e.discarded(slot), e.created()-before)
			}
			e.up(slot)
			e.pass()
			if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot || !e.svc.IsStarted(uuid.MustParse(id)) || r.ProvisionFailures != 0 {
				t.Fatalf("not started in its own workspace: %+v", r)
			}
		})
	}
}

func TestAnAgentIsNotStartedInAWorkspaceOfAnotherRepository(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-elsewhere", "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, cloneFailed)
	e.ofRepository(slot, ptr("other"), nil, nil)
	starts := e.lifeStarts(slot)
	e.pass()
	e.pass()
	if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || *r.WorkspaceID == slot || e.lifeStarts(slot) != starts {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-starts, r)
	}
}

func TestAnAgentIsNotPutBesideAnotherWithItsWrapperBranch(t *testing.T) {
	for name, held := range map[string]bool{"held": true, "free": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			first, slot := e.placed("w-holder", "go")
			if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
				t.Fatal(err)
			}
			branch := "ticket/w-other"
			if held {
				branch = "ticket/w-holder"
			}
			d, err := e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: repoID, WrapperBranch: branch, WorkID: "w-other"})
			if err != nil {
				t.Fatal(err)
			}
			e.idle()
			if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || (*r.WorkspaceID != slot) != held {
				t.Fatalf("placed in %v, the holder's is %d", r.WorkspaceID, slot)
			}
		})
	}
}

// Its volume is on one node, which may be full or away: the agent does not wait for it.
func TestAnAgentWhoseWorkspaceIsRefusedOnItsNodeGoesElsewhere(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		change func(w *store.Workspace)
		stays  bool
	}{
		"refused on its node":            {change: func(w *store.Workspace) { w.Node = ptr("lab") }},
		"on no node yet":                 {change: func(w *store.Workspace) {}, stays: true},
		"waits for the old one's memory": {change: func(w *store.Workspace) { w.Node, w.QueuedAt = ptr("lab"), &now }, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.requeued("w-refused", cloneFailed)
			e.pass()
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available")
				c.change(w)
			})
			e.pass()
			if r := e.row(id); r.WorkspaceID == nil || (*r.WorkspaceID == slot) != c.stays {
				t.Fatalf("placed in %v, its own is %d", r.WorkspaceID, slot)
			}
			e.later(orphanSlotGrace)
			e.pass()
			if e.discarded(slot) == c.stays {
				t.Fatalf("its own workspace is discarded: %v", e.discarded(slot))
			}
		})
	}
}

func TestAWorkspaceThatStaysFailedIsGivenUpAfterThreeStarts(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-stays-failed", cloneFailed)
	before := e.lifeStarts(slot)
	for i, minutes := range []int{0, 2, 4} {
		e.later(time.Duration(minutes) * time.Minute)
		e.pass()
		if n := e.lifeStarts(slot) - before; n != i+1 || e.discarded(slot) || e.row(id).WorkspaceID != nil {
			t.Fatalf("%d starts after %d minutes, discarded %v: %+v", n, minutes, e.discarded(slot), e.row(id))
		}
	}
	e.later(time.Hour)
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID == slot || !e.discarded(slot) {
		t.Fatalf("not given up: %+v", r)
	}
}

// The provision fails before a pass sees it, so it is not counted as a failure of the agent's workspace,
// and the daemon that connected ends the backoff of its starts.
func TestAWorkspaceWhoseDaemonConnectsAndFailsAtOnceIsGivenUpAfterThreeStarts(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-fails-at-once", cloneFailed)
	before := e.lifeStarts(slot)
	for range 6 {
		e.pass()
		e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
		e.svc.Listener().DaemonDisconnected(slot)
		e.idle()
	}
	if r := e.row(id); e.lifeStarts(slot)-before != 3 || r.WorkspaceID == nil || *r.WorkspaceID == slot {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-before, r)
	}
}

// startingLife is a lifecycle whose starts are under way while starting says so.
type startingLife struct {
	*fakeLife
	starting *atomic.Bool
}

func (l startingLife) StartsNow(store.Workspace) bool { return l.starting.Load() }

func TestAWorkspaceIsNotGivenUpWhileItsStartIsUnderWay(t *testing.T) {
	var starting atomic.Bool
	e := newEnvWith(t, func(s *agents.Service) { s.Lifecycle = startingLife{s.Lifecycle.(*fakeLife), &starting} })
	id, slot := e.requeued("w-long-start", cloneFailed)
	for _, minutes := range []int{0, 2, 4} {
		e.later(time.Duration(minutes) * time.Minute)
		e.pass()
	}
	starting.Store(true)
	before := e.lifeStarts(slot)
	e.later(time.Hour)
	e.pass()
	if e.discarded(slot) || e.lifeStarts(slot) != before || e.row(id).WorkspaceID != nil {
		t.Fatalf("given up or started again: %+v", e.row(id))
	}
	starting.Store(false)
	e.pass()
	if !e.discarded(slot) {
		t.Fatal("not given up")
	}
}

// A cause that differs each time begins the count of the failures anew, so it never stops the agent.
func TestABrokenVolumeIsGivenUpWhateverItsCauses(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-causes", cloneFailed)
	for i, why := range []string{"no result", "the container failed"} {
		e.later(time.Duration(i+1) * time.Hour)
		e.pass()
		e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
		e.pass()
		if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot {
			t.Fatalf("not in its own workspace: %+v", r)
		}
		e.fails(slot, why)
		e.pass()
	}
	e.later(4 * time.Hour)
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || r.WorkspaceID == nil || *r.WorkspaceID == slot || !e.discarded(slot) {
		t.Fatalf("not given up: %+v", r)
	}
}

func TestACorruptCloneIsNotStartedAgain(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-corrupt", "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, "workspace-daemon self-provision failed: the existing checkout at /workspace/base is not a usable checkout")
	starts := e.lifeStarts(slot)
	e.pass()
	e.pass()
	if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || *r.WorkspaceID == slot || e.lifeStarts(slot) != starts {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-starts, r)
	}
	e.later(orphanSlotGrace)
	e.pass()
	if !e.discarded(slot) {
		t.Fatal("not discarded")
	}
}
