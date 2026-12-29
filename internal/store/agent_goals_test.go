package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// goalRow drives the one goal row of an agent; its times are minutes.
type goalRow struct {
	*testing.T
	q  *store.Queries
	id uuid.UUID
}

func (r goalRow) first(minute int, goesOn bool, needs ...string) {
	r.Helper()
	must(r.T, "first", r.q.AgentGoalFirst(context.Background(), store.AgentGoalFirstParams{AgentID: r.id, At: at(minute), GoesOn: goesOn, Needs: needs}))
}

func (r goalRow) anew(minute int) {
	r.Helper()
	must(r.T, "anew", r.q.AgentGoalAnew(context.Background(), store.AgentGoalAnewParams{AgentID: r.id, At: at(minute)}))
}

// due checks when the goal is due, and since when an agent is shown to wait for it, -1 for never.
func (r goalRow) due(minute, since int) store.AgentGoal {
	r.Helper()
	ctx := context.Background()
	all, err := r.q.ListDueAgentGoals(ctx, at(59))
	must(r.T, "due", err)
	if minute < 0 {
		if len(all) != 0 {
			r.Fatalf("due: %+v", all)
		}
	} else if len(all) != 1 || !all[0].DueAt.Equal(at(minute)) {
		r.Fatalf("%+v, want one due at %d", all, minute)
	}
	shown, err := r.q.ListAgentGoalsDue(ctx, []uuid.UUID{r.id, uuid.New()})
	must(r.T, "shown", err)
	if (since < 0 && len(shown) != 0) || (since >= 0 && (len(shown) != 1 || !shown[0].Since.Equal(at(since)))) {
		r.Fatalf("shown %+v, want %d", shown, since)
	}
	if len(all) == 0 {
		return store.AgentGoal{}
	}
	return all[0]
}

func (r goalRow) say(due, again int, want int64) uuid.UUID {
	r.Helper()
	id, was, next := uuid.New(), at(due), at(again)
	n, err := r.q.SayAgentGoal(context.Background(), store.SayAgentGoalParams{AgentID: r.id, DueAt: &was, Again: &next, SaidID: &id, Told: "{}"})
	if err != nil || n != want {
		r.Fatalf("said %d %v, want %d", n, err, want)
	}
	return id
}

func (r goalRow) take(id uuid.UUID, want int64) {
	r.Helper()
	if n, err := r.q.TakeAgentGoal(context.Background(), store.TakeAgentGoalParams{AgentID: r.id, SaidID: &id}); err != nil || n != want {
		r.Fatalf("taken %d %v, want %d", n, err, want)
	}
}

func (r goalRow) settle(due int, told string) {
	r.Helper()
	was := at(due)
	if n, err := r.q.SettleAgentGoal(context.Background(), store.SettleAgentGoalParams{AgentID: r.id, DueAt: &was, Told: told}); err != nil || n != 1 {
		r.Fatalf("settled %d %v", n, err)
	}
}

func newGoalRow(t *testing.T) (goalRow, func(string, ...any)) {
	t.Helper()
	db := testkit.Database(t)
	q := store.New(db)
	return goalRow{t, q, newAgent(t, q, "w-1", 1).ID}, func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
}

// A goal that is due stays due as it is, and after one the next is due at its time, whatever is found meanwhile.
func TestAgentGoalQueries(t *testing.T) {
	r, _ := newGoalRow(t)
	r.first(1, true)
	r.first(2, true)
	r.due(1, 1)
	r.say(2, 30, 0) // another process was faster
	id := r.say(1, 30, 1)
	is, err := r.q.IsAgentGoal(context.Background(), store.IsAgentGoalParams{AgentID: r.id, SaidID: &id})
	other := uuid.New()
	not, err2 := r.q.IsAgentGoal(context.Background(), store.IsAgentGoalParams{AgentID: r.id, SaidID: &other})
	if err != nil || err2 != nil || !is || not {
		t.Fatalf("%v %v %v %v", is, not, err, err2)
	}
	r.first(3, true)
	r.due(30, -1)
	r.take(other, 0)
	r.take(id, 1)
	r.first(4, true)
	r.due(30, -1)

	// Dropped, it is due as before, but later.
	id = r.say(30, 50, 1)
	if n, err := r.q.DropAgentGoal(context.Background(), store.DropAgentGoalParams{AgentID: r.id, SaidID: &id, Later: at(31)}); err != nil || n != 1 {
		t.Fatalf("dropped %d %v", n, err)
	}
	r.due(31, -1)

	// Settled, only an item that goes on or a need that was not told of makes one due.
	r.settle(31, `{"qits-1":"NEEDS","qits-2":"VERIFIED"}`)
	r.first(32, false, "qits-1")
	r.first(32, false)
	r.due(-1, -1)
	r.first(33, false, "qits-1", "qits-2")
	r.due(33, 33)
	r.settle(33, "{}")
	r.first(34, true, "qits-1")
	r.due(34, 34)
}

