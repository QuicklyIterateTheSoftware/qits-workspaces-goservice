package agents_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func newWorkers(t *testing.T, change ...func(*config.Agents)) *env {
	t.Helper()
	e := newEnv(t, append([]func(*config.Agents){func(a *config.Agents) { a.Workers, a.GoalSettle, a.GoalQuiet = true, 0, 0 }}, change...)...)
	e.projects.set(func(f *fakeProjects) {
		f.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}
	})
	return e
}

func (e *env) newWorker(prompt string) agents.Worker {
	e.t.Helper()
	w, err := e.svc.CreateWorker(context.Background(), prompt, "", "alice", 1, apigen.AgentHarness{})
	if err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	return w
}

// worker is the worker as the list has it now.
func (e *env) worker(id string) agents.Worker {
	e.t.Helper()
	all, err := e.svc.Workers(context.Background(), true)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, w := range all.Workers {
		if w.ID == id {
			return w
		}
	}
	e.t.Fatalf("no worker %s in %+v", id, all.Workers)
	return agents.Worker{}
}

// atWork is a worker whose harness ran its first turn, and is idle.
func (e *env) atWork() (agents.Worker, int64) {
	e.t.Helper()
	w := e.newWorker("go")
	slot := *e.row(w.ID).WorkspaceID
	e.up(slot)
	e.pass()
	e.turnOver(w.ID)
	e.pass()
	return e.worker(w.ID), slot
}

// turnOver: the agent begins a turn and ends it.
func (e *env) turnOver(id string) {
	e.t.Helper()
	slot := *e.row(id).WorkspaceID
	e.frame(slot, id, "BUSY", "UserPromptSubmit", ptr(false))
	e.frame(slot, id, "IDLE", "Stop", ptr(true))
}

func (e *env) endWorker(id string, force bool) agents.Worker {
	e.t.Helper()
	w, err := e.svc.EndWorker(context.Background(), uuid.MustParse(id), "enough", force, "bob")
	if err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	return w
}

func (e *env) checkSays(body string) {
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			return answer(200, body), nil
		}
		return nil, nil
	})
}

const dirtyCheck = `{"clean":false,"dirty":[],"unpushed":[{"repository":"qits-ci-service","branch":"ticket/ci-1","commits":2}],"inRelease":[]}`

func (e *env) workerGone(id string, slot int64) bool {
	return e.row(id).State == "REMOVED" && e.discarded(slot) && e.worker(id).State == apigen.WorkerStateEnded
}

func TestNoWorkerIsMadeWhileTheSwitchIsOff(t *testing.T) {
	e := newWorkers(t, func(a *config.Agents) { a.Workers = false })
	_, err := e.svc.CreateWorker(context.Background(), "go", "", "alice", 1, apigen.AgentHarness{})
	if r := refusal(t, err, 409); r.Code != agents.CodeWorkersOff {
		t.Fatalf("%+v", r)
	}
	if all, err := e.svc.Workers(context.Background(), true); err != nil || all.Enabled || len(all.Workers) != 0 {
		t.Fatalf("%+v %v", all, err)
	}
}

