package agents_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Several workers in one workspace (qits-5553).

func (e *env) shared(perWorkspace int) agents.Worker {
	e.t.Helper()
	w, err := e.svc.CreateWorker(context.Background(), "go", "", "alice", perWorkspace, apigen.AgentHarness{})
	if err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	return w
}

func (e *env) sharedSlot(id string) int64 {
	e.t.Helper()
	slot := e.worker(id).WorkspaceID
	if slot == nil {
		e.t.Fatalf("the worker %s has no workspace", id)
	}
	return *slot
}

// pair are two workers at work in one workspace, idle.
func (e *env) pair() (first, second string, slot int64) {
	e.t.Helper()
	a, b := e.shared(2), e.shared(2)
	slot = e.sharedSlot(a.ID)
	if other := e.sharedSlot(b.ID); other != slot {
		e.t.Fatalf("the second is in %d, the first in %d", other, slot)
	}
	e.up(slot)
	e.connected(slot, 15)
	e.pass()
	e.turnOver(a.ID)
	e.turnOver(b.ID)
	e.pass()
	return a.ID, b.ID, slot
}

// connected is a daemon's hello, of one that can have several workers unless its capability is an older one.
func (e *env) connected(slot int64, capability int) {
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot, CapabilityVersion: capability})
	e.idle()
}

func (e *env) assign(held map[string][]agents.WorkItem) {
	e.t.Helper()
	e.projects.set(func(f *fakeProjects) { f.held = held })
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
}

// soon lets the pause between two checks pass.
func (e *env) soon() {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), "update worker set checked_at = checked_at - interval '2 minutes'"); err != nil {
		e.t.Fatal(err)
	}
	e.pass()
	e.pass()
}

func (e *env) lastTold() string {
	turns := e.daemon.turns()
	return turns[len(turns)-1]
}

func (e *env) removals(id string) (n int) {
	for _, c := range e.daemon.callsTo(http.MethodDelete, "") {
		if strings.Contains(c.path, id) {
			n++
		}
	}
	return n
}

func TestTheSecondWorkerJoinsTheFirstAndTheThirdDoesNot(t *testing.T) {
	e := newWorkers(t)
	e.life.read(func(f *fakeLife) { f.room = 1 })
	first, second, slot := e.pair() // the second needs no room, and the first was not placed when it came
	a, b := e.row(first), e.row(second)
	if *a.WorkspaceID != slot || *b.WorkspaceID != slot || a.RunState != "RUNNING" || b.RunState != "RUNNING" || deref(a.AgentName) == deref(b.AgentName) {
		t.Fatalf("%+v\n%+v", a, b)
	}
	if x, y := e.startRequest(first).Env["QITS_TOKEN"], e.startRequest(second).Env["QITS_TOKEN"]; x == "" || y == "" || x == y {
		t.Fatalf("the tokens are %q and %q", x, y)
	}
	third := e.shared(2)
	if e.sharedSlot(third.ID) == slot {
		t.Fatal("three are in a workspace for two")
	}
	// A place is free beside the third now; a lower number than before does not use it, and ends nobody.
	e.life.read(func(f *fakeLife) { f.room = 10 })
	if alone := e.shared(1); e.sharedSlot(alone.ID) == e.sharedSlot(third.ID) || e.sharedSlot(alone.ID) == slot {
		t.Fatal("with 1 it joined another")
	}
	e.pass()
	if e.row(first).State != "ACTIVE" || e.row(second).State != "ACTIVE" {
		t.Fatal("a lower number ended a worker")
	}
	if fourth := e.shared(3); e.sharedSlot(fourth.ID) != slot {
		t.Fatal("with 3 it did not join the oldest")
	}
}

// The workers of one workspace take its room once.
func TestWorkersThatShareTakeRoomOnce(t *testing.T) {
	e := newWorkers(t)
	e.life.read(func(f *fakeLife) { f.room = 2 })
	e.shared(2)
	e.shared(2)
	e.shared(2) // the second workspace, while the first is not up
	_, err := e.svc.CreateWorker(context.Background(), "go", "", "alice", 1, apigen.AgentHarness{})
	if r := refusal(t, err, 409); r.Code != "NO_SPACE_AVAILABLE" {
		t.Fatalf("%+v", r)
	}
}

