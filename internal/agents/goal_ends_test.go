package agents_test

import (
	"context"
	"slices"
	"testing"
	"time"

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

func TestAGoalComesAfterFiveIdleMinutes(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.GoalQuiet = 5 * time.Minute })
	g.has(item("qits-1", "READY_FOR_DEV"))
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
	g.want(1)
}

// The goal is cleared once the last item that could go on waits for its release, and comes again after the wait.
func TestAWaitForAReleaseEndsTheGoal(t *testing.T) {
	for _, state := range []string{"CLEARED", "NOT_ACTIVE", "UNSUPPORTED", ""} { // "": an older daemon
		for _, standing := range []bool{false, true} {
			t.Run(state+map[bool]string{true: " standing", false: " adhoc"}[standing], func(t *testing.T) {
				g := newGoalsOf(t, standing, false)
				g.h.set(func(h *harness) { h.clear = state })
				cleared := func(want ...string) {
					t.Helper()
					g.turn()
					g.passes()
					if got := g.clearedGoals(); !slices.Equal(got, want) {
						t.Fatalf("cleared %q, want %q", got, want)
					}
				}
				g.has(item("qits-1", "IMPLEMENTING"), item("qits-2", "IMPLEMENTED"), item("qits-3", "VERIFIED"))
				text := g.want(1)
				cleared()
				g.declares("BranchDeliveryChanged", "qits-1", false)
				cleared() // qits-2 can go on
				g.declares("", "qits-2", false)
				cleared() // a timer pauses nothing
				g.declares("ReleaseRequestStateChanged", "qits-2", false)
				cleared(text)
				for range 3 {
					g.again()
				}
				cleared(text)
				g.want(1)

				g.waitEnds("qits-1") // without half an hour in between
				if again := g.want(2); again != text {
					t.Fatalf("%q, want %q", again, text)
				}
				cleared(text)
				g.want(2)
			})
		}
	}
}

func TestWhatElseEndsTheGoal(t *testing.T) {
	reserved := item("qits-1", "IMPLEMENTING")
	reserved.Tags = []string{"RESERVED_FOR_HUMAN"}
	unmetBlocked := needs("qits-1", "IMPLEMENTING", agents.Need{QualifiedID: ptr("qits-9"), Status: "DONE"})
	unmetBlocked.Blocked, unmetBlocked.BlockSource = ptr(true), ptr("UNMET_NEEDS")
	for name, c := range map[string]struct {
		left []agents.WorkItem
		ends bool
	}{
		"an unmet need":          {[]agents.WorkItem{needs("qits-1", "IMPLEMENTING", agents.Need{QualifiedID: ptr("qits-9"), Status: "DONE"})}, true},
		"blocked by unmet needs": {[]agents.WorkItem{unmetBlocked}, true},
		"a block":                {[]agents.WorkItem{blocked("qits-1", "IMPLEMENTING", "EXPLICIT")}, true},
		"a tag":                  {[]agents.WorkItem{reserved}, true},
		"a tag, and the rest is": {[]agents.WorkItem{reserved, item("qits-2", "VERIFIED"), item("qits-3", "REFINED")}, true},
		"another can go on":      {[]agents.WorkItem{reserved, item("qits-2", "VERIFYING")}, false},
		// These reach it, which its own check finds.
		"given back": {nil, false},
		"VERIFIED":   {[]agents.WorkItem{item("qits-1", "VERIFIED")}, false},
		"REFINED":    {[]agents.WorkItem{item("qits-1", "REFINED")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoals(t)
			g.h.set(func(h *harness) { h.clear = "CLEARED" })
			g.has(item("qits-1", "IMPLEMENTING"))
			g.want(1)
			g.on("UserPromptSubmit") // while it works, nothing happens
			g.has(c.left...)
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

// An agent that needs a person's answer blocks the item, as its goal says. That ends the goal until the agent lifts the
// block. The answer itself comes in the session, where nothing tells of it.
func TestABlockForAPersonsAnswerPausesTheItem(t *testing.T) {
	for kind, state := range map[string]string{apigen.AgentHarnessClaude.String(): "CLEARED", apigen.AgentHarnessAgy.String(): "UNSUPPORTED"} {
		t.Run(kind, func(t *testing.T) {
			g := newGoals(t)
			g.setAgent(g.id, func(a *store.AgentWorktree) { a.Harness = kind })
			g.h.set(func(h *harness) { h.clear = state })
			g.has(item("qits-1", "IMPLEMENTING"))
			text := g.want(1)
			g.holds(blocked("qits-1", "IMPLEMENTING", "EXPLICIT"))
			for range 3 {
				g.turn()
				g.again()
			}
			if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
				t.Fatalf("cleared %q, want %q", got, text)
			}
			g.want(1)
			g.has(item("qits-1", "IMPLEMENTING"))
			g.want(2)
		})
	}
}

// A daemon that cannot type it yet is asked again, and until then the goal counts as active, also over a relaunch.
func TestAGoalThatCannotBeClearedYetStaysActive(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.clear = "WAITING" })
	g.has(item("qits-1", "IMPLEMENTING"))
	text := g.want(1)
	g.declares("BranchDeliveryChanged", "qits-1", false)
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
	g.has(item("qits-1", "IMPLEMENTING"))
	g.want(1)
	if _, err := g.db.Exec(context.Background(), "update agent_worktree set usage_limit_since = now() where id = $1", g.id); err != nil {
		t.Fatal(err)
	}
	g.declares("BranchDeliveryChanged", "qits-1", false)
	g.passes()
	if got := g.clearedGoals(); len(got) != 0 {
		t.Fatalf("cleared %q", got)
	}
}

// Nor is a goal given or cleared just after an error that may be a usage limit; a moment later it is.
func TestAGoalWaitsAfterAnErrorThatMayBeALimit(t *testing.T) {
	for name, given := range map[string]bool{"to be given": false, "to be cleared": true} {
		t.Run(name, func(t *testing.T) {
			g := newGoals(t)
			g.h.set(func(h *harness) { h.clear = "CLEARED" })
			if given {
				g.has(item("qits-1", "IMPLEMENTING"))
				g.want(1)
			}
			fails := func(ago time.Duration) {
				t.Helper()
				r := g.row(g.id)
				g.svc.Listener().DaemonFrame(*r.WorkspaceID, daemonproto.AgentActivity{CommandID: r.CommandID, SessionID: ptr("session-1"), State: ptr("IDLE"),
					HookEvent: ptr("Stop"), At: time.Now().Add(-ago).UnixMilli(), AgentID: &g.id, AwaitingInput: ptr(true), StoppedOnError: ptr(true)})
				g.idle()
			}
			typed := func() int { return len(g.goals()) + len(g.clearedGoals()) }
			before := typed()
			fails(0)
			if given {
				g.declares("BranchDeliveryChanged", "qits-1", false)
			} else {
				g.holds(item("qits-1", "IMPLEMENTING"))
			}
			g.passes()
			if n := typed(); n != before {
				t.Fatalf("%d goals were typed or cleared after the error", n-before)
			}
			fails(2 * time.Minute)
			g.passes()
			if n := typed(); n != before+1 {
				t.Fatalf("%d goals were typed or cleared a moment later", n-before)
			}
		})
	}
}
