package agents_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// rests moves the end of the agent's turn back by ago.
func (g *goals) rests(ago time.Duration) {
	g.t.Helper()
	g.setAgent(g.id, func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-ago).Truncate(time.Microsecond)) })
	g.svc.IdleSince(g.row(g.id), time.Now().Add(-ago))
}

// stopsBeside ends the agent's turn while something still runs in the background.
func (g *goals) stopsBeside() {
	g.t.Helper()
	g.on("UserPromptSubmit")
	r := g.row(g.id)
	g.svc.Listener().DaemonFrame(*r.WorkspaceID, daemonproto.AgentActivity{CommandID: deref2(r.CommandID), SessionID: ptr("session-1"),
		State: ptr(apigen.AgentActivityStateIdle.String()), HookEvent: ptr("Stop"), At: time.Now().UnixMilli(), AgentID: &g.id,
		AwaitingInput: ptr(false), BackgroundWork: ptr(true)})
	g.idle()
}

func (g *goals) clearedGoals() []string {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	return slices.Clone(g.h.cleared)
}

// waitEnds closes the agent's open waits for qid ("" for one that names no item), as the waits do.
func (g *goals) waitEnds(qid string) {
	g.t.Helper()
	ctx, id := context.Background(), uuid.MustParse(g.id)
	if _, err := g.db.Exec(ctx, "update agent_wait set state = 'MATCHED', closed_at = now() where state = 'OPEN' and coalesce(work_qualified_id, '') = $1", qid); err != nil {
		g.t.Fatal(err)
	}
	if err := g.q.AgentGoalAfterWait(ctx, store.AgentGoalAfterWaitParams{AgentID: &id, QualifiedID: qid, At: time.Now()}); err != nil {
		g.t.Fatal(err)
	}
	g.passes()
}

func TestAGoalComesAfterFiveIdleMinutes(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.GoalQuiet = 5 * time.Minute })
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(0)
	g.rests(4*time.Minute + 50*time.Second)
	g.passes()
	g.want(0)

	// Background work, however long it runs, is no idling.
	g.stopsBeside()
	g.rests(time.Hour)
	g.passes()
	g.want(0)

	g.turn()
	g.rests(5*time.Minute + time.Second)
	g.passes()
	g.want(1, "IMPLEMENTED or later: qits-1.")
}

// A wait of the agent ends the goal that names its item, and the other items get another one.
func TestAWaitEndsTheGoal(t *testing.T) {
	for _, state := range []string{"CLEARED", "NOT_ACTIVE", "UNSUPPORTED", ""} { // "": an older daemon
		for _, standing := range []bool{false, true} {
			t.Run(state+map[bool]string{true: " standing", false: " adhoc"}[standing], func(t *testing.T) {
				g := newGoalsOf(t, standing, false)
				g.h.set(func(h *harness) { h.clear = state })
				g.holds(item("qits-1", "IMPLEMENTING"), item("qits-2", "IMPLEMENTED"))
				g.hears(g.moved("qits-1", "IMPLEMENTING"))
				text := g.want(1, "IMPLEMENTED or later: qits-1. VERIFIED or later: qits-2.")
				g.turn()
				g.passes()
				if got := g.clearedGoals(); len(got) != 0 {
					t.Fatalf("cleared %q", got)
				}

				g.waitsFor("qits-1")
				g.turn()
				g.passes()
				if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
					t.Fatalf("cleared %q, want %q", got, text)
				}
				g.want(2, "VERIFIED or later: qits-2.", "!qits-1")

				// The wait closes: the goal names the item again, also when it is the same as the first one.
				g.waitEnds("qits-1")
				if again := g.want(3); again != text {
					t.Fatalf("%q, want %q", again, text)
				}
				g.turn()
				g.passes()
				if g.want(3); len(g.clearedGoals()) != 1 {
					t.Fatalf("cleared %q", g.clearedGoals())
				}
			})
		}
	}
}

