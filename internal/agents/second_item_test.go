package agents_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// qits-5577: an agent whose own item is at an end is not ended while it holds another open one.

// askedWork counts the questions what an agent holds; during runs while one is answered.
type askedWork struct {
	agents.Projects
	mu     sync.Mutex
	times  int
	during func()
}

func (p *askedWork) ListHeldWork(ctx context.Context, agent uuid.UUID) ([]agents.WorkItem, error) {
	items, err := p.Projects.ListHeldWork(ctx, agent)
	p.mu.Lock()
	p.times++
	during := p.during
	p.during = nil
	p.mu.Unlock()
	if during != nil {
		during()
	}
	return items, err
}

func (p *askedWork) reset(during func()) (times int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	times, p.times, p.during = p.times, 0, during
	return times
}

type second struct {
	*env
	id     string
	asked  *askedWork
	branch *noNews
	wait   uuid.UUID
	ahead  atomic.Int64 // how far the clock is ahead
}

// withSecond is the agent of qits-5347, idle for long, with an open wait and a claim on ledger-7.
func withSecond(t *testing.T) *second {
	t.Helper()
	k := &second{branch: &noNews{}}
	k.env = newEnvWith(t, func(s *agents.Service) {
		k.asked = &askedWork{Projects: s.Projects}
		s.Projects, s.Branches = k.asked, k.branch
		s.Waits = waits.New(&waits.Service{DB: s.DB, Bus: s.Bus, Repositories: s.Repositories, Settings: waits.DefaultSettings, Log: s.Log, Now: k.now})
		s.SetClock(k.now)
	})
	k.knowsHeldItems()
	k.id, _ = k.placed("qits-5347", "go")
	a := k.row(k.id)
	k.ledgerMoves(who{}, workWho(a))
	k.pass()
	k.quiet(k.id, time.Hour)
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.PendingText, a.SaidID = nil, nil })
	k.wait = uuid.New()
	if _, err := k.q.InsertWait(t.Context(), store.InsertWaitParams{ID: k.wait, AgentID: &a.ID, Label: "the build of ledger-7",
		Selection: ptr(`{"event":"BuildFinished"}`), EventName: ptr("BuildFinished"), CreatedAt: time.Now(), ExpiresAt: ptr(time.Now().Add(20 * time.Hour))}); err != nil {
		t.Fatal(err)
	}
	return k
}

// items are the statuses at qits-projects, and of the own one in the row; "" for a second item that somebody else has.
func (k *second) items(own, other string) {
	k.t.Helper()
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.EntityStatus = &own })
	a := k.row(k.id)
	mine := heldLedger(a, own)
	mine.ID, mine.QualifiedID, mine.ProjectID, mine.ProjectSlug = ownItem, "qits-5347", projectID, "qits"
	held := []agents.WorkItem{mine}
	if other != "" {
		held = append(held, heldLedger(a, other))
	}
	k.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{k.id: held} })
}

// withoutClaim: ledger-7 goes to bob, and the agent is idle for long again.
func (k *second) withoutClaim() {
	k.t.Helper()
	k.ledgerMoves(workWho(k.row(k.id)), toBob)
	k.quiet(k.id, time.Hour)
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.PendingText, a.SaidID = nil, nil })
	if n := len(k.held(uuid.MustParse(k.id))); n != 0 {
		k.t.Fatalf("%d claims", n)
	}
}

// finished: its branch was released, or holds nothing that main lacks.
func (k *second) finished(released bool) {
	k.t.Helper()
	if !released {
		k.branch.Store(true)
		return
	}
	if r, err := k.svc.ResolveReleasedBranch(context.Background(), repoID, "ticket/qits-5347", ptr("v1"), nil); err != nil || !r.Resolved {
		k.t.Fatalf("%+v %v", r, err)
	}
	k.idle()
}

// passes are n of them, 6 minutes apart: past the minute of an answer and the 5 of a branch check.
func (k *second) passes(n int) {
	k.t.Helper()
	for range n {
		k.goOn(6 * time.Minute)
	}
}

func (k *second) now() time.Time { return time.Now().Add(time.Duration(k.ahead.Load())) }

// goOn is a pass after d.
func (k *second) goOn(d time.Duration) {
	k.t.Helper()
	k.ahead.Add(int64(d))
	k.pass()
}