func TestAWorkerIsBoundToNoProjectAndNoItem(t *testing.T) {
	e := newWorkers(t)
	w := e.newWorker("Read the guide.")
	a := e.row(w.ID)
	if a.Kind != "WORKER" || a.ProjectSlug != nil || a.Item() != "" || a.WrapperBranch != nil || !strings.HasPrefix(w.Name, "worker-") {
		t.Fatalf("%+v", a)
	}
	slot := *a.WorkspaceID
	if got := e.worker(w.ID); got.State != apigen.WorkerStateStarted || got.WorkspaceID == nil || *got.WorkspaceID != slot || got.CreatedBy != "alice" {
		t.Fatalf("%+v", got)
	}
	e.up(slot)
	e.pass()
	e.pass()
	req := e.startRequest(w.ID)
	if !req.Standing || req.WrapperBranch != "" || req.WorkID != "" || req.Surface != agents.DefaultStandingSurface || deref(req.Instruction) != "Read the guide." {
		t.Fatalf("%+v", req)
	}
	// Its token is a dispatched agent's, of no project.
	if !slices.Equal(e.tokens.projects, []string{""}) || len(e.tokens.named) != 0 || e.tokens.minted[w.ID] == nil {
		t.Fatalf("projects %q, named %q, minted %q", e.tokens.projects, e.tokens.named, e.tokens.minted)
	}
	if got := e.worker(w.ID); got.State != apigen.WorkerStateWorking || !got.Connected {
		t.Fatalf("%+v", got)
	}
	if _, err := e.svc.RenewToken(context.Background(), uuid.MustParse(w.ID), true, "alice"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.tokens.projects, []string{"", ""}) || len(e.tokens.named) != 0 {
		t.Fatalf("renewed for %q, named %q", e.tokens.projects, e.tokens.named)
	}
}

func TestAWorkerDoesNotStartWithoutItsToken(t *testing.T) {
	e := newWorkers(t)
	e.tokens.fail = true
	w := e.newWorker("go")
	e.up(*e.row(w.ID).WorkspaceID)
	e.pass()
	if n := len(e.daemon.starts()); n != 0 {
		t.Fatalf("%d starts", n)
	}
	e.tokens.mu.Lock()
	e.tokens.fail = false
	e.tokens.mu.Unlock()
	e.pass()
	if e.startRequest(w.ID).Env["QITS_TOKEN"] == "" {
		t.Fatal("no token")
	}
}

func TestEachWorkerHasItsOwnWorkspace(t *testing.T) {
	e := newWorkers(t)
	first, second := e.newWorker("go"), e.newWorker("go")
	a, b := e.row(first.ID), e.row(second.ID)
	if a.WorkspaceID == nil || b.WorkspaceID == nil || *a.WorkspaceID == *b.WorkspaceID || first.Name == second.Name {
		t.Fatalf("%+v %+v", a, b)
	}
	// A project's agent takes none of them, also when its worker is not placed there.
	e.setAgent(first.ID, func(a *store.AgentWorktree) { a.WorkspaceID, a.RunState, a.StartRefusal = nil, "STOPPED", nil })
	dev := e.insertStanding()
	e.pass()
	if got := e.row(dev.ID.String()); got.WorkspaceID == nil || *got.WorkspaceID == *a.WorkspaceID || *got.WorkspaceID == *b.WorkspaceID {
		t.Fatalf("the project's agent is in %v", got.WorkspaceID)
	}
	// project.yml declares no worker, and ends none.
	e.svc.ReconcileStandingAgents(context.Background())
	if e.row(first.ID).State != "ACTIVE" || e.row(second.ID).State != "ACTIVE" || e.row(dev.ID.String()).State != "REMOVED" {
		t.Fatal("the reconcile of project.yml retired a worker, or kept what it does not declare")
	}
}

func TestAWorkerNeedsRoom(t *testing.T) {
	e := newWorkers(t)
	e.life.read(func(f *fakeLife) { f.room = 1 })
	first := e.newWorker("go")
	_, err := e.svc.CreateWorker(context.Background(), "go", "", "alice", 1, apigen.AgentHarness{})
	if r := refusal(t, err, 409); r.Code != "NO_SPACE_AVAILABLE" {
		t.Fatalf("%+v", r)
	}
	e.up(*e.row(first.ID).WorkspaceID) // now the capacity counts it itself
	e.newWorker("go")
	e.life.read(func(f *fakeLife) { f.roomErr = errors.New("away") })
	_, err = e.svc.CreateWorker(context.Background(), "go", "", "alice", 1, apigen.AgentHarness{})
	refusal(t, err, 503)
}

