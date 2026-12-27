package agents_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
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

// A workspace that no node takes is asked for with pauses, however often, and the agent says why it waits. Also
// when each start ends as a stop: no daemon connected, or the row says that there is no room.
func TestTheFirstStartOfAnAgentIsAskedForWithPauses(t *testing.T) {
	for name, stops := range map[string]func(e *env, slot int64){
		"it stays stopped":           func(*env, int64) {},
		"it stops before its daemon": func(e *env, slot int64) { e.stops(slot, "") },
		"there is no room for it again": func(e *env, slot int64) {
			e.connects(slot)
			e.stops(slot, "", "no space available: 100 MiB")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.besideStopped("w-pauses")
			e.startAnswers(503, "")
			seen := e.lifeStarts(slot)
			for m := range 60 {
				e.later(time.Duration(m) * time.Minute)
				for range 3 {
					e.pass()
					if n := e.lifeStarts(slot); n != seen {
						seen = n
						stops(e, slot)
					}
				}
			}
			// At 0, 1, 2, 4, 8, 16 and 32 minutes, or a little later each.
			if n := e.lifeStarts(slot); n < 5 || n > 7 || e.row(id).ProvisionFailures != 0 {
				t.Fatalf("%d starts in an hour, %+v", n, e.row(id))
			}
			e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeError = ptr("no space available: 100 MiB") })
			if a, _ := e.svc.Get(context.Background(), uuid.MustParse(id)); phase(a) != "PROVISIONING" || a.PhaseDetail == nil {
				t.Fatalf("phase %q, %v", phase(a), a.PhaseDetail)
			}
		})
	}
}

// connects brings the slot up, and its daemon.
func (e *env) connects(slot int64) {
	e.t.Helper()
	e.up(slot)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.pass()
}

// stops stops the slot's container, by "" by itself, with the row's error if any.
func (e *env) stops(slot int64, by string, why ...string) {
	e.t.Helper()
	e.daemon.setLive(slot, false)
	e.svc.Listener().DaemonDisconnected(slot)
	e.idle()
	e.stoppedRow(slot)
	for _, w := range why {
		e.setWorkspace(slot, func(r *store.Workspace) { r.RuntimeError = &w })
	}
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, by, "the container exited with code 7")
	e.idle()
}

// startAnswers makes every daemon answer a start with status and body.
func (e *env) startAnswers(status int, body string) {
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method == http.MethodPost && c.path == daemonhost.AgentWorktrees {
			return answer(status, body), nil
		}
		return nil, nil
	})
}

// A workspace that comes up and stops again before its agent ran is started three times, with pauses. Then the
// agent is STOPPED and its item blocked, as after other failed starts; a restart begins anew.
func TestAWorkspaceThatStopsBeforeItsAgentRanIsNotStartedForEver(t *testing.T) {
	for name, c := range map[string]struct {
		status      int
		body        string
		instruction string
		agents      int
		restarts    bool // of the service, after each stop
	}{
		"its daemon answers 503":                 {status: 503, agents: 1},
		"its daemon refuses the start":           {status: 409, body: `{"message":"not ready"}`, agents: 1},
		"no answer to the start can be read":     {status: 200, body: "<html>", agents: 1},
		"the agent has a turn to hear":           {status: 503, instruction: "go", agents: 1},
		"the service is restarted between":       {status: 503, agents: 1, restarts: true},
		"five agents wait there for their start": {status: 503, agents: 5},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			first, slot := e.placed("w-first", "go")
			ids := []string{}
			for i := range c.agents {
				if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
					t.Fatal(err)
				}
				e.stoppedRow(slot)
				d := e.dispatch("w-loop-"+string(rune('a'+i)), c.instruction)
				if d.Agent.WorkspaceRowID == nil || *d.Agent.WorkspaceRowID != slot {
					t.Fatalf("elsewhere: %+v", d.Agent)
				}
				first = d.Agent.AgentID
				ids = append(ids, first)
			}
			for _, id := range ids {
				e.setAgent(id, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateRunning.String() })
			}
			e.startAnswers(c.status, c.body)
			// Nothing was asked for before this pass that still counts.
			e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
			e.life.read(func(f *fakeLife) { f.starts = nil })
			var at []int
			e.connects(slot)
			e.stops(slot, "")
			seen := 0
			for m := range 30 {
				e.later(time.Duration(m) * time.Minute)
				e.pass()
				if n := e.lifeStarts(slot); n != seen {
					at, seen = append(at, m), n
					e.connects(slot)
					e.stops(slot, "")
					if c.restarts {
						e.restarted()
						e.later(time.Duration(m) * time.Minute)
					}
				}
			}
			e.later(9 * time.Hour)
			e.pass()
			if n := e.lifeStarts(slot); n != seen {
				t.Fatalf("%d starts after the limit", n-seen)
			}
			if len(at) != 2 || !c.restarts && (seen != 2 || at[0] != 1 || at[1]-at[0] < 2) {
				t.Fatalf("%d starts after the first, at minutes %v", seen, at)
			}
			for _, id := range ids {
				if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || r.ProvisionFailures != 0 || r.StartRefusal == nil ||
					!strings.Contains(*r.StartRefusal, "came up and stopped again 3 times in a row before the agent ran (the container exited with code 7)") {
					t.Fatalf("not stopped with the reason: %+v, %q", r, deref(r.StartRefusal))
				}
			}
			if n := len(e.projects.blocked()); n != c.agents {
				t.Fatalf("%d items blocked", n)
			}
			e.daemon.on(nil)
			if _, err := e.svc.Restart(context.Background(), uuid.MustParse(ids[0]), "alice"); err != nil {
				t.Fatal(err)
			}
			e.idle()
			if e.lifeStarts(slot) == seen {
				t.Fatal("the restart does not start its workspace")
			}
			e.connects(slot)
			if !e.svc.IsStarted(uuid.MustParse(ids[0])) || e.row(ids[0]).StartRefusal != nil {
				t.Fatalf("not started: %+v", e.row(ids[0]))
			}
		})
	}
}

