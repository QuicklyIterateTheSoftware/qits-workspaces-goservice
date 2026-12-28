package agents_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// startedAs is a worker with this harness that was started and has sent no hook yet.
func (e *env) startedAs(harness apigen.AgentHarness) (string, int64) {
	e.t.Helper()
	w := e.newWorker("go")
	e.setAgent(w.ID, func(a *store.AgentWorktree) { a.Harness = harness.String() })
	slot := *e.row(w.ID).WorkspaceID
	e.up(slot)
	e.pass()
	e.pass()
	if n := len(e.daemon.starts()); n != 1 {
		e.t.Fatalf("%d starts", n)
	}
	return w.ID, slot
}

// present is a hook of the harness that runs as this command.
func (e *env) present(slot int64, id, command, state, hook string) {
	e.t.Helper()
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentActivity{CommandID: &command, SessionID: ptr("session-1"), State: &state,
		HookEvent: &hook, At: e.clock().UnixMilli(), AgentID: &id, AwaitingInput: ptr(state != "BUSY")})
	e.idle()
}

// A resumed Antigravity session sends no hook without a turn, and then hears nothing (qits-5626).
func TestAResumedAntigravityWorkerGetsATurn(t *testing.T) {
	for harness, want := range map[apigen.AgentHarness]any{apigen.AgentHarnessAgy: agents.AgyResumeText, apigen.AgentHarnessClaude: nil} {
		t.Run(harness.String(), func(t *testing.T) {
			e := newWorkers(t)
			id, slot := e.startedAs(harness)
			if got := e.daemon.starts()[0].body["instruction"]; got != "go" {
				t.Fatalf("first told %v", got)
			}
			e.turnOver(id)
			e.pass()
			e.setAgent(id, func(a *store.AgentWorktree) { a.SaidID, a.PendingText = nil, nil })
			e.connected(slot, 0) // a new container: the agent is started there again
			e.pass()
			starts := e.daemon.starts()
			if len(starts) != 2 || starts[1].body["sessionId"] != "session-1" || starts[1].body["instruction"] != want {
				t.Fatalf("started again with %+v", starts[len(starts)-1].body)
			}
		})
	}
}

// No hook tells of a sign-in that fails with the first turn: that none came does.
func TestAnAntigravityWorkerThatBeginsNoTurnIsSaid(t *testing.T) {
	e := newWorkers(t)
	id, slot := e.startedAs(apigen.AgentHarnessAgy)
	e.pass()
	if w := e.worker(id); w.State != apigen.WorkerStateStarted || w.StartRefusal != nil {
		t.Fatalf("just started: %s %v", w.State, deref(w.StartRefusal))
	}
	e.later(4 * time.Minute)
	e.pass()
	if w := e.worker(id); w.State != apigen.WorkerStateStarted || w.StartRefusal == nil {
		t.Fatalf("without a turn: %s %v", w.State, deref(w.StartRefusal))
	}
	e.present(slot, id, *e.row(id).CommandID, "BUSY", "PreInvocation")
	e.pass()
	if w := e.worker(id); w.State != apigen.WorkerStateWorking || w.StartRefusal != nil {
		t.Fatalf("with a turn: %s %v", w.State, deref(w.StartRefusal))
	}
}

func TestAClaudeWorkerWorksFromItsStartOn(t *testing.T) {
	e := newWorkers(t)
	id, _ := e.startedAs(apigen.AgentHarnessClaude)
	e.pass()
	e.later(4 * time.Minute)
	e.pass()
	if w := e.worker(id); w.State != apigen.WorkerStateWorking || w.StartRefusal != nil {
		t.Fatalf("%s %v", w.State, deref(w.StartRefusal))
	}
}

// A harness that exits with an error leaves its last word, and its daemon says that again when it connects.
func TestAnAntigravityWorkerThatBeginsNoTurnAfterACrashIsSaid(t *testing.T) {
	e := newWorkers(t)
	id, slot := e.startedAs(apigen.AgentHarnessAgy)
	first := *e.row(id).CommandID
	e.present(slot, id, first, "BUSY", "PreInvocation")
	e.present(slot, id, first, "IDLE", "Stop")
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentHarnessExit{AgentID: &id, CommandID: &first, ExitCode: ptr(1), StoppedBy: ptr(agents.StoppedBySelf)})
	e.idle()
	e.pass()
	if n := len(e.daemon.starts()); n != 2 || *e.row(id).CommandID == first {
		t.Fatalf("%d starts, command %s", n, *e.row(id).CommandID)
	}
	e.later(4 * time.Minute)
	e.pass()
	if w := e.worker(id); w.StartRefusal == nil {
		t.Fatal("the old harness's word counts for the new one")
	}
	e.present(slot, id, first, "IDLE", "Stop")
	e.pass()
	if w := e.worker(id); w.StartRefusal == nil {
		t.Fatal("the old harness's word, said again, takes the refusal back")
	}
	e.present(slot, id, *e.row(id).CommandID, "BUSY", "PreInvocation")
	if w := e.worker(id); w.StartRefusal != nil {
		t.Fatalf("with a turn: %s", *w.StartRefusal)
	}
}

// Only the daemon sees that a session's files are gone; it then begins a new one with the same text.
func TestTheResumeTextFitsANewSession(t *testing.T) {
	if s := agents.AgyResumeText; strings.Contains(s, "this is the same session") || !strings.Contains(s, "this is a new session") {
		t.Fatal(s)
	}
}