// A new harness is one until it has taken a goal (qits-5509).
func TestAgentGoalOfANewHarness(t *testing.T) {
	r, _ := newGoalRow(t)
	anew := func(minute, since int, want bool) {
		t.Helper()
		if g := r.due(minute, since); g.Anew != want || g.Told != "{}" {
			t.Fatalf("%+v, want anew %v", g, want)
		}
	}
	r.anew(3)
	r.first(4, true)
	anew(3, 3, true)

	// A goal that is dropped does not end it.
	id := r.say(3, 30, 1)
	if _, err := r.q.DropAgentGoal(context.Background(), store.DropAgentGoalParams{AgentID: r.id, SaidID: &id, Later: at(5)}); err != nil {
		t.Fatal(err)
	}
	anew(5, 3, true)

	// One on its way when the harness is launched was built for the one before.
	id = r.say(5, 30, 1)
	r.anew(7)
	r.take(id, 1)
	anew(7, 7, true)
	r.take(r.say(7, 37, 1), 1)
	anew(37, -1, false)

	// The launch does not wait for that time, and nothing to say ends it too.
	r.anew(9)
	anew(9, 9, true)
	r.settle(9, "{}")
	r.first(10, true)
	anew(10, 10, false)
}

// The goal that the session took stays active over a relaunch, until it is ended (qits-5771).
func TestTheActiveAgentGoal(t *testing.T) {
	ctx := context.Background()
	r, exec := newGoalRow(t)
	active := func(want int) *string {
		t.Helper()
		got, err := r.q.ListActiveAgentGoals(ctx)
		must(t, "active", err)
		if len(got) != want {
			t.Fatalf("%+v, want %d", got, want)
		}
		if want == 0 {
			return nil
		}
		return got[0].Active
	}
	r.first(1, true)
	id := r.say(1, 30, 1)
	exec("update agent_worktree set said_id = $1, said_text = $2 where id = $3", id, `do "it"`, r.id)
	active(0) // it is on its way
	r.take(id, 1)
	r.anew(2)
	goal := active(1)
	var text struct{ Text string }
	if err := json.Unmarshal([]byte(*goal), &text); err != nil || text.Text != `do "it"` {
		t.Fatalf("%s %v", *goal, err)
	}
	for _, c := range []struct {
		active *string
		want   int64
	}{{ptr("{}"), 0}, {goal, 1}, {goal, 0}} {
		if n, err := r.q.EndAgentGoal(ctx, store.EndAgentGoalParams{AgentID: r.id, Active: c.active}); err != nil || n != c.want {
			t.Fatalf("ended %d %v, want %d", n, err, c.want)
		}
	}
	active(0)
	r.due(-1, -1)
	r.first(3, true) // at once
	r.due(3, 3)
}

// Which waits pause an item is a matter of their event.
func TestItemsPausedByWaits(t *testing.T) {
	ctx := context.Background()
	r, exec := newGoalRow(t)
	for item, event := range map[string]any{"qits-1": "BranchDeliveryChanged", "qits-2": "EntityTransitioned", "qits-3": nil} {
		exec("insert into agent_wait (id, agent_id, work_qualified_id, label, event_name, created_at) values ($1, $2, $3, 'x', $4, $5)",
			uuid.New(), r.id, item, event, time.Now())
	}
	got, err := r.q.ListItemsPausedByWaits(ctx, store.ListItemsPausedByWaitsParams{AgentID: r.id})
	if err != nil || len(got) != 1 || got[0] != "qits-1" {
		t.Fatalf("%q %v", got, err)
	}
}