// A daemon that is not ready yet right after it connected is no failure while the workspace stays up.
func TestADaemonNotReadyYetIsNoFailedStart(t *testing.T) {
	e := newEnv(t)
	id, slot := e.besideStopped("w-not-ready")
	e.startAnswers(503, "")
	e.connects(slot)
	for i := range 10 {
		e.later(time.Duration(i) * time.Minute)
		e.pass()
	}
	if r := e.row(id); r.ProvisionFailures != 0 || r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("counted: %+v", r)
	}
	e.stops(slot, "") // one stop, then it runs: the count begins anew
	if r := e.row(id); r.ProvisionFailures != 1 {
		t.Fatalf("not counted: %+v", r)
	}
	e.daemon.on(nil)
	e.connects(slot)
	if r := e.row(id); r.ProvisionFailures != 0 || !e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("not started: %+v", r)
	}
}

// A start whose answer could not be read, in a workspace that then stops: with no sign of the agent it is started
// again, with one it ran and waits for a turn.
func TestAnUnreadStartInAWorkspaceThatStopped(t *testing.T) {
	for name, c := range map[string]struct{ sign, failed bool }{
		"nothing was heard of the agent":  {},
		"its harness was heard of":        {sign: true},
		"its workspace failed after that": {failed: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.besideStopped("w-unread")
			e.pass()
			e.startAnswers(200, "<html>")
			e.connects(slot)
			if r := e.row(id); r.StartedWorkspaceID == nil || *r.StartedWorkspaceID != slot || r.LastActivityAt != nil {
				t.Fatalf("not an unread start: %+v", r)
			}
			if c.sign {
				e.setAgent(id, func(a *store.AgentWorktree) { a.LastActivityAt = ptr(time.Now()) })
			}
			e.stops(slot, "")
			if c.failed {
				e.fails(slot, cloneFailed)
			}
			before := e.lifeStarts(slot)
			e.later(time.Hour)
			e.pass()
			if n := e.lifeStarts(slot) - before; (n == 1) == c.sign || n > 1 {
				t.Fatalf("%d starts", n)
			}
			if c.sign {
				return
			}
			e.daemon.on(nil)
			e.connects(slot)
			if !e.svc.IsStarted(uuid.MustParse(id)) {
				t.Fatalf("not started: %+v", e.row(id))
			}
		})
	}
}

// While its item is blocked by somebody else, the agent is not started; the end of the block starts it.
func TestABlockedItemHoldsTheFirstStart(t *testing.T) {
	e := newEnv(t)
	id, slot := e.besideStopped("w-blocked")
	mark := func(blocked bool, source, by *string) {
		t.Helper()
		if _, err := e.svc.MarkBlocked(context.Background(), "w-blocked", blocked, source, by); err != nil {
			t.Fatal(err)
		}
		e.idle()
	}
	mark(true, ptr("EXPLICIT"), ptr("anna"))
	before := e.lifeStarts(slot)
	for i := range 5 {
		e.later(time.Duration(i+1) * time.Hour)
		e.pass()
	}
	if n := e.lifeStarts(slot) - before; n != 0 || e.phaseOf(id) != "" {
		t.Fatalf("%d starts of a blocked item's workspace, phase %q", n, e.phaseOf(id))
	}
	mark(false, nil, nil)
	e.pass()
	if n := e.lifeStarts(slot) - before; n != 1 || e.phaseOf(id) != "PROVISIONING" {
		t.Fatalf("%d starts once the block is lifted, phase %q", n, e.phaseOf(id))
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
		"it ran in another workspace": {agent: func(a *store.AgentWorktree) { a.StartedWorkspaceID = ptr(int64(4711)) }},
		"it has a session":            {agent: func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") }},
		"it has a command":            {agent: func(a *store.AgentWorktree) { a.CommandID = ptr("cmd-1") }},
		"it was heard of":             {agent: func(a *store.AgentWorktree) { a.LastActivityAt = &now }},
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
