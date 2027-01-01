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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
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
	for harness, want := range map[apigen.AgentHarness]any{apigen.AgentHarnessAgy: notify.WrapNotification(agents.ResumeText), apigen.AgentHarnessClaude: nil} {
		t.Run(harness.String(), func(t *testing.T) {
			e := newWorkers(t)
			id, slot := e.startedAs(harness)
			got, _ := e.daemon.starts()[0].body["instruction"].(string)
			if harness == apigen.AgentHarnessClaude {
				if got != "<q.n>go</q.n>" {
					t.Fatalf("first told %q", got)
				}
			} else if !strings.HasPrefix(got, "<q.n>go</q.n>\n\n<q.n>") ||
				!strings.HasSuffix(got, "</q.n>") ||
				!strings.Contains(got, "/claude-home/.claude/projects/-workspace-base-qits/memory") ||
				!strings.Contains(got, "MEMORY.md") ||
				!strings.Contains(got, "summarised") ||
				!strings.Contains(got, "qits help guide") {
				t.Fatalf("first told %q", got)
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

// After a crash the daemon has a last word of both harnesses, and says them in any order when it connects.
func TestTheOldHarnesssWordSaidAgainDoesNotHideThePresentOnes(t *testing.T) {
	for name, order := range map[string][]int{"the old one first": {0, 1}, "the old one last": {1, 0}} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			id, slot := e.startedAs(apigen.AgentHarnessAgy)
			first := *e.row(id).CommandID
			e.svc.Listener().DaemonFrame(slot, daemonproto.AgentHarnessExit{AgentID: &id, CommandID: &first, ExitCode: ptr(1), StoppedBy: ptr(agents.StoppedBySelf)})
			e.idle()
			e.pass()
			second, now := *e.row(id).CommandID, e.clock()
			if second == first {
				t.Fatal("not started again")
			}
			words := []daemonproto.AgentActivity{
				{CommandID: &first, State: ptr("BUSY"), HookEvent: ptr("PreInvocation"), AwaitingInput: ptr(false), At: now.Add(-time.Minute).UnixMilli()},
				{CommandID: &second, State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), At: now.UnixMilli()},
			}
			e.svc.Listener().DaemonDisconnected(slot)
			e.connected(slot, 0)
			for _, i := range order {
				words[i].AgentID, words[i].SessionID = &id, ptr("session-1")
				e.svc.Listener().DaemonFrame(slot, words[i])
				e.idle()
			}
			if e.row(id).WaitingSince == nil {
				t.Error("it is not seen to wait for input")
			}
			e.pass() // the new connection starts it anew, which finds it running
			e.setAgent(id, func(a *store.AgentWorktree) { a.CommandID = &second })
			e.later(4 * time.Minute)
			e.pass()
			if w := e.worker(id); w.StartRefusal != nil {
				t.Errorf("a healthy worker: %s", *w.StartRefusal)
			}
		})
	}
}

// Only the daemon sees that a session's files are gone; it then begins a new one with the same text.
func TestTheResumeTextFitsANewSession(t *testing.T) {
	if s := agents.ResumeText; strings.Contains(s, "this is the same session") ||
		!strings.Contains(s, "this is a new session") ||
		!strings.Contains(s, "qits help guide") ||
		!strings.Contains(s, "MEMORY.md") {
		t.Fatal(s)
	}
}

// A worker created with no prompt falls back to the standing initial prompt; on Antigravity it still gets the notes hint (qits-5912).
func TestAnEmptyPromptWorkerGetsTheNotesHintOnlyOnAntigravity(t *testing.T) {
	for _, harness := range []apigen.AgentHarness{apigen.AgentHarnessAgy, apigen.AgentHarnessClaude} {
		t.Run(harness.String(), func(t *testing.T) {
			e := newWorkers(t)
			w := e.newWorker("")
			e.setAgent(w.ID, func(a *store.AgentWorktree) { a.Harness = harness.String() })
			slot := *e.row(w.ID).WorkspaceID
			e.up(slot)
			e.pass()
			e.pass()
			starts := e.daemon.starts()
			if len(starts) != 1 {
				t.Fatalf("%d starts", len(starts))
			}
			got, _ := starts[0].body["instruction"].(string)
			if harness == apigen.AgentHarnessClaude {
				if got != notify.WrapNotification(agents.DefaultStandingInitialPrompt) {
					t.Fatalf("claude told %q", got)
				}
				return
			}
			if !strings.HasPrefix(got, notify.WrapNotification(agents.DefaultStandingInitialPrompt)+"\n\n<q.n>") ||
				!strings.HasSuffix(got, "</q.n>") ||
				!strings.Contains(got, "/claude-home/.claude/projects/-workspace-base-qits/memory") ||
				!strings.Contains(got, "MEMORY.md") ||
				!strings.Contains(got, "summarised") {
				t.Fatalf("agy told %q", got)
			}
		})
	}
}

