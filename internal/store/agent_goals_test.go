package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// A goal is settled only for the event it was built after: a later one keeps it due (qits-5415).
func TestAgentGoalQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a, said := newAgent(t, q, "w-1", 1), uuid.New()
	first, second := at(1), at(2)
	due := func(minute, want int) {
		t.Helper()
		got, err := q.ListDueAgentGoals(ctx, at(minute))
		must(t, "due", err)
		if len(got) != want {
			t.Fatalf("%d due at %d, want %d", len(got), minute, want)
		}
	}
	goal, err := q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: first, Since: at(0)})
	must(t, "due", err)
	if goal.Told != "{}" {
		t.Fatalf("told %q", goal.Told)
	}
	due(0, 0)
	due(1, 1)

	_, err = q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: second, Since: first})
	must(t, "due again", err)
	say := store.SayAgentGoalParams{AgentID: a.ID, DueAt: &first, SaidTold: ptr(`{"qits-1":1,"qits-2":2}`), SaidID: &said, Sent: ptr("both")}
	n, err := q.SayAgentGoal(ctx, say)
	must(t, "settle", err)
	if n != 0 {
		t.Fatal("settled for an event before the last one")
	}
	say.DueAt = &second
	n, err = q.SayAgentGoal(ctx, say)
	must(t, "settle", err)
	due(9, 0)
	is, err := q.IsAgentGoal(ctx, store.IsAgentGoalParams{AgentID: a.ID, SaidID: &said})
	must(t, "is", err)
	other := uuid.New()
	not, err := q.IsAgentGoal(ctx, store.IsAgentGoalParams{AgentID: a.ID, SaidID: &other})
	must(t, "is not", err)
	if n != 1 || !is || not {
		t.Fatalf("%d %v %v", n, is, not)
	}
	row := func(what, told string, minute int) {
		t.Helper()
		got, err := q.ListDueAgentGoals(ctx, at(minute))
		must(t, what, err)
		if len(got) != 1 || got[0].Told != told || !got[0].DueAt.Equal(at(minute)) {
			t.Fatalf("%s: %+v", what, got)
		}
	}

	// Taken, it is what the agent was told of; a wait that ended takes its item out again.
	for id, want := range map[*uuid.UUID]int{&other: 0, &said: 1} {
		n, err := q.TakeAgentGoal(ctx, store.TakeAgentGoalParams{AgentID: a.ID, SaidID: id})
		must(t, "taken", err)
		if len(n) != want || (want > 0 && n[0] != "both") {
			t.Fatalf("%q taken, want %d", n, want)
		}
	}
	must(t, "after a wait", q.AgentGoalAfterWait(ctx, store.AgentGoalAfterWaitParams{AgentID: &a.ID, QualifiedID: "qits-1", At: at(3)}))
	row("after a wait", `{"qits-2": 2}`, 3)

	// Dropped, nothing of it was told.
	third := at(3)
	n, err = q.SayAgentGoal(ctx, store.SayAgentGoalParams{AgentID: a.ID, DueAt: &third, SaidTold: ptr(`{}`), SaidID: &other, Sent: ptr("none")})
	must(t, "say", err)
	dropped, err := q.DropAgentGoal(ctx, store.DropAgentGoalParams{AgentID: a.ID, SaidID: &other, Later: at(4)})
	must(t, "drop", err)
	if n != 1 || dropped != 1 {
		t.Fatalf("%d said, %d dropped", n, dropped)
	}
	row("dropped", `{"qits-2": 2}`, 4)
	if got, err := q.ListDueAgentGoals(ctx, at(4)); err != nil || got[0].Sent == nil || *got[0].Sent != "both" {
		t.Fatalf("the goal before the dropped one is the last one sent: %+v %v", got, err)
	}
}

// A new harness is one until it has taken a goal that names everything (qits-5509).
func TestAgentGoalOfANewHarness(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w-1", 1)
	row := func(minute int, anew bool, since int) store.AgentGoal {
		t.Helper()
		got, err := q.ListDueAgentGoals(ctx, at(minute))
		must(t, "due", err)
		due, err := q.ListAgentGoalsDue(ctx, []uuid.UUID{a.ID, uuid.New()})
		must(t, "due since", err)
		if len(got) != 1 || got[0].Anew != anew || len(due) != 1 || due[0].AgentID != a.ID || !due[0].Since.Equal(at(since)) {
			t.Fatalf("%+v %+v", got, due)
		}
		return got[0]
	}
	say := func(minute int, next *int) uuid.UUID {
		t.Helper()
		id, due := uuid.New(), at(minute)
		p := store.SayAgentGoalParams{AgentID: a.ID, DueAt: &due, SaidTold: ptr(`{"qits-1":1}`), SaidID: &id, Sent: ptr(id.String())}
		if next != nil {
			p.Next = ptr(at(*next))
		}
		n, err := q.SayAgentGoal(ctx, p)
		must(t, "say", err)
		if n != 1 {
			t.Fatal("not said")
		}
		return id
	}
	take := func(id uuid.UUID) {
		t.Helper()
		_, err := q.TakeAgentGoal(ctx, store.TakeAgentGoalParams{AgentID: a.ID, SaidID: &id})
		must(t, "take", err)
	}
	anew := func(minute int) {
		t.Helper()
		must(t, "anew", q.AgentGoalAnew(ctx, store.AgentGoalAnewParams{AgentID: a.ID, DueAt: at(minute), Since: at(minute - 1)}))
	}
	due := func(minute int) {
		t.Helper()
		_, err := q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: at(minute), Since: at(minute - 1)})
		must(t, "due", err)
	}

	must(t, "first", q.AgentGoalFirst(ctx, store.AgentGoalFirstParams{AgentID: a.ID, DueAt: at(2), Since: at(1)}))
	row(2, false, 1)
	anew(4)
	due(5) // an event moves the goal, not since when it is due
	row(5, true, 3)

	// A goal that leaves something out does not end it, and neither does one that is dropped.
	take(say(5, ptr(6)))
	row(6, true, 3)
	id := say(6, nil)
	if _, err := q.DropAgentGoal(ctx, store.DropAgentGoalParams{AgentID: a.ID, SaidID: &id, Later: at(7)}); err != nil {
		t.Fatal(err)
	}
	row(7, true, 3)

	// One on its way when the harness is launched was built for the one before. It keeps its brake, and
	// nothing from before it counts.
	id = say(7, nil)
	anew(9)
	if g := row(9, true, 8); g.Sent == nil || *g.Sent != id.String() || g.SentBefore != nil || g.Told != "{}" {
		t.Fatalf("%+v", g)
	}
	take(id)
	row(9, true, 8)

	take(say(9, nil))
	due(12)
	row(12, false, 11)

	// Nothing to say ends it too.
	anew(14)
	if g := row(14, true, 13); g.Sent != nil {
		t.Fatalf("%+v", g)
	}
	fourteen := at(14)
	if _, err := q.SettleAgentGoal(ctx, store.SettleAgentGoalParams{AgentID: a.ID, DueAt: &fourteen, Told: "{}"}); err != nil {
		t.Fatal(err)
	}
	due(16)
	row(16, false, 15)
}