func TestAWorkspaceThatNeverCameUpIsReplaced(t *testing.T) {
	e := newWorkers(t)
	w := e.newWorker("go")
	slot := *e.row(w.ID).WorkspaceID
	e.fails(slot, "no result")
	e.pass()
	e.pass()
	r := e.row(w.ID)
	if r.WorkspaceID == nil || *r.WorkspaceID == slot || !e.discarded(slot) || *e.worker(w.ID).WorkspaceID != *r.WorkspaceID {
		t.Fatalf("%+v, discarded %v", r, e.discarded(slot))
	}
}

func TestAWorkerHandsOverBeforeItEnds(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	if got := e.endWorker(w.ID, false); got.State != apigen.WorkerStateEnding || deref(got.EndingBy) != "bob" || deref(got.EndingReason) != "enough" {
		t.Fatalf("%+v", got)
	}
	e.pass()
	if turns := e.daemon.turns(); len(turns) != 1 || turns[0] != agents.WorkerHandoverText {
		t.Fatalf("%q", turns)
	}
	e.frame(slot, w.ID, "BUSY", "UserPromptSubmit", ptr(false))
	e.pass()
	if e.row(w.ID).State != "ACTIVE" || e.discarded(slot) || deref(e.worker(w.ID).HeldBecause) == "" {
		t.Fatalf("it was ended while it hands over: %+v", e.worker(w.ID))
	}
	e.frame(slot, w.ID, "IDLE", "Stop", ptr(true))
	e.pass()
	if !e.workerGone(w.ID, slot) || len(e.daemon.turns()) != 1 {
		t.Fatalf("%+v", e.worker(w.ID))
	}
	// qits-projects unassigns the open items of an agent that was discarded.
	removed := e.payloads(agents.EventRemoved)
	if len(removed) != 1 || removed[0]["reason"] != agents.RemovedDiscarded || removed[0]["agentId"] != w.ID {
		t.Fatalf("%v", removed)
	}
	if again := e.endWorker(w.ID, true); again.State != apigen.WorkerStateEnded {
		t.Fatalf("%+v", again)
	}
	live, err := e.svc.Workers(context.Background(), false)
	if err != nil || len(live.Workers) != 0 {
		t.Fatalf("%+v %v", live, err)
	}
}