func (k *second) waitState() string {
	k.t.Helper()
	w, err := k.q.GetWait(k.t.Context(), k.wait)
	if err != nil {
		k.t.Fatal(err)
	}
	return w.State
}

func (k *second) wantKept(when string) {
	k.t.Helper()
	if a := k.row(k.id); a.State != apigen.AgentStateActive.String() || a.RunState != apigen.AgentRunStateRunning.String() || a.ObsoleteAt != nil {
		k.t.Fatalf("%s: the agent is %s and %s", when, a.State, a.RunState)
	}
	for _, name := range k.events() {
		if slices.Contains([]string{agents.EventObsolete, agents.EventStopped, agents.EventRemoved}, name) {
			k.t.Fatalf("%s: %s", when, name)
		}
	}
	if got := k.waitState(); got != apigen.AgentWaitStateOpen.String() {
		k.t.Fatalf("%s: its wait is %s", when, got)
	}
}

func (k *second) wantRemoved(when string) {
	k.t.Helper()
	if a := k.row(k.id); a.State != apigen.AgentStateRemoved.String() {
		k.t.Fatalf("%s: the agent is %s", when, a.State)
	}
	if o, r := k.payloads(agents.EventObsolete), k.payloads(agents.EventRemoved); len(o) != 1 || len(r) != 1 {
		k.t.Fatalf("%s: AgentObsolete %v, AgentRemoved %v", when, o, r)
	}
}

// ownEnds runs test for each end of the own item, its branch released and without news.
func ownEnds(t *testing.T, test func(t *testing.T, k *second, own string, released bool)) {
	for _, own := range []string{"VERIFIED", "DONE", "DROPPED"} {
		for name, released := range map[string]bool{"released": true, "branch empty": false} {
			t.Run(own+", "+name, func(t *testing.T) { test(t, withSecond(t), own, released) })
		}
	}
}

func TestAnAgentWithASecondOpenItemIsNotEnded(t *testing.T) {
	ownEnds(t, func(t *testing.T, k *second, own string, released bool) {
		k.items(own, "IMPLEMENTING")
		k.finished(released)
		k.passes(4)
		k.wantKept("its second item is open")
		if released && k.row(k.id).BranchConsumedAt == nil {
			t.Error("the release is not recorded")
		}

		// Its wait still wakes it.
		k.goOn(21 * time.Hour)
		if got := k.waitState(); got != apigen.AgentWaitStateTimedOut.String() || !strings.Contains(strings.Join(k.daemon.turns(), "\n"), "the build of ledger-7") {
			t.Errorf("its wait is %s, it heard %q", got, k.daemon.turns())
		}
	})
}

func TestAnAgentWhoseItemsAreAllAtAnEndIsEnded(t *testing.T) {
	for _, other := range []string{"VERIFIED", "DONE", "DROPPED", ""} {
		t.Run("second "+other, func(t *testing.T) {
			ownEnds(t, func(t *testing.T, k *second, own string, released bool) {
				k.items(own, other) // its claim is open yet: VERIFIED leaves it so, and an event may be late
				k.finished(released)
				k.passes(2)
				k.wantRemoved("it holds nothing open")
				if got := k.waitState(); got == apigen.AgentWaitStateOpen.String() {
					t.Error("its wait is open")
				}
			})
		})
	}
}

func TestNoAgentIsEndedWhileQitsProjectsDoesNotAnswer(t *testing.T) {
	// An open claim keeps an agent by itself; without one only the missing answer does.
	for name, claim := range map[string]bool{"with a claim": true, "without a claim": false} {
		t.Run(name, func(t *testing.T) {
			ownEnds(t, func(t *testing.T, k *second, own string, released bool) {
				if claim {
					k.items(own, "DONE")
				} else {
					k.withoutClaim()
					k.items(own, "")
				}
				k.projects.set(func(f *fakeProjects) { f.workErr = errors.New("qits-projects did not answer") })
				k.finished(released)
				k.passes(3)
				k.wantKept("qits-projects away")
				k.projects.set(func(f *fakeProjects) { f.workErr = nil })
				k.passes(2)
				k.wantRemoved("qits-projects back")
			})
		})
	}
}

