package agents_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What the independent check of qits-5421 found.

// crash: the worker's harness is killed.
func (e *env) crash(id string) {
	e.t.Helper()
	code := 137
	e.svc.Listener().DaemonFrame(*e.row(id).WorkspaceID, daemonproto.AgentHarnessExit{AgentID: &id, CommandID: ptr("c"), ExitCode: &code,
		StoppedBy: ptr(agents.StoppedByKilled)})
	e.idle()
}

func (e *env) handovers() (n int) {
	want := notify.WrapNotification(agents.WorkerHandoverText)
	for _, turn := range e.daemon.turns() {
		if turn == want {
			n++
		}
	}
	return n
}

// Another instance of this service may have placed the agent in a workspace that the worker's row does not name.
func TestTheEndDiscardsTheAgentsOwnWorkspaceToo(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	other, err := e.life.CreateStandingSlot(context.Background(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(context.Background(), "update worker set workspace_id = $1", other.ID); err != nil {
		t.Fatal(err)
	}
	e.endWorker(w.ID, true)
	e.pass()
	if e.worker(w.ID).State != apigen.WorkerStateEnded || !e.discarded(slot) || !e.discarded(other.ID) {
		t.Fatalf("%+v, its own discarded %v, the named one %v", e.worker(w.ID), e.discarded(slot), e.discarded(other.ID))
	}
}

func TestACrashDuringTheHandoverHasItToldAgain(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.endWorker(w.ID, false)
	e.pass()
	e.frame(slot, w.ID, "BUSY", "UserPromptSubmit", ptr(false))
	e.pass()
	e.crash(w.ID)
	e.pass()
	e.frame(slot, w.ID, "IDLE", "SessionStart", ptr(true)) // the new harness has nothing to do
	e.pass()
	e.pass()
	if e.row(w.ID).State != "ACTIVE" || e.handovers() != 2 {
		t.Fatalf("told %d times: %+v", e.handovers(), e.worker(w.ID))
	}
	e.turnOver(w.ID)
	e.pass()
	if !e.workerGone(w.ID, slot) || e.handovers() != 2 {
		t.Fatalf("told %d times: %+v", e.handovers(), e.worker(w.ID))
	}
}

func TestAWorkerEndsOnlyOnceItsRemovalIsPublished(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.bus.Refuse(errors.New("the outbox is away"))
	e.endWorker(w.ID, true)
	e.pass()
	if got := e.worker(w.ID); e.row(w.ID).State != "REMOVED" || got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "outbox is away") ||
		e.discarded(slot) {
		t.Fatalf("%+v", got)
	}
	e.restarted() // what is not out yet is in the row
	e.bus.Refuse(nil)
	e.pass()
	e.pass()
	removed := e.payloads(agents.EventRemoved)
	if !e.workerGone(w.ID, slot) || len(removed) != 1 || removed[0]["agentId"] != w.ID || removed[0]["reason"] != agents.RemovedDiscarded ||
		removed[0]["discardedBy"] != "bob" || removed[0]["workspaceId"] == nil || removed[0]["tokenSubject"] == nil {
		t.Fatalf("%+v, published %v", e.worker(w.ID), removed)
	}
}

// This service stopped between the removal and its event.
func TestARemovalThatWasNeverPublishedIs(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	if _, err := e.db.Exec(context.Background(), "update worker set ending_at = now(), ending_by = 'bob'"); err != nil {
		t.Fatal(err)
	}
	e.setAgent(w.ID, func(a *store.AgentWorktree) { a.State, a.RunState, a.RemovedAt = "REMOVED", "STOPPED", ptr(time.Now()) })
	e.pass()
	e.pass()
	if removed := e.payloads(agents.EventRemoved); len(removed) != 1 || removed[0]["agentId"] != w.ID || e.worker(w.ID).State != apigen.WorkerStateEnded {
		t.Fatalf("%+v, published %v", e.worker(w.ID), removed)
	}
}

func TestTheForcedLookOutlastsTheDaemonsAskOfTheOrigins(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	e.endWorker(w.ID, true)
	asked := false
	for _, c := range e.daemon.callsTo("GET", "/"+daemonhost.VerbCleanupCheck) {
		asked = true
		// The daemon asks the origins for up to 15 s before it answers. The caller of the end does not wait for ever.
		if c.within < 17*time.Second || c.within > 20*time.Second {
			t.Errorf("it had %s", c.within)
		}
	}
	if !asked {
		t.Fatal("nobody looked")
	}
}

// The answers of the real daemon (qits-5499) for a STANDING agent with a commit and a file in the platform's checkout,
// where a worker works: only the check of the whole workspace says so.
func TestWhatTheDaemonSaysOfAStandingAgentHoldsAWorker(t *testing.T) {
	const (
		whole = `{"clean":false,"delivered":false,"dirty":["/workspace/base"],"unpushed":[{"repository":"/workspace/base","branch":"ticket/t-9","commits":1}],"inRelease":[],"busy":false,"whole":true}`
		part  = `{"clean":true,"delivered":true,"dirty":[],"unpushed":[],"inRelease":[],"busy":false}`
	)
	e := newWorkers(t)
	w, slot := e.atWork()
	if req := e.startRequest(w.ID); !req.Standing {
		t.Fatalf("it is not started as a standing agent: %+v", req)
	}
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		switch {
		case !strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck):
			return nil, nil
		case c.query == "whole=true":
			return answer(200, whole), nil
		}
		return answer(200, part), nil
	})
	e.endWorker(w.ID, false)
	e.pass()
	e.turnOver(w.ID)
	e.pass()
	turns := e.daemon.turns()
	if got := e.worker(w.ID); got.State != apigen.WorkerStateEnding || e.discarded(slot) || !strings.Contains(turns[len(turns)-1], "ticket/t-9") {
		t.Fatalf("held because %q, told %q", deref(got.HeldBecause), turns)
	}
	if got := e.endWorker(w.ID, true); !strings.Contains(deref(got.LeftOver), "1 unpushed commit(s)") || !strings.Contains(deref(got.LeftOver), "ticket/t-9") {
		t.Fatalf("%+v", got)
	}
}

