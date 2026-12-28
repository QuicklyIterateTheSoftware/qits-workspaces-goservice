package agents_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// busyAnswer is what a daemon says of a standing agent at work: it does not look at the base clones then.
const busyAnswer = `{"clean":true,"delivered":true,"dirty":[],"unpushed":[],"inRelease":[],"busy":true,"whole":false}`

// atWorkUntilStopped has the daemon answer for a busy harness, and with left once that was told to stop and
// was asked about for stops more times. Below 0 it never stops.
func (e *env) atWorkUntilStopped(id string, stops int, left string) {
	var mu sync.Mutex
	stopped, looks := false, 0
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(c.path, id+"/"+daemonhost.VerbYield):
			stopped = true
		case strings.HasSuffix(c.path, id+"/"+daemonhost.VerbCleanupCheck):
			if looks++; !stopped || stops < 0 || looks <= stops {
				return answer(200, busyAnswer), nil
			}
			return answer(200, left), nil
		}
		return nil, nil
	})
}

// inDirectory gives the workspace a directory of a node, as a worker's has.
func (e *env) inDirectory(slot int64, node string) {
	e.t.Helper()
	ctx, id := context.Background(), uuid.New()
	if err := e.q.OpenWorkspaceDirectory(ctx, store.OpenWorkspaceDirectoryParams{ID: id, WorkspaceID: slot, Node: node, Directory: "/w/" + id.String(), CreatedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.db.Exec(ctx, "update workspace_directory set used_at = now() where id = $1", id); err != nil {
		e.t.Fatal(err)
	}
}

func TestABusyWorkerEndedByForceSaysWhatItReallyLeaves(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.inDirectory(slot, "worker-node")
	e.frame(slot, w.ID, "BUSY", "UserPromptSubmit", ptr(false))
	e.atWorkUntilStopped(w.ID, 1, `{"clean":false,"whole":true,"dirty":["/workspace/base/nodes"],"unpushed":[{"repository":"/workspace/base/ci","branch":"ticket/qits-1","commits":2}]}`)
	starts := len(e.daemon.starts())
	got := deref(e.endWorker(w.ID, true).LeftOver)
	for _, want := range []string{"/workspace/base/nodes", "2 unpushed commit(s) in /workspace/base/ci on ticket/qits-1", "stays on the node worker-node for a week"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q does not say %q", got, want)
		}
	}
	e.pass()
	if !e.workerGone(w.ID, slot) || len(e.daemon.starts()) != starts {
		t.Fatalf("%+v, started %d more times", e.worker(w.ID), len(e.daemon.starts())-starts)
	}
}

func TestABusyWorkerThatLeavesNothingSaysNothing(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.inDirectory(slot, "worker-node")
	e.atWorkUntilStopped(w.ID, 0, `{"clean":true,"whole":true}`)
	if got := e.endWorker(w.ID, true); got.LeftOver != nil {
		t.Fatalf("%q", *got.LeftOver)
	}
}

// The scheduler goes on while a worker is ended by force: it must not start the stopped one to hand its items over.
func TestAPassDoesNotStartAWorkerThatIsBeingEndedByForce(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	e.assign(map[string][]agents.WorkItem{w.ID: {item("qits-1", "IMPLEMENTING")}})
	starts := len(e.daemon.starts())
	asked, release := e.slowCheck(`{"clean":true,"whole":true}`)
	var end sync.WaitGroup
	end.Go(func() { e.endWorker(w.ID, true) })
	select {
	case <-asked:
	case <-time.After(10 * time.Second):
		t.Fatal("it is not looked at")
	}
	e.inTime()
	e.inTime()
	if n := len(e.daemon.starts()); n != starts || e.row(w.ID).RunState != "STOPPED" {
		t.Errorf("started %d more times, it is %s", n-starts, e.row(w.ID).RunState)
	}
	release()
	end.Wait()
}

func TestAnEndByForceIsBoundedAndSaysWhyItKnowsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		verb, why string
	}{
		"the harness does not stop":            {"", "its harness was still at work"},
		"the daemon does not answer the stop":  {daemonhost.VerbYield, "its harness was still at work"},
		"the daemon does not answer the check": {daemonhost.VerbCleanupCheck, "the daemon did not answer"},
	} {
		t.Run(name, func(t *testing.T) {
			agents.ShortenForcedLook(t.Cleanup, 2*time.Second)
			e := newWorkers(t)
			w, slot := e.atWork()
			e.daemon.on(func(k call) (*daemonhost.Answer, error) {
				switch {
				case c.verb != "" && strings.HasSuffix(k.path, "/"+c.verb):
					if k.within <= 0 || k.within > 2*time.Second {
						t.Errorf("%s may take %s", c.verb, k.within)
					}
					time.Sleep(min(max(k.within, 0), time.Second)) // a part of what it may take
					return nil, context.DeadlineExceeded
				case strings.HasSuffix(k.path, "/"+daemonhost.VerbCleanupCheck):
					return answer(200, busyAnswer), nil
				}
				return nil, nil
			})
			begun := time.Now()
			got := deref(e.endWorker(w.ID, true).LeftOver)
			if took := time.Since(begun); took > 6*time.Second {
				t.Errorf("it took %s", took)
			}
			if !strings.Contains(got, "It is not known what it left: ") || !strings.Contains(got, c.why) || strings.Contains(got, "version") {
				t.Errorf("%q", got)
			}
			e.pass()
			if !e.workerGone(w.ID, slot) {
				t.Fatalf("%+v", e.worker(w.ID))
			}
		})
	}
}