func TestTheEndOfOneWorkerLeavesTheOtherAndTheWorkspace(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "IMPLEMENTING")}, second: {item("qits-2", "IMPLEMENTING")}})
	e.checkSays(`{"clean":false,"whole":true,"dirty":["/workspace/base/worktrees/qits-2/qits-qits","/workspace/base/worktrees/qits-10/qits-qits","/workspace/base"],
		"unpushed":[{"repository":"/workspace/base","branch":"ticket/qits-2","commits":1},{"repository":"/workspace/base","branch":"ticket/qits-10","commits":1}]}`)
	e.endWorker(first, false)
	e.pass()
	e.turnOver(first)
	e.pass()
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnded || e.row(first).State != "REMOVED" {
		t.Fatalf("what is the other's, or nobody's, holds it: %+v", got)
	}
	if e.discarded(slot) || e.row(second).State != "ACTIVE" || e.row(second).RunState != "RUNNING" || e.worker(second).State != apigen.WorkerStateWorking {
		t.Fatalf("the other one: %+v", e.worker(second))
	}
	if e.removals(first) != 1 || e.removals(second) != 0 {
		t.Fatalf("%d and %d harnesses were stopped", e.removals(first), e.removals(second))
	}
	if removed := e.payloads(agents.EventRemoved); len(removed) != 1 || removed[0]["agentId"] != first {
		t.Fatalf("%v", removed)
	}
	// Its place is free again.
	if next := e.shared(2); e.sharedSlot(next.ID) != slot {
		t.Fatal("nobody gets its place")
	} else {
		e.endWorker(next.ID, true)
		e.pass()
		e.pass()
	}

	// The last one answers for all of the workspace.
	e.endWorker(second, false)
	e.pass()
	e.turnOver(second)
	e.pass()
	if got := e.worker(second); got.State != apigen.WorkerStateEnding || e.discarded(slot) || !strings.Contains(e.lastTold(), "ticket/qits-10") {
		t.Fatalf("%+v", got)
	}
	e.checkSays(`{"clean":true,"whole":true}`)
	e.turnOver(second)
	e.pass()
	if !e.workerGone(second, slot) {
		t.Fatalf("%+v", e.worker(second))
	}
}

func TestAWorkerIsHeldByItsOwnWorkInASharedWorkspace(t *testing.T) {
	const branch, dir = `"unpushed":[{"repository":"/workspace/base/components/a","branch":"ticket/qits-1-more","commits":2}]`, `"dirty":["/workspace/base/worktrees/qits-1/qits-qits"]`
	for name, c := range map[string]struct {
		left, body string
		held       bool
	}{
		"a branch of its item":      {"ticket/qits-1-more", branch, true},
		"a worktree of its item":    {"/worktrees/qits-1/", dir, true},
		"an item that it gave back": {"/worktrees/qits-1/", dir, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			first, second, slot := e.pair()
			e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "IMPLEMENTING")}})
			if !c.held {
				e.assign(map[string][]agents.WorkItem{second: {item("qits-2", "IMPLEMENTING")}})
			}
			e.checkSays(`{"clean":false,"whole":true,` + c.body + `}`)
			e.endWorker(first, false)
			e.pass()
			e.turnOver(first)
			e.pass()
			if got := e.worker(first); got.State != apigen.WorkerStateEnding || !strings.Contains(e.lastTold(), c.left) {
				t.Fatalf("%s, held because %q, told %q", got.State, deref(got.HeldBecause), e.daemon.turns())
			}
			if got := e.endWorker(first, true); !strings.Contains(deref(got.LeftOver), c.left) || e.discarded(slot) {
				t.Fatalf("%+v", got)
			}
		})
	}
	t.Run("not by an item that the other one took over", func(t *testing.T) {
		e := newWorkers(t)
		first, second, _ := e.pair()
		e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "IMPLEMENTING")}})
		e.assign(map[string][]agents.WorkItem{second: {item("qits-1", "IMPLEMENTING")}})
		e.checkSays(`{"clean":false,"whole":true,` + branch + `}`)
		e.endWorker(first, false)
		e.pass()
		e.turnOver(first)
		e.pass()
		if got := e.worker(first); got.State != apigen.WorkerStateEnded {
			t.Fatalf("%+v", got)
		}
	})
}

