package agents_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent that never ran gets its stopped workspace started, also without an instruction (qits-5463). One
// that ran waits for a turn there (qits-4237).

// stoppedRow makes the slot STOPPED, with no lease and no daemon.
func (e *env) stoppedRow(slot int64) {
	e.t.Helper()
	e.daemon.setLive(slot, false)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError, w.LeaseID, w.TargetID = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil, nil
	})
}

// besideStopped dispatches workID with no instruction while the repository has one workspace, stopped with the
// stopped agent in it. lifeStarts counts from the dispatch on.
func (e *env) besideStopped(workID string) (id string, slot int64) {
	e.t.Helper()
	first, slot := e.placed("w-first", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
		e.t.Fatal(err)
	}
	e.stoppedRow(slot)
	e.life.read(func(f *fakeLife) { f.starts = nil })
	d := e.dispatch(workID, "")
	if d.Agent.WorkspaceRowID == nil || *d.Agent.WorkspaceRowID != slot {
		e.t.Fatalf("not placed beside the stopped agent: %+v", d.Agent)
	}
	return d.Agent.AgentID, slot
}

func (e *env) phaseOf(id string) string {
	e.t.Helper()
	a, err := e.svc.Get(context.Background(), uuid.MustParse(id))
	if err != nil {
		e.t.Fatal(err)
	}
	return phase(a)
}

func TestAnAgentThatNeverRanGetsItsStoppedWorkspaceStarted(t *testing.T) {
	var log bytes.Buffer
	e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&log, nil)) })
	id, slot := e.besideStopped("w-never-ran")
	e.pass()
	if n := e.lifeStarts(slot); n != 1 {
		t.Fatalf("%d starts of the workspace", n)
	}
	if p := e.phaseOf(id); p != "PROVISIONING" {
		t.Fatalf("its phase is %q", p)
	}
	if !strings.Contains(log.String(), `level=INFO msg="an agent never ran and its workspace is stopped: starting it for the agent's first start" agent=`+id) {
		t.Fatal("the log does not say why")
	}
	e.up(slot)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("not started: %+v", e.row(id))
	}
	// Its work is done and its workspace stops: now it waits for a turn.
	e.stoppedRow(slot)
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "", "the container ended")
	e.later(5 * time.Hour)
	e.pass()
	if n := e.lifeStarts(slot); n != 1 || e.phaseOf(id) != "" || e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("%d starts after it ran, phase %q", n, e.phaseOf(id))
	}
}

// A workspace that no node takes is asked for with pauses, and the agent says why it waits.
func TestTheFirstStartOfAnAgentIsAskedForWithPauses(t *testing.T) {
	for name, comesUp := range map[string]bool{"it stays stopped": false, "it comes up and stops before the agent ran": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.besideStopped("w-pauses")
			for m := range 60 {
				e.later(time.Duration(m) * time.Minute)
				for range 3 {
					e.pass()
					if comesUp {
						e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
						e.svc.Listener().DaemonDisconnected(slot)
						e.idle()
						e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "", "the container ended")
						e.idle()
					}
				}
			}
			// At 0, 1, 2, 4, 8, 16 and 32 minutes, or a little later each.
			if n := e.lifeStarts(slot); n < 5 || n > 7 {
				t.Fatalf("%d starts in an hour", n)
			}
			e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeError = ptr("no space available: 100 MiB") })
			if a, _ := e.svc.Get(context.Background(), uuid.MustParse(id)); phase(a) != "PROVISIONING" || a.PhaseDetail == nil {
				t.Fatalf("phase %q, %v", phase(a), a.PhaseDetail)
			}
		})
	}
}

// The limits of qits-5440 hold: workspace 1, 1, 2, and then the agent is STOPPED and its item blocked.
func TestTheFailedFirstStartsOfAnAgentAreLimited(t *testing.T) {
	e := newEnv(t)
	id, slot := e.besideStopped("w-limited")
	first := slot
	for i := range 3 {
		e.fails(slot, cloneFailed)
		e.pass()
		if i < 2 {
			slot = e.placedAgain(id, slot, time.Duration(i+1)*time.Hour)
			if (slot == first) != (i == 0) {
				t.Fatalf("after failure %d in workspace %d, the first is %d", i+1, slot, first)
			}
		}
	}
	r := e.row(id)
	if r.RunState != apigen.AgentRunStateStopped.String() || len(e.projects.blocked()) != 1 {
		t.Fatalf("not stopped at the limit: %+v", r)
	}
	before := e.lifeStarts(first) + e.lifeStarts(slot)
	e.stoppedRow(first)
	e.stoppedRow(slot)
	e.later(9 * time.Hour)
	e.pass()
	if n := e.lifeStarts(first) + e.lifeStarts(slot); n != before {
		t.Fatalf("%d starts after the limit", n-before)
	}
}