func TestWhatElseEndsTheGoal(t *testing.T) {
	unmet := []agents.Need{{QualifiedID: ptr("qits-9"), Status: "DONE"}}
	for name, c := range map[string]struct {
		change func(g *goals)
		ends   bool
	}{
		"an unmet need": {func(g *goals) { g.held[0].Needs = unmet; g.holds(g.held...) }, true},
		"a block": {func(g *goals) {
			g.held[0].Blocked, g.held[0].BlockSource = ptr(true), ptr("EXPLICIT")
			g.holds(g.held...)
		}, true},
		"a tag":                  {func(g *goals) { g.held[0].Tags = []string{"RESERVED_FOR_HUMAN"}; g.holds(g.held...) }, true},
		"given back":             {func(g *goals) { g.gone("qits-1", "IMPLEMENTING"); g.holds(g.held[1:]...) }, true},
		"a wait without an item": {func(g *goals) { g.waitsForSomething() }, true},
		"dropped":                {func(g *goals) { g.gone("qits-1", "DROPPED"); g.holds(g.held[1:]...) }, false},
		"done":                   {func(g *goals) { g.gone("qits-1", "DONE"); g.holds(g.held[1:]...) }, false},
		"a wait for an item that is there already": {func(g *goals) { g.holds(item("qits-1", "IMPLEMENTED"), g.held[1]); g.waitsFor("qits-1") }, false},
		"a wait for another item":                  {func(g *goals) { g.waitsFor("qits-5") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoals(t)
			g.h.set(func(h *harness) { h.clear = "CLEARED" })
			g.holds(item("qits-1", "IMPLEMENTING"), item("qits-2", "IMPLEMENTING"))
			g.hears(g.moved("qits-1", "IMPLEMENTING"))
			g.want(1)
			c.change(g)
			g.on("UserPromptSubmit") // while it works, nothing happens
			g.passes()
			if got := g.clearedGoals(); len(got) != 0 {
				t.Fatalf("cleared %q in a turn", got)
			}
			g.stopsBeside() // background work does not hold it up
			g.passes()
			if got := g.clearedGoals(); (len(got) == 1) != c.ends {
				t.Fatalf("cleared %q, want %v", got, c.ends)
			}
		})
	}
}

// An agent that needs a person's answer blocks the item, as its goal says. That ends the goal and brings no other for
// the item, until the agent lifts the block. The answer itself comes in the session, where nothing tells of it.
func TestABlockForAPersonsAnswerPausesTheItem(t *testing.T) {
	for kind, state := range map[string]string{apigen.AgentHarnessClaude.String(): "CLEARED", apigen.AgentHarnessAgy.String(): "UNSUPPORTED"} {
		for _, standing := range []bool{false, true} {
			for _, other := range []bool{false, true} { // whether it holds another item that can go on
				t.Run(fmt.Sprintf("%s standing=%v other=%v", kind, standing, other), func(t *testing.T) {
					g := newGoalsOf(t, standing, false)
					g.setAgent(g.id, func(a *store.AgentWorktree) { a.Harness = kind })
					g.h.set(func(h *harness) { h.clear = state })
					items := []agents.WorkItem{item("qits-1", "IMPLEMENTING")}
					if other {
						items = append(items, item("qits-2", "IMPLEMENTED"))
					}
					g.holds(items...)
					g.hears(g.moved("qits-1", "IMPLEMENTING"))
					text, goals := g.want(1, "IMPLEMENTED or later: qits-1.", "qits work block --entity ID"), 1
					g.turn()

					g.blocks("qits-1", true)
					g.turn()
					g.passes()
					if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
						t.Fatalf("cleared %q, want %q", got, text)
					}
					if other {
						goals++
						g.want(goals, "VERIFIED or later: qits-2.", "!qits-1")
					}
					for range 3 { // nothing more comes while the question is open
						g.turn()
						g.passes()
						g.dueNow()
					}
					g.want(goals)

					g.blocks("qits-1", false)
					g.passes()
					if again := g.want(goals + 1); again != text {
						t.Fatalf("%q, want %q", again, text)
					}
					g.turn()
					g.passes()
					if g.want(goals + 1); len(g.clearedGoals()) != 1 {
						t.Fatalf("cleared %q", g.clearedGoals())
					}
				})
			}
		}
	}
}