// An older daemon says nothing of a standing agent's worktrees.
func TestAPartialAnswerHoldsAWorkerThatSharesItsWorkspace(t *testing.T) {
	e := newWorkers(t)
	first, _, _ := e.pair()
	e.checkSays(`{"clean":true}`)
	e.endWorker(first, false)
	e.pass()
	e.turnOver(first)
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "that it shares") {
		t.Fatalf("%+v", got)
	}
}

// Each is checked while the other is still there, so neither check was for the rest of the workspace.
func TestOfTwoThatEndAtOnceOneAnswersForTheWorkspace(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	for _, id := range []string{first, second} {
		e.endWorker(id, false)
	}
	e.pass()
	for _, id := range []string{first, second} {
		e.frame(slot, id, "BUSY", "UserPromptSubmit", ptr(false))
	}
	asked, release := e.slowCheck(`{"clean":false,"whole":true,"dirty":["/workspace/base"]}`)
	for _, id := range []string{first, second} {
		e.sendFrame(slot, id, "IDLE", "Stop", true)
	}
	for range 2 {
		select {
		case <-asked:
		case <-time.After(10 * time.Second):
			t.Fatal("they are not checked at once")
		}
	}
	release()
	e.pass()
	e.soon()
	gone, stays := first, second
	if e.row(first).State != "REMOVED" {
		gone, stays = second, first
	}
	if e.worker(gone).State != apigen.WorkerStateEnded || e.row(stays).State != "ACTIVE" || e.discarded(slot) ||
		!strings.Contains(e.lastTold(), "uncommitted changes in /workspace/base.") {
		t.Fatalf("one is %s, the other %s, held because %q", e.worker(gone).State, e.worker(stays).State, deref(e.worker(stays).HeldBecause))
	}
	e.checkSays(`{"clean":true,"whole":true}`)
	e.turnOver(stays)
	e.pass()
	if !e.workerGone(stays, slot) {
		t.Fatalf("%+v", e.worker(stays))
	}
}

// Its harness would go on working beside the others.
func TestAForcedWorkerKeepsItsPlaceUntilItsHarnessIsStopped(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method == http.MethodDelete {
			return answer(500, `{}`), nil
		}
		return nil, nil
	})
	e.endWorker(first, true)
	e.pass()
	e.pass()
	if got := e.worker(first); e.row(first).State != "REMOVED" || got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "may still run") ||
		e.discarded(slot) || e.removals(first) != 1 {
		t.Fatalf("%+v, asked %d times", got, e.removals(first))
	}
	if next := e.shared(2); e.sharedSlot(next.ID) == slot {
		t.Fatal("its place is taken while its harness may run")
	}
	e.daemon.on(nil)
	e.later(2 * time.Minute)
	e.pass()
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnded || e.discarded(slot) || e.row(second).State != "ACTIVE" {
		t.Fatalf("%+v", got)
	}
}

func TestBothEndedByForceOnALostNodeDiscardTheWorkspace(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	e.daemon.setLive(slot, false)
	e.endWorker(first, true)
	e.pass()
	if e.discarded(slot) || e.row(second).State != "ACTIVE" {
		t.Fatal("the other one lost its workspace")
	}
	e.endWorker(second, true)
	e.later(2 * time.Minute)
	e.pass()
	e.pass()
	if !e.workerGone(first, slot) || !e.workerGone(second, slot) {
		t.Fatalf("%+v\n%+v", e.worker(first), e.worker(second))
	}
}

func TestWorkersMoveTogetherFromAWorkspaceThatNeverCameUp(t *testing.T) {
	e := newWorkers(t)
	first, second := e.shared(2).ID, e.shared(2).ID
	slot := e.sharedSlot(first)
	e.fails(slot, "no result")
	e.pass()
	e.pass()
	e.pass()
	next := e.sharedSlot(first)
	if next == slot || e.sharedSlot(second) != next || !e.discarded(slot) || e.row(first).WorkspaceID == nil || e.row(second).WorkspaceID == nil ||
		*e.row(first).WorkspaceID != next || *e.row(second).WorkspaceID != next {
		t.Fatalf("%+v\n%+v", e.worker(first), e.worker(second))
	}
}

