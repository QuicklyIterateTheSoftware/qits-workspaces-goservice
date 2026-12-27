package agents_test

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// handedOver is a worker whose end was asked for, and who has written the state of its items.
func (e *env) handedOver() (id string, slot int64) {
	e.t.Helper()
	w, slot := e.atWork()
	e.endWorker(w.ID, false)
	e.pass()
	e.turnOver(w.ID)
	return w.ID, slot
}

// A daemon from before qits-5499 ignores that it is asked for the whole workspace, and one may have forgotten the
// worker: neither says that nothing is left there.
func TestACheckThatIsNotOfTheWholeWorkspaceHoldsAWorker(t *testing.T) {
	for name, c := range map[string]struct {
		status    int
		body, why string
	}{
		"an older daemon":                   {200, `{"clean":true,"delivered":true,"dirty":[],"unpushed":[],"inRelease":[]}`, "of a version that looks at the agent's own worktrees alone"},
		"one that does not know the worker": {404, `{"code":"NO_SUCH_AGENT","message":"No agent here has that id"}`, "does not know the worker"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			e.daemon.on(func(c2 call) (*daemonhost.Answer, error) {
				if strings.HasSuffix(c2.path, "/"+daemonhost.VerbCleanupCheck) {
					return answer(c.status, c.body), nil
				}
				return nil, nil
			})
			id, slot := e.handedOver()
			e.pass()
			e.pass()
			if got := e.worker(id); got.State != apigen.WorkerStateEnding || e.row(id).State != "ACTIVE" || e.discarded(slot) || !strings.Contains(deref(got.HeldBecause), c.why) {
				t.Fatalf("%s, held because %q", got.State, deref(got.HeldBecause))
			}
			if got := e.endWorker(id, true); !strings.Contains(deref(got.LeftOver), "It is not known what it left: ") || !strings.Contains(deref(got.LeftOver), c.why) {
				t.Fatalf("it left %q", deref(got.LeftOver))
			}
			e.pass()
			if !e.workerGone(id, slot) {
				t.Fatalf("%+v", e.worker(id))
			}
		})
	}
}

// slowCheck has the daemon answer the check once release is called, and says when it is asked.
func (e *env) slowCheck(body string) (asked chan struct{}, release func()) {
	asked, let := make(chan struct{}, 9), make(chan struct{})
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			asked <- struct{}{}
			<-let
			return answer(200, body), nil
		}
		return nil, nil
	})
	release = sync.OnceFunc(func() { close(let) })
	e.t.Cleanup(release) // a test that failed must not wait for it
	return asked, release
}

// inTime is a pass that must not wait for the daemon's answer.
func (e *env) inTime() {
	e.t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); e.svc.Reconcile(context.Background()) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		e.t.Fatal("the pass waits for the check of a worker")
	}
}

// eventually waits for what the scheduler does while a check is under way: it is never idle then.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for until := time.Now().Add(10 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("never: " + what)
		}
	}
}

// inCheck is a worker that handed over and is being checked. It is asked for once until release is called.
func (e *env) inCheck() (id string, slot int64, asked chan struct{}, release func()) {
	e.t.Helper()
	w, slot := e.atWork()
	e.endWorker(w.ID, false)
	e.pass()
	e.frame(slot, w.ID, "BUSY", "UserPromptSubmit", ptr(false))
	asked, release = e.slowCheck(`{"clean":true,"delivered":true,"whole":true}`)
	e.sendFrame(slot, w.ID, "IDLE", "Stop", true)
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		e.t.Fatal("the worker is not checked")
	}
	return w.ID, slot, asked, release
}

// sendFrame is frame, but does not wait for the scheduler.
func (e *env) sendFrame(slot int64, id, state, hook string, awaiting bool) {
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentActivity{CommandID: ptr("cmd-" + id), SessionID: ptr("session-1"),
		State: &state, HookEvent: &hook, At: time.Now().UnixMilli(), AgentID: &id, AwaitingInput: &awaiting})
}

func TestTheCheckOfAWorkerHoldsNobodyUp(t *testing.T) {
	e := newWorkers(t)
	other, _ := e.atWork()
	id, slot, asked, release := e.inCheck()
	// The others go on: one hears a message.
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(other.ID), "And now this.", false, "alice"); err != nil {
		t.Fatal(err)
	}
	e.inTime()
	eventually(t, "the message is told", func() bool { return slices.Contains(e.daemon.turns(), "And now this.") })
	e.inTime()
	if len(asked) != 0 || e.row(id).State != "ACTIVE" {
		t.Errorf("asked %d more times, the worker is %s", len(asked), e.row(id).State)
	}
	release()
	e.idle()
	e.pass()
	if !e.workerGone(id, slot) {
		t.Fatalf("%+v", e.worker(id))
	}
}

func TestAWorkerThatBeganATurnDuringItsCheckIsNotEnded(t *testing.T) {
	e := newWorkers(t)
	id, slot, _, release := e.inCheck()
	e.sendFrame(slot, id, "BUSY", "UserPromptSubmit", false)
	eventually(t, "the turn is known", func() bool { return e.row(id).WaitingSince == nil })
	release()
	e.idle()
	e.pass()
	if e.row(id).State != "ACTIVE" || e.discarded(slot) {
		t.Fatalf("%+v", e.worker(id))
	}
	e.frame(slot, id, "IDLE", "Stop", ptr(true))
	e.pass()
	if !e.workerGone(id, slot) {
		t.Fatalf("%+v", e.worker(id))
	}
}

// What the turn left is not in the answer to the check that began before it.
func TestAWorkerThatHadATurnDuringItsCheckIsCheckedAgain(t *testing.T) {
	e := newWorkers(t)
	id, slot, asked, release := e.inCheck()
	before := e.row(id).WaitingSince
	e.sendFrame(slot, id, "BUSY", "UserPromptSubmit", false)
	eventually(t, "the turn is known", func() bool { return e.row(id).WaitingSince == nil })
	e.sendFrame(slot, id, "IDLE", "Stop", true)
	eventually(t, "its end is known", func() bool { at := e.row(id).WaitingSince; return at != nil && at.After(*before) })
	e.inTime()
	time.Sleep(100 * time.Millisecond)
	if len(asked) != 0 {
		t.Error("a second check began beside the first")
	}
	release()
	e.idle()
	e.pass()
	if len(asked) != 1 || !e.workerGone(id, slot) {
		t.Fatalf("checked %d more times: %+v", len(asked), e.worker(id))
	}
}

// A panic outside of the pass would stop the service.
func TestAPanicInTheCheckOfAWorkerIsCaught(t *testing.T) {
	e := newWorkers(t)
	var log bytes.Buffer
	e.svc.Log = slog.New(slog.NewTextHandler(&log, nil))
	checks := 0
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			if checks++; checks == 1 {
				panic("no answer like that")
			}
		}
		return nil, nil
	})
	id, slot := e.handedOver()
	e.pass()
	if checks != 1 || e.row(id).State != "ACTIVE" || !strings.Contains(log.String(), "the check of a worker failed") || !strings.Contains(log.String(), "no answer like that") {
		t.Fatalf("%d checks, %+v, logged %s", checks, e.worker(id), log.String())
	}
	// It is checked again after the pause between two checks.
	if _, err := e.db.Exec(context.Background(), "update worker set checked_at = checked_at - interval '1 hour' where agent_id = $1", id); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.pass()
	if checks != 2 || !e.workerGone(id, slot) {
		t.Fatalf("%d checks, %+v", checks, e.worker(id))
	}
}