func TestARequestThatIsSentAgainMakesNoSecondWorker(t *testing.T) {
	e := newWorkers(t)
	create := func(key string) agents.Worker {
		t.Helper()
		w, err := e.svc.CreateWorker(context.Background(), "go", key, "alice", 1, apigen.AgentHarness{})
		if err != nil {
			t.Fatal(err)
		}
		e.idle()
		return w
	}
	first := create("queue-7")
	e.life.read(func(f *fakeLife) { f.room = 0 }) // the first has taken the room
	if again := create("queue-7"); again.ID != first.ID {
		t.Fatalf("%s and %s", first.ID, again.ID)
	}
	e.life.read(func(f *fakeLife) { f.room = 10 })
	if other := create("queue-8"); other.ID == first.ID {
		t.Fatal("another request was answered with the first worker")
	}
	if a, b := create(""), create(""); a.ID == b.ID {
		t.Fatal("without a key each request makes one")
	}
	e.endWorker(first.ID, true)
	e.pass()
	if again := create("queue-7"); again.ID != first.ID || again.State != apigen.WorkerStateEnded {
		t.Fatalf("%+v", again)
	}
	// Two instances of this service get it at once: the database lets one of them have the key.
	if _, err := e.db.Exec(context.Background(), "update worker set request_key = 'queue-8' where agent_id = $1", first.ID); err == nil {
		t.Fatal("two workers have one request key")
	}
}