// The work of the first is in it, so it is started again and not discarded for the second.
func TestAFailedWorkspaceWithWorkInItStaysForItsWorker(t *testing.T) {
	e := newWorkers(t)
	first, slot := e.atWork()
	e.connected(slot, 15)
	second := e.shared(2)
	if e.sharedSlot(second.ID) != slot {
		t.Fatal("it did not join")
	}
	e.setAgent(second.ID, func(a *store.AgentWorktree) { // it never started
		a.StartedAt, a.StartedWorkspaceID, a.CommandID, a.SessionID, a.LastActivityAt = nil, nil, nil, nil, nil
	})
	e.daemon.setLive(slot, false)
	e.fails(slot, "no result")
	e.pass()
	e.pass()
	if e.discarded(slot) || e.sharedSlot(first.ID) != slot || e.sharedSlot(second.ID) != slot {
		t.Fatalf("discarded %v: %+v\n%+v", e.discarded(slot), e.worker(first.ID), e.worker(second.ID))
	}
	if why := deref(e.worker(second.ID).StartRefusal); !strings.Contains(why, "no result") || !strings.Contains(why, "another worker") {
		t.Errorf("it waits because %q", why)
	}
	if why := deref(e.worker(first.ID).StartRefusal); strings.Contains(why, "another worker") {
		t.Errorf("the one whose work it is waits because %q", why)
	}
}

func TestAWorkspaceThatNobodyMayJoin(t *testing.T) {
	for name, change := range map[string]func(e *env, id string, slot int64){
		"its only worker ends":  func(e *env, id string, _ int64) { e.endWorker(id, false) },
		"it failed":             func(e *env, _ string, slot int64) { e.daemon.setLive(slot, false); e.fails(slot, "no result") },
		"its daemon is too old": func(e *env, _ string, slot int64) { e.connected(slot, 14) },
		"its node is away":      func(e *env, _ string, slot int64) { e.daemon.setLive(slot, false) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			w, slot := e.atWork()
			e.connected(slot, 15)
			change(e, w.ID, slot)
			if next := e.shared(2); e.sharedSlot(next.ID) == slot {
				t.Fatal("it was joined")
			}
		})
	}
}

// otherInstance is a second one of this service on the same database, as during a start-first deploy. It runs no passes.
func (e *env) otherInstance() *agents.Service {
	was := e.svc
	return agents.New(&agents.Service{Settings: was.Settings, Domain: was.Domain, DB: was.DB, Lifecycle: was.Lifecycle,
		Repositories: was.Repositories, Projects: was.Projects, Daemon: was.Daemon, Tokens: was.Tokens, Bus: was.Bus, Log: was.Log})
}