// obsolete makes the agent OBSOLETE by its row, as before qits-5577, or before its second item came.
func (k *second) obsolete(runState string) {
	k.t.Helper()
	k.setAgent(k.id, func(a *store.AgentWorktree) {
		a.State, a.RunState, a.ObsoleteAt, a.CleanupPromptedAt = apigen.AgentStateObsolete.String(), runState, ptr(time.Now()), ptr(time.Now())
	})
}

func TestAnObsoleteAgentWithAnOpenItemIsActiveAgain(t *testing.T) {
	running, stopped := apigen.AgentRunStateRunning.String(), apigen.AgentRunStateStopped.String()
	for _, own := range []string{"VERIFIED", "DONE", "DROPPED"} {
		t.Run(own, func(t *testing.T) {
			k := withSecond(t)
			k.items(own, "IMPLEMENTING")
			k.finished(true)
			k.obsolete(running)
			k.svc.Reconcile(t.Context())
			k.idle()
			if a := k.row(k.id); a.State != apigen.AgentStateActive.String() || a.RunState != running || a.ObsoleteAt != nil || a.CleanupPromptedAt != nil {
				t.Fatalf("it is %s and %s, obsolete at %v, prompted at %v", a.State, a.RunState, a.ObsoleteAt, a.CleanupPromptedAt)
			}
		})
	}
	t.Run("restarted without a message", func(t *testing.T) {
		k := withSecond(t)
		k.items("VERIFIED", "IMPLEMENTING")
		k.finished(true)
		k.obsolete(stopped)
		if _, err := k.svc.Restart(t.Context(), uuid.MustParse(k.id), "desk"); err != nil {
			t.Fatal(err)
		}
		k.idle()
		if k.row(k.id).WorkspaceID == nil {
			t.Fatalf("it is %s, without a workspace", k.row(k.id).State)
		}
		k.up(*k.row(k.id).WorkspaceID)
		k.passes(3)
		if a := k.row(k.id); a.State != apigen.AgentStateActive.String() || a.RunState != running {
			t.Fatalf("it is %s and %s", a.State, a.RunState)
		}
		if n := len(k.payloads(agents.EventStopped)); n != 0 {
			t.Fatalf("stopped %d times", n)
		}
	})
	t.Run("another agent is active on its own item", func(t *testing.T) {
		k := withSecond(t)
		k.items("VERIFIED", "IMPLEMENTING")
		k.obsolete(running)
		k.setAgent(k.id, func(a *store.AgentWorktree) { a.WrapperBranch = ptr("ticket/qits-5347-old") })
		if d := k.dispatch("qits-5347", "again"); d.Agent.AgentID == k.id {
			t.Fatal("the dispatch revived it")
		}
		k.passes(2)
		a := k.row(k.id)
		if a.State != apigen.AgentStateObsolete.String() || a.RunState != running {
			t.Fatalf("it is %s and %s", a.State, a.RunState)
		}
		if d := k.payloads(agents.EventCleanupDeferred); len(d) != 1 || d[0]["reason"] != agents.DeferredItemNotClosed {
			t.Fatalf("AgentCleanupDeferred %v", d)
		}
	})
	t.Run("not known", func(t *testing.T) {
		k := withSecond(t)
		k.items("DROPPED", "DONE")
		k.obsolete(running)
		k.projects.set(func(f *fakeProjects) { f.workErr = errors.New("qits-projects did not answer") })
		k.passes(2)
		if a := k.row(k.id); a.State != apigen.AgentStateObsolete.String() || a.RunState != running {
			t.Fatalf("it is %s and %s", a.State, a.RunState)
		}
		if d := k.payloads(agents.EventCleanupDeferred); len(d) != 1 || d[0]["reason"] != agents.DeferredCheckUnanswered {
			t.Fatalf("AgentCleanupDeferred %v", d)
		}
	})
}