func TestAWorkerWithLeftoverWorkStays(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.checkSays(dirtyCheck)
	e.endWorker(w.ID, false)
	e.pass()
	e.turnOver(w.ID) // the handover
	e.pass()
	turns := e.daemon.turns()
	if len(turns) != 2 || !strings.Contains(turns[1], "2 unpushed commit(s) in qits-ci-service on ticket/ci-1") {
		t.Fatalf("%q", turns)
	}
	e.turnOver(w.ID)
	e.pass()
	e.pass()
	if got := e.worker(w.ID); got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "qits-ci-service") ||
		e.discarded(slot) || len(e.daemon.turns()) != 2 {
		t.Fatalf("it is told once, and stays: %+v, %q", got, e.daemon.turns())
	}
	// Once it is pushed, the next turn's end is enough.
	e.daemon.on(nil)
	e.turnOver(w.ID)
	e.pass()
	if !e.workerGone(w.ID, slot) {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestTheEndGoesOnAfterARestartOfTheService(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.endWorker(w.ID, false)
	e.pass()
	e.turnOver(w.ID)
	e.restarted()
	e.pass()
	if !e.workerGone(w.ID, slot) {
		t.Fatalf("%+v", e.worker(w.ID))
	}
	if n := len(e.daemon.turns()); n != 1 {
		t.Fatalf("told %d times", n)
	}
}

func TestAWorkerThatNeverRanEndsAtOnce(t *testing.T) {
	e := newWorkers(t)
	w := e.newWorker("go")
	slot := *e.row(w.ID).WorkspaceID
	e.endWorker(w.ID, false)
	e.pass()
	if !e.workerGone(w.ID, slot) || len(e.daemon.starts()) != 0 {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestAnUnansweringWorkerIsEndedByForce(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.daemon.setLive(slot, false)
	e.endWorker(w.ID, false)
	e.pass()
	if got := e.worker(w.ID); got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "not connected") {
		t.Fatalf("%+v", got)
	}
	got := e.endWorker(w.ID, true)
	if e.row(w.ID).State != "REMOVED" || !strings.Contains(deref(got.LeftOver), "not known") {
		t.Fatalf("%+v", got)
	}
	e.pass()
	if !e.workerGone(w.ID, slot) {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestAnEndByForceSaysWhatIsLeftAndTouchesNothing(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.checkSays(dirtyCheck)
	// The desk's discard is the same end.
	if _, err := e.svc.Discard(context.Background(), uuid.MustParse(w.ID), true, "bob"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if got := e.worker(w.ID); !e.workerGone(w.ID, slot) || !strings.Contains(deref(got.LeftOver), "2 unpushed commit(s) in qits-ci-service") {
		t.Fatalf("%+v", got)
	}
	for _, c := range e.daemon.callsTo(http.MethodDelete, "") {
		t.Errorf("the daemon was asked to remove something: %+v", c)
	}
}

// Its workspace ends with it, so what is left outside its worktrees counts too (qits-5499).
func TestAWorkersEndChecksItsWholeWorkspace(t *testing.T) {
	for name, force := range map[string]bool{"in order": false, "by force": true} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			w, slot := e.atWork()
			// A daemon says what the base clones hold only when it is asked for the whole workspace.
			e.daemon.on(func(c call) (*daemonhost.Answer, error) {
				switch {
				case !strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck):
					return nil, nil
				case c.query == "whole=true":
					return answer(200, `{"clean":false,"dirty":["/workspace/base/nodes"],"unpushed":[],"whole":true}`), nil
				}
				return answer(200, `{"clean":true,"delivered":true}`), nil
			})
			e.endWorker(w.ID, force)
			e.pass()
			if force {
				if got := e.worker(w.ID); !e.workerGone(w.ID, slot) || !strings.Contains(deref(got.LeftOver), "/workspace/base/nodes") {
					t.Fatalf("%+v", got)
				}
				return
			}
			e.turnOver(w.ID)
			e.pass()
			turns := e.daemon.turns()
			if got := e.worker(w.ID); got.State != apigen.WorkerStateEnding || e.discarded(slot) || len(turns) != 2 || !strings.Contains(turns[1], "/workspace/base/nodes") {
				t.Fatalf("%+v, told %q", got, turns)
			}
		})
	}
}

func TestDiscardWithoutForceIsTheOrderlyEnd(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	if a, err := e.svc.Discard(context.Background(), uuid.MustParse(w.ID), false, "bob"); err != nil || a.State != apigen.AgentStateActive {
		t.Fatalf("%+v %v", a, err)
	}
	e.pass()
	if e.worker(w.ID).State != apigen.WorkerStateEnding || !slices.Contains(e.daemon.turns(), agents.WorkerHandoverText) {
		t.Fatalf("%+v %q", e.worker(w.ID), e.daemon.turns())
	}
}

func TestTheWorkspaceOfAnEndedWorkerIsDiscardedLater(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.life.read(func(f *fakeLife) { f.discardErr = errors.New("the githost is away") })
	e.endWorker(w.ID, true)
	e.pass()
	if got := e.worker(w.ID); got.State != apigen.WorkerStateEnding || !strings.Contains(deref(got.HeldBecause), "githost is away") {
		t.Fatalf("%+v", got)
	}
	e.life.read(func(f *fakeLife) { f.discardErr = nil })
	e.pass()
	if !e.workerGone(w.ID, slot) {
		t.Fatalf("%+v", e.worker(w.ID))
	}
}

func TestOneGoalNamesAWorkersItemsOfEveryProject(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	assign := func(items ...agents.WorkItem) {
		e.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{w.ID: items} })
		e.svc.ReconcileStandingAgents(context.Background())
		e.idle()
		if _, err := e.db.Exec(context.Background(), "update agent_goal set due_at = now() where due_at is not null"); err != nil {
			t.Fatal(err)
		}
		e.pass()
		e.pass()
	}
	epic := item("ledger-4", "IMPLEMENTED")
	epic.Archetype = "EPIC"
	assign(item("qits-1", "READY_FOR_DEV"), epic, item("ci-2", "REPORTED"))
	turns := e.daemon.turns()
	if len(turns) != 1 {
		t.Fatalf("%q", turns)
	}
	for _, id := range []string{"IMPLEMENTED or later: qits-1.", "VERIFIED or later: ledger-4.", "REFINED or later: ci-2."} {
		if !strings.Contains(turns[0], id) {
			t.Errorf("%s is not in %q", id, turns[0])
		}
	}
	if got := e.worker(w.ID).OpenItems; len(got) != 3 {
		t.Fatalf("it holds %q", got)
	}
	refs := e.tokens.minted[*e.row(w.ID).CommissionedTokenID]
	if !slices.Contains(refs, "refs/heads/epic/ledger-4") || !slices.Contains(refs, "refs/heads/ticket/qits-1") {
		t.Fatalf("its token may push %q", refs)
	}
	// An ending worker starts nothing new.
	e.turnOver(w.ID)
	e.endWorker(w.ID, false)
	e.pass()
	e.frame(slot, w.ID, "BUSY", "UserPromptSubmit", ptr(false))
	assign(item("qits-1", "READY_FOR_DEV"), epic, item("ci-2", "REPORTED"), item("qits-7", "READY_FOR_DEV"))
	e.checkSays(dirtyCheck)
	e.frame(slot, w.ID, "IDLE", "Stop", ptr(true))
	e.pass()
	e.turnOver(w.ID)
	e.pass()
	for _, turn := range e.daemon.turns() {
		if strings.Contains(turn, "qits-7") {
			t.Fatalf("an ending worker got a goal: %q", turn)
		}
	}
}