func TestTwoInstancesNeverPutMoreWorkersInAWorkspaceThanAllowed(t *testing.T) {
	e := newWorkers(t)
	e.life.read(func(f *fakeLife) { f.room = 100 })
	first := e.shared(3) // two places are left, for twelve
	services := []*agents.Service{e.svc, e.otherInstance()}
	var all sync.WaitGroup
	for i := range 12 {
		all.Go(func() {
			// Each request is sent to both instances, as when its first answer was lost.
			key := "queue-" + itoa(int64(i/2))
			if _, err := services[i%2].CreateWorker(context.Background(), "go", key, "alice", 3, apigen.AgentHarness{}); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	e.idle()
	e.pass()
	workers, err := e.svc.Workers(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	in := map[int64]int{}
	for _, w := range workers.Workers {
		in[*w.WorkspaceID]++
	}
	if len(workers.Workers) != 7 || in[e.sharedSlot(first.ID)] != 3 {
		t.Fatalf("%d workers, by workspace %v", len(workers.Workers), in)
	}
	for slot, n := range in {
		if n > 3 {
			t.Errorf("%d workers in the workspace %d", n, slot)
		}
	}
}

// The other instance has taken the last place, and has not committed it yet.
func TestAPlaceThatAnotherInstanceIsTakingIsNotTakenToo(t *testing.T) {
	e := newWorkers(t)
	first, second := e.shared(2), e.shared(1)
	slot := e.sharedSlot(first.ID)
	ctx := context.Background()
	tx, err := e.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = store.New(tx).LockWorkspace(ctx, slot); err == nil {
		_, err = tx.Exec(ctx, "update worker set workspace_id = $1 where agent_id = $2", slot, second.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		w   agents.Worker
		err error
	}
	got := make(chan answer, 1)
	go func() {
		w, err := e.svc.CreateWorker(ctx, "go", "", "alice", 2, apigen.AgentHarness{})
		got <- answer{w, err}
	}()
	for waits, until := 0, time.Now().Add(10*time.Second); waits == 0; time.Sleep(10 * time.Millisecond) {
		if err := e.db.QueryRow(ctx, "select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'").Scan(&waits); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(until) {
			t.Fatal("it does not wait for the other one")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	third := <-got
	if third.err != nil {
		t.Fatal(third.err)
	}
	e.idle()
	if e.sharedSlot(third.w.ID) == slot {
		t.Fatal("three are in a workspace for two")
	}
}

func TestARequestSentAgainTakesNoSecondPlace(t *testing.T) {
	e := newWorkers(t)
	create := func(key string) agents.Worker {
		t.Helper()
		w, err := e.svc.CreateWorker(context.Background(), "go", key, "alice", 2, apigen.AgentHarness{})
		if err != nil {
			t.Fatal(err)
		}
		e.idle()
		return w
	}
	first, second := create("one"), create("two")
	if again := create("two"); again.ID != second.ID || *again.WorkspaceID != e.sharedSlot(first.ID) {
		t.Fatalf("%+v", again)
	}
	all, err := e.svc.Workers(context.Background(), true)
	if err != nil || len(all.Workers) != 2 {
		t.Fatalf("%+v %v", all, err)
	}
}

// Each has a goal of its own, and hears nothing of the other's items.
func TestWorkersThatShareHaveTheirOwnGoalsAndRefs(t *testing.T) {
	e := newWorkers(t)
	first, second, _ := e.pair()
	e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "READY_FOR_DEV")}, second: {item("ci-2", "READY_FOR_DEV")}})
	if _, err := e.db.Exec(context.Background(), "update agent_goal set due_at = now() where due_at is not null"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.pass()
	for id, items := range map[string][2]string{first: {"qits-1", "ci-2"}, second: {"ci-2", "qits-1"}} {
		var told []string
		for _, c := range e.daemon.callsTo(http.MethodPost, "") {
			if text, _ := c.body["text"].(string); strings.Contains(c.path, id) {
				told = append(told, text)
			}
		}
		if len(told) != 1 || !strings.Contains(told[0], items[0]) || strings.Contains(told[0], items[1]) {
			t.Errorf("%s was told %q", id, told)
		}
		if refs := deref(e.row(id).GitRefs); !strings.Contains(refs, items[0]) || strings.Contains(refs, items[1]) {
			t.Errorf("%s may push %s", id, refs)
		}
	}
}

// neighbour is a worker at work, and one beside it that does not come to its start. A check of the workspace finds inTheBase.
func (e *env) neighbour() (first, second string, slot int64) {
	e.t.Helper()
	w, slot := e.atWork()
	e.connected(slot, 15)
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		switch {
		case strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck):
			return answer(200, inTheBase), nil
		case c.method == http.MethodPost && c.body["agentId"] != nil && c.body["agentId"] != w.ID:
			return nil, daemonhost.ErrNoTunnel
		}
		return nil, nil
	})
	second = e.shared(2).ID
	e.pass()
	if e.sharedSlot(second) != slot || e.row(second).StartedWorkspaceID != nil {
		e.t.Fatalf("it was started: %v", e.row(second).StartedWorkspaceID)
	}
	return w.ID, second, slot
}

const inTheBase = `{"clean":false,"whole":true,"dirty":["/workspace/base"],"unpushed":[{"repository":"/workspace/base","branch":"fix-foo","commits":1}]}`

// The one that never ran goes unchecked, and the workspace with it, so the other one answers for all of it.
func TestAWorkerBesideOneThatNeverRanAnswersForTheWorkspace(t *testing.T) {
	t.Run("ended", func(t *testing.T) {
		e := newWorkers(t)
		first, second, slot := e.neighbour()
		e.endWorker(first, false)
		e.pass()
		e.turnOver(first)
		e.pass()
		if e.row(second).StartedWorkspaceID != nil {
			t.Fatal("the second was started")
		}
		if got := e.worker(first); got.State != apigen.WorkerStateEnding || e.discarded(slot) || !strings.Contains(e.lastTold(), "fix-foo") {
			t.Fatalf("%+v, told %q", got, e.lastTold())
		}
	})
	t.Run("forced", func(t *testing.T) {
		e := newWorkers(t)
		first, second, slot := e.neighbour()
		if got := e.endWorker(first, true); !strings.Contains(deref(got.LeftOver), "/workspace/base") || !strings.Contains(deref(got.LeftOver), "fix-foo") {
			t.Fatalf("%q", deref(got.LeftOver))
		}
		e.endWorker(second, false)
		e.pass()
		e.pass()
		if !e.workerGone(second, slot) {
			t.Fatalf("%+v", e.worker(second))
		}
	})
}

// Each is looked at while the other is still there. One of them has to say what is nobody's.
func TestOfTwoForcedAtOnceOneNamesWhatIsLeft(t *testing.T) {
	for name, force := range map[string]bool{"both by force": true, "one of them not": false} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			first, second, slot := e.pair()
			if !force { // it has handed over, and is checked when its turn ends
				e.endWorker(second, false)
				e.pass()
				e.frame(slot, second, "BUSY", "UserPromptSubmit", ptr(false))
			}
			asked, release := e.slowCheck(`{"clean":false,"whole":true,"dirty":["/workspace/base"]}`)
			var both sync.WaitGroup
			both.Go(func() { e.endWorker(first, true) })
			if force {
				both.Go(func() { e.endWorker(second, true) })
			} else {
				e.sendFrame(slot, second, "IDLE", "Stop", true)
			}
			for range 2 {
				select {
				case <-asked:
				case <-time.After(10 * time.Second):
					t.Fatal("they are not looked at at once")
				}
			}
			release()
			both.Wait()
			e.pass()
			e.soon()
			said := deref(e.worker(first).LeftOver) + deref(e.worker(second).LeftOver)
			if !force && e.worker(second).State != apigen.WorkerStateEnded {
				said += e.lastTold()
			}
			if strings.Count(said, "/workspace/base") != 1 {
				t.Fatalf("it was said %q, the workspace is discarded: %v", said, e.discarded(slot))
			}
		})
	}
}

