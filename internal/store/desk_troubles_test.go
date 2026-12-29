package store_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// A desk has one trouble of a kind at a time, told of once, its issue asked for by one process at a time. One that is over does not
// stand in the way of the next (qits-5823).
func TestDeskTroubleQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	list := func(want int) []store.DeskTrouble {
		t.Helper()
		l, err := q.ListDeskTroubles(ctx)
		if err != nil || len(l) != want {
			t.Fatalf("%+v, want %d: %v", l, want, err)
		}
		return l
	}
	one := func(n int64, err error) int64 { t.Helper(); must(t, "write", err); return n }
	begin := func(kind string, since int) {
		t.Helper()
		must(t, "begin", q.BeginDeskTrouble(ctx, store.BeginDeskTroubleParams{WorkspaceID: w.ID, Kind: kind, Since: at(since)}))
	}
	if _, err := q.FindDeskFailure(ctx, w.ID); err == nil {
		t.Fatal("a failure without one")
	}
	begin("FAILED", 1)
	begin("FAILED", 2)
	begin("MEMORY", 3)
	a := list(2)[0]
	if since, err := q.FindDeskFailure(ctx, w.ID); err != nil || !since.Equal(at(1)) {
		t.Fatalf("%s %v", since, err)
	}
	for _, want := range []int64{1, 0} {
		if n := one(q.TellDeskTrouble(ctx, store.TellDeskTroubleParams{ID: a.ID, ToldAt: at(6)})); n != want {
			t.Fatalf("told %d, want %d", n, want)
		}
	}
	claim := func(now int, want int64) {
		t.Helper()
		if n := one(q.ClaimDeskTroubleFiling(ctx, store.ClaimDeskTroubleFilingParams{ID: a.ID, FilingAt: at(now), Before: at(now - 2)})); n != want {
			t.Fatalf("claimed %d at %d, want %d", n, now, want)
		}
	}
	claim(6, 1)
	claim(7, 0)
	claim(9, 1)
	must(t, "issue", q.SetDeskTroubleIssue(ctx, store.SetDeskTroubleIssueParams{ID: a.ID, Issue: "qits-1"}))
	claim(20, 0)
	for _, want := range []int64{1, 0} {
		if n := one(q.EndDeskTrouble(ctx, store.EndDeskTroubleParams{ID: a.ID, OverAt: at(21)})); n != want {
			t.Fatalf("ended %d, want %d", n, want)
		}
	}
	if _, err := q.FindDeskFailure(ctx, w.ID); err == nil {
		t.Fatal("a failure that is over")
	}
	begin("FAILED", 22)
	if l := list(3); *l[0].Issue != "qits-1" || !l[0].FilingAt.Equal(at(9)) || l[0].OverAt == nil || !l[2].Since.Equal(at(22)) {
		t.Fatalf("%+v", l)
	}
	must(t, "forget", q.ForgetDeskTrouble(ctx, a.ID))
	list(2)
}

func TestListWantedProjectWorkspaces(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	_, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "another workspace", err)
	w, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	wanted := func(what string, want int) {
		t.Helper()
		if list, err := q.ListWantedProjectWorkspaces(ctx); err != nil || len(list) != want {
			t.Fatalf("%s: %d, want %d: %v", what, len(list), want, err)
		}
	}
	for _, c := range []struct {
		set  string
		want int
	}{
		{"runtime_status = 'STOPPED'", 0},
		{"runtime_status = 'RUNNING'", 1},
		{"runtime_status = 'FAILED'", 0},
		{"runtime_status = 'STOPPED', queued_at = now()", 1},
		{"queued_at = null, commissioned_token_id = 't'", 1},
		{"commissioned_token_id = null, runtime_status = 'RUNNING', lease_id = gen_random_uuid()", 0},
		{"lease_id = null, runtime_status = 'FAILED', repository_project = 'billing', repository_name = 'invoices'", 0},
	} {
		_, err := pool.Exec(ctx, "update workspace set "+c.set+" where id = $1", w.ID)
		must(t, c.set, err)
		wanted(c.set, c.want)
	}
	// An agent that never ran there is queued without the workspace.
	_, err = pool.Exec(ctx, `insert into agent_worktree (id, repository_id, kind, project_slug, agent_name, surface, harness, state, run_state, created_at)
		values (gen_random_uuid(), 'r1', 'PROJECT', 'billing', 'desk', 'desk', 'CLAUDE', 'ACTIVE', 'QUEUED', now())`)
	must(t, "agent", err)
	wanted("a queued agent", 1)
	for _, c := range []struct {
		set  string
		want int
	}{
		{"run_state = 'STOPPED'", 0},
		{"run_state = 'QUEUED', state = 'REMOVED'", 0},
		{"state = 'ACTIVE', repository_id = 'r2'", 0},
		{"repository_id = null, repository_project = 'billing', repository_name = 'invoices'", 1},
		{"repository_name = 'another'", 0},
	} {
		_, err := pool.Exec(ctx, "update agent_worktree set "+c.set)
		must(t, c.set, err)
		wanted(c.set, c.want)
	}
}