// blocks: the agent blocks its item, or lifts the block, and the event of it comes.
func (g *goals) blocks(qid string, blocked bool) {
	g.t.Helper()
	i := slices.IndexFunc(g.held, func(w agents.WorkItem) bool { return w.QualifiedID == qid })
	g.held[i].Blocked, g.held[i].BlockSource = &blocked, nil
	if blocked {
		g.held[i].BlockSource = ptr("EXPLICIT")
	}
	g.changes(qid)
	g.holds(g.held...)
	g.n++
	if err := g.svc.OnStandingEntityBlockChanged(context.Background(), fmt.Sprintf("ev-%d", g.n), agents.EntityBlockChangedEvent{
		QualifiedID: qid, Blocked: blocked, ChangedBy: g.row(g.id).CommissionedTokenSubject}); err != nil {
		g.t.Fatal(err)
	}
}

// gone: qits-projects lists the item for the agent no more, and says its status when it is asked.
func (g *goals) gone(qid, status string) {
	g.projects.set(func(f *fakeProjects) { f.items[qid] = item(qid, status) })
}

// waitsForSomething declares a wait that names no item, as on a branch external/...
func (g *goals) waitsForSomething() {
	g.t.Helper()
	id, expires := uuid.MustParse(g.id), time.Now().Add(time.Hour)
	if _, err := g.q.InsertWait(context.Background(), store.InsertWaitParams{ID: uuid.New(), Label: "a branch",
		EventName: ptr("BranchDeliveryChanged"), Selection: ptr("{}"), CreatedAt: time.Now(), ExpiresAt: &expires, AgentID: &id,
		WaiterSubject: g.row(g.id).CommissionedTokenSubject}); err != nil {
		g.t.Fatal(err)
	}
}

// Nobody knows which item such a wait is for, so there is no goal until it ends.
func TestAWaitWithoutAnItemHoldsAllBack(t *testing.T) {
	g := newGoals(t)
	g.waitsForSomething()
	g.holds(item("qits-1", "IMPLEMENTING"))
	g.hears(g.moved("qits-1", "IMPLEMENTING"))
	g.want(0)
	g.waitEnds("")
	g.want(1, "qits-1")
}

// A daemon that cannot type it yet is asked again, and until then the goal counts as active, also over a relaunch.
func TestAGoalThatCannotBeClearedYetStaysActive(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.clear = "WAITING" })
	g.holds(item("qits-1", "IMPLEMENTING"))
	g.hears(g.moved("qits-1", "IMPLEMENTING"))
	text := g.want(1)
	g.waitsFor("qits-1")
	g.passes()
	g.anew()
	g.turn()
	g.passes()
	n := len(g.clearedGoals())
	if n == 0 {
		t.Fatal("not asked")
	}
	g.h.set(func(h *harness) { h.clear = "CLEARED" })
	g.turn()
	g.passes()
	if got := g.clearedGoals(); len(got) != n+1 || got[n] != text {
		t.Fatalf("cleared %q", got)
	}
	g.turn()
	g.passes()
	if got := g.clearedGoals(); len(got) != n+1 {
		t.Fatalf("cleared again: %q", got)
	}
}

// Nothing is typed into an agent that waits for the reset of its usage limit (qits-5705).
func TestAnAgentAtItsLimitKeepsItsGoal(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.clear = "CLEARED" })
	g.holds(item("qits-1", "IMPLEMENTING"))
	g.hears(g.moved("qits-1", "IMPLEMENTING"))
	g.want(1)
	if _, err := g.db.Exec(context.Background(), "update agent_worktree set usage_limit_since = now() where id = $1", g.id); err != nil {
		t.Fatal(err)
	}
	g.waitsFor("qits-1")
	g.passes()
	if got := g.clearedGoals(); len(got) != 0 {
		t.Fatalf("cleared %q", got)
	}
}

// What was said of an unmet need is not said again because a goal was cleared.
func TestANeedIsNotNamedAgainAfterAClearedGoal(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.clear = "CLEARED" })
	needy := item("qits-3", "READY_FOR_DEV")
	needy.Needs = []agents.Need{{QualifiedID: ptr("qits-9"), Status: "DONE"}}
	g.holds(item("qits-1", "IMPLEMENTING"), needy)
	g.hears(g.moved("qits-1", "IMPLEMENTING"))
	g.dueNow()
	g.waitsFor("qits-1")
	g.turn()
	g.passes()
	g.dueNow()
	if n := strings.Count(strings.Join(g.h.said(), "\n"), "qits-3 (needs"); n != 1 || len(g.clearedGoals()) != 1 {
		t.Fatalf("named %d times in %q, cleared %q", n, g.h.said(), g.clearedGoals())
	}
}