// The daemon names the commits by the base clone and the branch, and by the worktree.
func TestAWorkerIsHeldByAnyBranchInTheWorktreeOfItsItem(t *testing.T) {
	e := newWorkers(t)
	first, second, _ := e.pair()
	e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "IMPLEMENTING")}, second: {item("qits-2", "IMPLEMENTING")}})
	e.checkSays(`{"clean":false,"whole":true,"unpushed":[
		{"repository":"/workspace/base","branch":"fix-foo","commits":1,"worktree":"/workspace/base/worktrees/qits-1/qits-qits"},
		{"repository":"/workspace/base","branch":"fix-bar","commits":1,"worktree":"/workspace/base/worktrees/qits-2/qits-qits"}]}`)
	e.endWorker(first, false)
	e.pass()
	e.turnOver(first)
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnding || !strings.Contains(e.lastTold(), "/worktrees/qits-1/qits-qits on fix-foo") || strings.Contains(e.lastTold(), "fix-bar") {
		t.Fatalf("%+v, told %q", got, e.lastTold())
	}
}

// Outside of the pass nothing else recovers.
func TestAPanicWhileAHarnessIsStoppedIsCaught(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method == http.MethodDelete {
			panic("no answer like that")
		}
		return nil, nil
	})
	e.endWorker(first, true)
	e.pass()
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnding || e.removals(first) != 1 {
		t.Fatalf("%+v, asked %d times", got, e.removals(first))
	}
	e.daemon.on(nil)
	e.later(2 * time.Minute)
	e.pass()
	e.pass()
	if got := e.worker(first); got.State != apigen.WorkerStateEnded || e.discarded(slot) || e.row(second).State != "ACTIVE" {
		t.Fatalf("%+v", got)
	}
}