// The sweep asks before it looks at the agent at all: only a clean and delivered one is asked about again.
func TestTheSweepLeavesAnObsoleteAgentWithAnOpenItemAlone(t *testing.T) {
	running, stopped := apigen.AgentRunStateRunning.String(), apigen.AgentRunStateStopped.String()
	for _, other := range []string{"IMPLEMENTING", "REFINED", "VERIFYING"} {
		// The agent of qits-5515 was stopped so.
		t.Run(other+", its work in a release", func(t *testing.T) {
			k := withSecond(t)
			k.items("VERIFIED", other)
			k.daemon.on(func(c call) (*daemonhostAnswer, error) {
				if strings.HasSuffix(c.path, "/cleanup-check") {
					return answer(200, `{"clean":true,"delivered":false,"dirty":[],"unpushed":[],"inRelease":[]}`), nil
				}
				return nil, nil
			})
			k.obsolete(running)
			k.passes(3)
			if a := k.row(k.id); a.State != apigen.AgentStateActive.String() || a.RunState != running {
				t.Fatalf("the agent is %s and %s", a.State, a.RunState)
			}
			if n := len(k.payloads(agents.EventStopped)); n != 0 {
				t.Fatalf("stopped %d times", n)
			}
		})
		t.Run(other+", without a workspace", func(t *testing.T) {
			k := withSecond(t)
			k.items("VERIFIED", other)
			k.obsolete(stopped)
			k.setAgent(k.id, func(a *store.AgentWorktree) { a.WorkspaceID = nil })
			k.passes(1)
			if a := k.row(k.id); a.State != apigen.AgentStateActive.String() {
				t.Fatalf("the agent is %s", a.State)
			}
			if n := len(k.payloads(agents.EventRemoved)); n != 0 {
				t.Fatalf("removed %d times", n)
			}
		})
	}
}

// The daemon may take long over its check, and nothing brings removed worktrees back.
func TestAnItemThatComesDuringTheCleanupCheckKeepsTheWorktrees(t *testing.T) {
	k := withSecond(t)
	k.items("DROPPED", "DONE")
	k.obsolete(apigen.AgentRunStateRunning.String())
	k.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if c.method == "GET" {
			held := []agents.WorkItem{heldLedger(store.AgentWorktree{ID: uuid.MustParse(k.id)}, "IMPLEMENTING")}
			k.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{k.id: held} })
		}
		return nil, nil
	})
	k.passes(1)
	if a := k.row(k.id); a.State != apigen.AgentStateActive.String() {
		t.Fatalf("the agent is %s", a.State)
	}
	if n := len(k.daemon.callsTo("DELETE", k.id)); n != 0 {
		t.Fatal("its worktrees are gone")
	}
}

// An item that comes between the answer and the lock keeps the agent; its event may be handled at any time.
func TestAClaimThatComesDuringTheQuestionKeepsTheAgent(t *testing.T) {
	ownEnds(t, func(t *testing.T, k *second, own string, released bool) {
		id := uuid.MustParse(k.id)
		k.withoutClaim()
		k.items(own, "")
		k.asked.reset(func() {
			_, err := k.q.InsertStandingClaim(context.Background(), store.InsertStandingClaimParams{ID: uuid.New(), AgentID: id, EntityID: ptr(ledgerItem),
				QualifiedID: "ledger-7", Archetype: "TICKET", Title: "Do", ClaimedBy: ptr("alice"), ClaimedAt: time.Now()})
			if err != nil {
				t.Error(err)
			}
			held := []agents.WorkItem{heldLedger(store.AgentWorktree{ID: id}, "IMPLEMENTING")}
			k.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{k.id: held} })
		})
		k.finished(released)
		k.passes(3)
		k.wantKept("a claim came in")
	})
}

func TestAnAnswerThatKeepsAnAgentCountsForAMinute(t *testing.T) {
	for name, away := range map[string]bool{"an open item": false, "no answer": true} {
		t.Run(name, func(t *testing.T) {
			k := withSecond(t)
			k.items("DROPPED", "IMPLEMENTING")
			if away {
				k.projects.set(func(f *fakeProjects) { f.workErr = errors.New("qits-projects did not answer") })
			}
			start := time.Now()
			at := func(d time.Duration) {
				k.svc.SetClock(func() time.Time { return start.Add(d) })
				k.pass()
			}
			k.asked.reset(nil)
			for i := range 12 {
				at(time.Duration(i) * 5 * time.Second)
			}
			if n := k.asked.reset(nil); n != 1 {
				t.Errorf("asked %d times in a minute", n)
			}
			at(time.Minute)
			if n := k.asked.reset(nil); n != 1 {
				t.Errorf("asked %d times after it", n)
			}
			k.wantKept("asked again")
		})
	}
}