// Retrying a failed Antigravity worker start must not duplicate the shared notes hint (qits-5912).
func TestARetriedAntigravityWorkerStartDoesNotDuplicateTheNotesHint(t *testing.T) {
	e := newWorkers(t)
	accepted := false
	e.svc.AgyTermsAccepted = func(context.Context) bool { return accepted }
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method != "POST" || c.path != daemonhost.AgentWorktrees || c.body["agyTermsAccepted"] == true {
			return nil, nil
		}
		return &daemonhost.Answer{Status: 409, Body: []byte(`{"message":"Antigravity asks for its terms"}`)}, nil
	})
	id := e.newWorker("go").ID
	e.setAgent(id, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })
	slot := *e.row(id).WorkspaceID
	e.up(slot)
	e.pass()
	e.pass()
	accepted = true
	e.later(time.Minute)
	e.pass()
	starts := e.daemon.starts()
	if len(starts) < 2 {
		t.Fatalf("%d starts", len(starts))
	}
	first, _ := starts[0].body["instruction"].(string)
	for i, s := range starts {
		got, _ := s.body["instruction"].(string)
		if got != first {
			t.Fatalf("start %d instruction changed:\nfirst: %q\ngot:   %q", i, first, got)
		}
	}
	if !strings.HasPrefix(first, "<q.n>go</q.n>\n\n<q.n>") ||
		!strings.HasSuffix(first, "</q.n>") ||
		strings.Count(first, "/claude-home/.claude/projects/-workspace-base-qits/memory") != 1 ||
		strings.Count(first, "Shared notes:") != 1 {
		t.Fatalf("unexpected retried instruction: %q", first)
	}
	if got := e.worker(id).StartRefusal; got != nil {
		t.Fatalf("still refused: %s", *got)
	}
}

// A worker whose sign-in failed takes nothing that it is told, so its end does not wait for that. What the workspace
// holds may still be a neighbour's that relied on it.
func TestAnAntigravityWorkerThatNeverBeganATurnEndsInOrder(t *testing.T) {
	for name, left := range map[string]bool{"nothing left": false, "something left": true} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			id, slot := e.startedAs(apigen.AgentHarnessAgy)
			e.endWorker(id, false)
			e.pass()
			if e.worker(id).State != apigen.WorkerStateEnding || e.row(id).State != apigen.AgentStateActive.String() {
				t.Fatalf("its first turn may still begin: %+v", e.worker(id))
			}
			if left {
				e.cleanupAnswers(inTheBase)
			}
			e.later(4 * time.Minute)
			for range 4 {
				e.pass()
			}
			if left {
				if w := e.worker(id); w.State != apigen.WorkerStateEnding || !strings.Contains(deref(w.HeldBecause), "fix-foo") {
					t.Fatalf("%+v", w)
				}
				return
			}
			if !e.workerGone(id, slot) {
				t.Fatalf("held: %q", deref(e.worker(id).HeldBecause))
			}
		})
	}
}

func TestAMessageThatWaitedForAnEndedWorkerIsLogged(t *testing.T) {
	const line = `level=WARN msg="a worker ended before it heard what waited for it: that is dropped" agent=`
	for name, waits := range map[string]bool{"one waits": true, "none waits": false} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			var log bytes.Buffer
			e.svc.Log = slog.New(slog.NewTextHandler(&log, nil))
			id, slot := e.startedAs(apigen.AgentHarnessAgy)
			if waits {
				e.daemon.on(func(c call) (*daemonhost.Answer, error) {
					if c.body["messageId"] == nil {
						return nil, nil
					}
					return &daemonhost.Answer{Status: 200, Body: []byte(`{"delivered":false,"state":"HELD","reason":"WORKING"}`)}, nil
				})
				if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(id), "Grüße: take the secret-looking one first.", false, "bob"); err != nil {
					t.Fatal(err)
				}
			}
			e.endWorker(id, false)
			e.later(4 * time.Minute)
			for range 4 {
				e.pass()
			}
			if !e.workerGone(id, slot) {
				t.Fatalf("held: %q", deref(e.worker(id).HeldBecause))
			}
			if got := strings.Contains(log.String(), line+id+" name="+e.worker(id).Name+" characters=41"); got != waits {
				t.Fatalf("logged: %v\n%s", got, log.String())
			}
			if strings.Contains(log.String(), "secret-looking") {
				t.Fatal("the log holds the message itself")
			}
		})
	}
}

// The start says whether the owner accepted Antigravity's terms. A daemon that refuses without that is heard with the
// name of the node, and asked again (qits-5626).
func TestAnAntigravityStartSaysWhetherItsTermsAreAccepted(t *testing.T) {
	e := newWorkers(t)
	accepted := false
	e.svc.AgyTermsAccepted = func(context.Context) bool { return accepted }
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method != "POST" || c.path != daemonhost.AgentWorktrees || c.body["agyTermsAccepted"] == true {
			return nil, nil
		}
		return &daemonhost.Answer{Status: 409, Body: []byte(`{"message":"Antigravity asks for its terms"}`)}, nil
	})
	id := e.newWorker("go").ID
	e.setAgent(id, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })
	slot := *e.row(id).WorkspaceID
	e.setWorkspace(slot, func(w *store.Workspace) { w.Node = ptr("lab") })
	e.up(slot)
	e.pass()
	e.pass()
	if got := e.daemon.starts()[0].body["agyTermsAccepted"]; got != nil {
		t.Fatalf("not accepted: %v", got)
	}
	if got := deref(e.worker(id).StartRefusal); got != "On the node lab: Antigravity asks for its terms" {
		t.Fatalf("refused with %q", got)
	}
	accepted = true
	e.later(time.Minute)
	e.pass()
	starts := e.daemon.starts()
	if got := starts[len(starts)-1].body["agyTermsAccepted"]; got != true {
		t.Fatalf("accepted: %v", got)
	}
	if got := e.worker(id).StartRefusal; got != nil {
		t.Fatalf("still refused: %s", *got)
	}
}

// No other harness has such a question, so qits-toggles is not asked for it.
func TestOnlyAnAntigravityStartAsksForItsTerms(t *testing.T) {
	e := newWorkers(t)
	e.svc.AgyTermsAccepted = func(context.Context) bool { t.Error("asked"); return true }
	e.startedAs(apigen.AgentHarnessClaude)
	if got := e.daemon.starts()[0].body["agyTermsAccepted"]; got != nil {
		t.Fatalf("%v", got)
	}
}