func TestABusyWorkerEndedByForceLeavesTheOthersOfItsWorkspaceAlone(t *testing.T) {
	e := newWorkers(t)
	first, second, slot := e.pair()
	e.inDirectory(slot, "worker-node")
	e.assign(map[string][]agents.WorkItem{first: {item("qits-1", "IMPLEMENTING")}, second: {item("qits-2", "IMPLEMENTING")}})
	e.atWorkUntilStopped(first, 0, `{"clean":false,"whole":true,"dirty":["/workspace/base/worktrees/qits-1/ci","/workspace/base/worktrees/qits-2/ci"]}`)
	got := deref(e.endWorker(first, true).LeftOver)
	if !strings.Contains(got, "/worktrees/qits-1/ci") || strings.Contains(got, "qits-2") || !strings.Contains(got, "stay in the workspace") || strings.Contains(got, "week") {
		t.Errorf("%q", got)
	}
	e.pass()
	for _, c := range e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield) {
		if !strings.Contains(c.path, first) {
			t.Errorf("another harness was stopped: %s", c.path)
		}
	}
	if e.discarded(slot) || e.row(second).State != "ACTIVE" || e.row(second).RunState != "RUNNING" || !e.svc.IsStarted(uuid.MustParse(second)) {
		t.Fatalf("%+v", e.row(second))
	}
}

// The orderly end never took the answer for a busy worker as one: it waits.
func TestABusyWorkerIsNotEndedInOrder(t *testing.T) {
	e := newWorkers(t)
	e.checkSays(busyAnswer)
	id, slot := e.handedOver()
	e.soon()
	if got := e.worker(id); got.State != apigen.WorkerStateEnding || e.discarded(slot) || strings.Contains(deref(got.HeldBecause), "version") {
		t.Fatalf("%+v", got)
	}
	if n := len(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)); n != 0 {
		t.Fatalf("its harness was stopped %d times", n)
	}
}

// The other one never ran, so the first answers for all of the workspace; but that goes on.
func TestAWorkerEndedByForceBesideOneThatNeverRanSaysThatTheWorkspaceGoesOn(t *testing.T) {
	e := newWorkers(t)
	first, _, slot := e.neighbour()
	e.inDirectory(slot, "worker-node")
	got := deref(e.endWorker(first, true).LeftOver)
	if !strings.Contains(got, "fix-foo") || !strings.Contains(got, "stay in the workspace") || strings.Contains(got, "week") {
		t.Errorf("%q", got)
	}
	e.pass()
	if e.discarded(slot) {
		t.Error("the workspace went with the first")
	}
}