func TestAWorkersItemsAreReadByItsIDAlone(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	e.projects.set(func(f *fakeProjects) {
		f.assigned = map[string][]agents.WorkItem{w.Name: {item("qits-8", "READY_FOR_DEV")}} // of its name, in some project
		f.held = map[string][]agents.WorkItem{w.ID: {item("ledger-4", "READY_FOR_DEV")}}
	})
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
	if got := e.worker(w.ID).OpenItems; !slices.Equal(got, []string{"ledger-4"}) {
		t.Fatalf("it holds %q", got)
	}
}

func TestAnEndedByForceWorkerDoesNotWaitForItsDaemon(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			return nil, context.DeadlineExceeded
		}
		return nil, nil
	})
	begun := time.Now()
	e.endWorker(w.ID, true)
	if e.row(w.ID).State != "REMOVED" || time.Since(begun) > 10*time.Second {
		t.Fatalf("after %s: %+v", time.Since(begun), e.row(w.ID))
	}
}

// A worker runs the harness it was asked for, Claude Code without one, and a
// request that is sent again keeps the first one's (qits-5618).
func TestAWorkerRunsTheHarnessItWasAskedFor(t *testing.T) {
	e := newWorkers(t)
	create := func(key string, h apigen.AgentHarness) agents.Worker {
		t.Helper()
		w, err := e.svc.CreateWorker(context.Background(), "go", key, "alice", 1, h)
		if err != nil {
			t.Fatal(err)
		}
		e.idle()
		return w
	}
	w := create("one", apigen.AgentHarnessAgy)
	if again := create("one", apigen.AgentHarnessClaude); again.ID != w.ID || again.Harness != apigen.AgentHarnessAgy {
		t.Errorf("sent again: %+v", again)
	}
	e.up(*e.row(w.ID).WorkspaceID)
	e.pass()
	starts := e.daemon.starts()
	if len(starts) != 1 || starts[0].body["harness"] != "AGY" {
		t.Errorf("started with %+v", starts)
	}
	if got := e.worker(w.ID).Harness; got != apigen.AgentHarnessAgy {
		t.Error("listed with", got)
	}
	if got := create("two", apigen.AgentHarness{}).Harness; got != apigen.AgentHarnessClaude {
		t.Error("without a harness:", got)
	}
}
