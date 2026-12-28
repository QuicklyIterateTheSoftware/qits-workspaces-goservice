package agents_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// saidGone is how often WorkspaceRemoved was announced for the workspace.
func (e *env) saidGone(slot int64) (n int) {
	want := fmt.Sprintf("%d:%s", slot, lifecycle.RemovedNoAgentLeft)
	e.life.read(func(f *fakeLife) {
		for _, r := range f.removed {
			if r == want {
				n++
			}
		}
	})
	return n
}

func TestTheWorkspaceOfAWorkerSaysOnceThatItGoes(t *testing.T) {
	for name, force := range map[string]bool{"in order": false, "by force": true} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			first, second, slot := e.pair()
			for i, id := range []string{first, second} {
				e.endWorker(id, force)
				e.pass()
				if !force {
					e.turnOver(id)
				}
				e.soon()
				if n := e.saidGone(slot); n != i || e.discarded(slot) != (i == 1) {
					t.Fatalf("after the end of %d: announced %d times, discarded: %v", i+1, n, e.discarded(slot))
				}
			}
			e.soon()
			if n := e.saidGone(slot); n != 1 {
				t.Fatalf("announced %d times", n)
			}
		})
	}
}

func TestAWorkspaceThatCouldNotBeDiscardedDoesNotSayThatItGoes(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	e.life.read(func(f *fakeLife) { f.discardErr = fmt.Errorf("the githost is away") })
	e.endWorker(w.ID, true)
	e.pass()
	if n := e.saidGone(slot); n != 0 {
		t.Fatalf("announced %d times while it is there", n)
	}
	e.life.read(func(f *fakeLife) { f.discardErr = nil })
	e.pass()
	e.pass()
	if n := e.saidGone(slot); n != 1 {
		t.Fatalf("announced %d times", n)
	}
}

func TestAFailedWorkspaceThatAWorkerLeavesSaysThatItGoes(t *testing.T) {
	e := newWorkers(t)
	w := e.newWorker("go")
	slot := *e.row(w.ID).WorkspaceID
	e.fails(slot, "no result")
	e.pass()
	e.pass()
	e.pass()
	if next := e.row(w.ID).WorkspaceID; !e.discarded(slot) || e.saidGone(slot) != 1 || next == nil || e.saidGone(*next) != 0 {
		t.Fatalf("announced %d times, discarded: %v, now in %v", e.saidGone(slot), e.discarded(slot), next)
	}
}

func TestTheRemovalOfAWorkerSaysHowAndWhyItEndedAndWhoAsked(t *testing.T) {
	const queue = "qits-projects"
	for name, c := range map[string]struct {
		pair, force bool
		reason      string
		want        string
	}{
		"in order":                   {false, false, "Nothing is queued.", "a worker was ended in order: Nothing is queued."},
		"in order, without a reason": {false, false, "", "a worker was ended in order"},
		"in order, beside another":   {true, false, "Nothing is queued.", "a worker was ended in order: Nothing is queued."},
		"by force":                   {false, true, "It hangs.", "a worker was ended by force: It hangs."},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			var id string
			if c.pair {
				id, _, _ = e.pair()
			} else {
				w, _ := e.atWork()
				id = w.ID
			}
			if _, err := e.svc.EndWorker(context.Background(), uuid.MustParse(id), c.reason, c.force, queue); err != nil {
				t.Fatal(err)
			}
			e.pass()
			if !c.force {
				e.turnOver(id)
				e.pass()
			}
			removed := e.payloads(agents.EventRemoved)
			if len(removed) != 1 || removed[0]["detail"] != c.want || removed[0]["discardedBy"] != queue || removed[0]["reason"] != agents.RemovedDiscarded {
				t.Fatalf("%v", removed)
			}
		})
	}
}

// A daemon makes no worktrees for a standing agent, and so answers none: that says nothing about the worker.
func TestNobodyAsksForTheWorktreesOfAWorker(t *testing.T) {
	e := newWorkers(t)
	var log bytes.Buffer
	e.svc.Log = slog.New(slog.NewTextHandler(&log, nil))
	w, _ := e.atWork()
	e.daemon.forget()
	e.onPut(func(call) (*daemonhost.Answer, error) { return answer(200, `{"worktrees":[]}`), nil })
	e.ofLedger(agents.NameEntityAssigned, who{w.Name, "AGENT", w.ID}.fields("assignee", "assigneeType", "assigneeId"))
	e.idle()
	if got := e.worker(w.ID).OpenItems; !slices.Equal(got, []string{"ledger-7"}) {
		t.Fatalf("it holds %q", got)
	}
	if n := len(e.daemon.callsTo(http.MethodPut, "")); n != 0 || strings.Contains(log.String(), "no worktree yet") {
		t.Fatalf("asked %d times, logged %s", n, log.String())
	}
}