func TestAStoppedWorkerThatHoldsItemsIsStartedToHandOver(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{w.ID: {item("qits-1", "READY_FOR_DEV")}} })
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(w.ID), "alice"); err != nil {
		t.Fatal(err)
	}
	e.endWorker(w.ID, false)
	for range 4 {
		e.pass()
		e.up(slot)
	}
	if e.row(w.ID).State != "ACTIVE" || e.handovers() != 1 {
		t.Fatalf("told %d times: %+v, %+v", e.handovers(), e.worker(w.ID), e.row(w.ID))
	}
	e.turnOver(w.ID)
	e.pass()
	if !e.workerGone(w.ID, slot) {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestAStoppedWorkerWithoutItemsEndsAsItIs(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(w.ID), "alice"); err != nil {
		t.Fatal(err)
	}
	starts := len(e.daemon.starts())
	e.endWorker(w.ID, false)
	e.pass()
	if !e.workerGone(w.ID, slot) || len(e.daemon.starts()) != starts || e.handovers() != 0 {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestAWorkerThatKeepsCrashingIsStartedAfterAGrowingPause(t *testing.T) {
	e := newWorkers(t)
	var ahead atomic.Int64
	e.svc.SetClock(func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })
	on := func(d time.Duration) { ahead.Add(int64(d)) }
	w, _ := e.atWork()
	starts := func() int { return len(e.daemon.starts()) }
	n := starts()
	e.crash(w.ID)
	e.pass()
	if starts() != n+1 {
		t.Fatalf("the first crash: %d starts, not %d", starts(), n+1)
	}
	for i, pause := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		n = starts()
		e.crash(w.ID)
		e.pass()
		e.pass()
		if got := e.worker(w.ID); starts() != n || !strings.Contains(deref(got.StartRefusal), itoa(int64(i+2))+" times in a row (KILLED, exit code 137)") {
			t.Fatalf("crash %d: %d more starts, %q", i+2, starts()-n, deref(got.StartRefusal))
		}
		on(pause - time.Second)
		e.pass()
		if starts() != n {
			t.Fatalf("crash %d: started before %s", i+2, pause)
		}
		on(2 * time.Second)
		e.pass()
		if got := e.worker(w.ID); starts() != n+1 || got.StartRefusal != nil {
			t.Fatalf("crash %d: %d starts after %s, %q", i+2, starts()-n, pause, deref(got.StartRefusal))
		}
	}
	// One that lived long enough begins anew.
	on(config.AgentDefaults().UnaskedExitWindow + time.Minute)
	n = starts()
	e.crash(w.ID)
	e.pass()
	if starts() != n+1 {
		t.Fatal("a crash after a long life waits")
	}
}

func TestAnEndingWorkerWithoutItsWorkspaceGetsNoOther(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.endWorker(w.ID, false)
	if err := e.life.Discard(context.Background(), slot, "gone"); err != nil {
		t.Fatal(err)
	}
	e.daemon.setLive(slot, false)
	made := 0
	e.life.read(func(f *fakeLife) { made = len(f.created) })
	e.pass()
	e.pass()
	now := 0
	e.life.read(func(f *fakeLife) { now = len(f.created) })
	if got := e.worker(w.ID); got.State != apigen.WorkerStateEnded || now != made || !strings.Contains(deref(got.LeftOver), "not known") {
		t.Fatalf("%d more workspaces: %+v", now-made, got)
	}
	if removed := e.payloads(agents.EventRemoved); len(removed) != 1 {
		t.Fatalf("%v", removed)
	}
}

func TestAWorkerThatCouldNotBeFilledIsRefused(t *testing.T) {
	e := newWorkers(t)
	e.life.read(func(f *fakeLife) {
		f.roomErr = &lifecycle.Refusal{Status: 409, Code: lifecycle.CodeWorkerNotFilled, Message: "no mirror"}
	})
	_, err := e.svc.CreateWorker(context.Background(), "go", "", "alice", 1, apigen.AgentHarness{})
	if r := refusal(t, err, 409); r.Code != lifecycle.CodeWorkerNotFilled {
		t.Fatalf("%+v", r)
	}
	if all, err := e.svc.Workers(context.Background(), true); err != nil || len(all.Workers) != 0 {
		t.Fatalf("%+v %v", all, err)
	}
}
