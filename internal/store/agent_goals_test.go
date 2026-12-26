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
	told, err := q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: &first})
	must(t, "due", err)
	if told != "{}" {
		t.Fatalf("told %q", told)
	}
	due(0, 0)
	due(1, 1)

	_, err = q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: &second})
	must(t, "due again", err)
	settle := store.SettleAgentGoalParams{AgentID: a.ID, DueAt: &first, Told: `{"x":1}`, SaidID: &said}
	n, err := q.SettleAgentGoal(ctx, settle)
	must(t, "settle", err)
	if n != 0 {
		t.Fatal("settled for an event before the last one")
	}
	settle.DueAt = &second
	n, err = q.SettleAgentGoal(ctx, settle)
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
}