// Placed again after a failure in a workspace that is stopped by now, the agent still has its first start to make.
func TestAnAgentThatWasMovedIsStartedInItsNewWorkspace(t *testing.T) {
	e := newEnv(t)
	id, slot := e.besideStopped("w-moved")
	e.fails(slot, "fatal: loose object abc is corrupt")
	e.pass()
	e.later(time.Hour)
	e.pass()
	r := e.row(id)
	if r.WorkspaceID == nil || *r.WorkspaceID == slot {
		t.Fatalf("not moved: %+v", r)
	}
	before := e.lifeStarts(*r.WorkspaceID)
	e.later(2 * time.Hour)
	e.pass()
	if e.lifeStarts(*r.WorkspaceID) != before+1 {
		t.Fatal("its new workspace is not started")
	}
}

func TestWhoseStoppedWorkspaceIsNotStarted(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		agent func(a *store.AgentWorktree)
		slot  func(w *store.Workspace)
		item  func(e *env)
		phase string
	}{
		"it ran in another workspace": {agent: func(a *store.AgentWorktree) { a.StartedWorkspaceID = ptr(int64(1)) }},
		"it has a session":            {agent: func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") }},
		"it has a command":            {agent: func(a *store.AgentWorktree) { a.CommandID = ptr("cmd-1") }},
		"it is OBSOLETE": {agent: func(a *store.AgentWorktree) {
			a.State, a.ObsoleteAt = apigen.AgentStateObsolete.String(), &now
		}},
		"it is REMOVED": {agent: func(a *store.AgentWorktree) {
			a.State, a.RemovedAt = apigen.AgentStateRemoved.String(), &now
		}},
		"it is STOPPED":                            {agent: func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() }},
		"its item is closed":                       {agent: func(a *store.AgentWorktree) { a.EntityStatus = ptr("VERIFIED") }},
		"its workspace waits for the start itself": {slot: func(w *store.Workspace) { w.QueuedAt = &now }, phase: "PROVISIONING"},
		"another agent holds its item": {item: func(e *env) {
			e.projects.set(func(f *fakeProjects) {
				f.items = map[string]agents.WorkItem{"w-not": {ID: "w-not", Assignee: ptr("bob"), AssigneeType: ptr("USER"), AssigneeID: ptr("bob-1")}}
			})
		}, phase: "PROVISIONING"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			first, slot := e.placed("w-first", "go")
			if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
				t.Fatal(err)
			}
			e.up(slot) // so that nothing is asked for before the case is set
			e.daemon.setLive(slot, false)
			d := e.dispatch("w-not", "")
			id := d.Agent.AgentID
			if d.Agent.WorkspaceRowID == nil || *d.Agent.WorkspaceRowID != slot {
				t.Fatalf("not joined: %+v", d.Agent)
			}
			if c.agent != nil {
				e.setAgent(id, c.agent)
			}
			if c.item != nil {
				c.item(e)
			}
			e.stoppedRow(slot)
			if c.slot != nil {
				e.setWorkspace(slot, c.slot)
			}
			before := e.lifeStarts(slot)
			for i := range 5 {
				e.later(time.Duration(i) * time.Hour)
				e.pass()
			}
			if n := e.lifeStarts(slot); n != before {
				t.Fatalf("%d starts", n-before)
			}
			if r := e.row(id); r.State != apigen.AgentStateRemoved.String() && e.phaseOf(id) != c.phase {
				t.Fatalf("phase %q, want %q", e.phaseOf(id), c.phase)
			}
		})
	}
}

// Somebody stops the workspace before the agent ran: both stay stopped, also over a restart of the service,
// until a person wants the agent to run.
func TestAWorkspaceStoppedByAPersonStaysStoppedWithTheAgentThatNeverRan(t *testing.T) {
	stop := func(e *env, slot int64, by string) {
		e.stoppedRow(slot)
		e.svc.Port().ContainerStopped(context.Background(), slot, repoID, by, "stop-container by "+by)
		e.idle()
	}
	e := newEnv(t)
	id, slot := e.besideStopped("w-person")
	e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
	before := e.lifeStarts(slot)
	stop(e, slot, "alice")
	e.later(5 * time.Hour)
	e.pass()
	e.restarted()
	e.pass()
	r := e.row(id)
	if n := e.lifeStarts(slot); n != before || r.RunState != apigen.AgentRunStateStopped.String() || r.WorkspaceID == nil ||
		r.StartRefusal == nil || !strings.Contains(*r.StartRefusal, "stopped by alice") {
		t.Fatalf("%d starts, %+v", n-before, r)
	}
	if _, err := e.svc.Restart(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	if e.lifeStarts(slot) == before || e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatal("the restart does not start its workspace")
	}

	// The service gave the workspace back for its stopped agents, just as this one was placed there.
	e = newEnv(t)
	id, slot = e.besideStopped("w-raced")
	stop(e, slot, "qits-workspaces")
	e.later(time.Hour)
	e.pass()
	if e.lifeStarts(slot) == 0 || e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("not started: %+v", e.row(id))
	}

	// One that has a turn to hear is started again, as ever.
	e = newEnv(t)
	d := e.dispatch("w-turn", "go")
	id, slot = d.Agent.AgentID, *d.Agent.WorkspaceRowID
	stop(e, slot, "alice")
	e.pass()
	if e.lifeStarts(slot) == 0 || e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("its turn does not start it: %+v", e.row(id))
	}
}
