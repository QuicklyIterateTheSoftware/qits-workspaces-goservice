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

// A desk that failed again and again has one trouble for that, which begins with 3 failures and ends when the last one is over for long, and
// only one of the kinds FAILED and REPEATED gets an issue (qits-5837).
func TestDeskFailureQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	other, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r2"})
	must(t, "insert", err)
	list := func(want int) []store.DeskFailure {
		t.Helper()
		l, err := q.ListDeskFailures(ctx)
		if err != nil || len(l) != want {
			t.Fatalf("%+v, want %d: %v", l, want, err)
		}
		return l
	}
	note := func(id int64, when int, why string) {
		t.Helper()
		must(t, "note", q.NoteDeskFailure(ctx, store.NoteDeskFailureParams{WorkspaceID: id, FailedAt: at(when), Why: why}))
	}
	begin := func(after int) {
		t.Helper()
		must(t, "begin", q.BeginRepeatedDeskTrouble(ctx, store.BeginRepeatedDeskTroubleParams{WorkspaceID: w.ID, After: at(after), Times: 3}))
	}
	troubles := func(want int) []store.DeskTrouble {
		t.Helper()
		l, err := q.ListDeskTroubles(ctx)
		if err != nil || len(l) != want {
			t.Fatalf("%+v, want %d: %v", l, want, err)
		}
		return l
	}
	claim := func(id int64, now int, want int64) {
		t.Helper()
		n, err := q.ClaimDeskTroubleFiling(ctx, store.ClaimDeskTroubleFilingParams{ID: id, FilingAt: at(now), Before: at(now - 2)})
		if err != nil || n != want {
			t.Fatalf("claimed %d, want %d: %v", n, want, err)
		}
	}
	end := func(id int64, before int, want int64) {
		t.Helper()
		n, err := q.EndRepeatedDeskTrouble(ctx, store.EndRepeatedDeskTroubleParams{ID: id, OverAt: at(50), Before: at(before)})
		if err != nil || n != want {
			t.Fatalf("ended %d, want %d: %v", n, want, err)
		}
	}
	note(w.ID, 1, "a")
	note(w.ID, 2, "b")
	if f := list(1)[0]; !f.FailedAt.Equal(at(1)) || !f.LastAt.Equal(at(2)) || f.Why != "b" || f.OverAt != nil {
		t.Fatalf("%+v", f)
	}
	for i := 3; i <= 5; i += 2 {
		must(t, "end", q.EndNotedDeskFailure(ctx, store.EndNotedDeskFailureParams{WorkspaceID: w.ID, OverAt: at(i)}))
		note(w.ID, i+1, "c")
	}
	note(other.ID, 6, "d")
	if l := list(4); !l[0].OverAt.Equal(at(3)) || l[2].OverAt != nil || l[3].OverAt != nil {
		t.Fatalf("%+v", l)
	}
	begin(1) // the first is not after it
	troubles(0)

	// An issue tells that it fails already, or is asked for.
	must(t, "failed", q.BeginDeskTrouble(ctx, store.BeginDeskTroubleParams{WorkspaceID: w.ID, Kind: "FAILED", Since: at(6)}))
	failed := troubles(1)[0].ID
	claim(failed, 7, 1)
	begin(0)
	troubles(1)
	_, err = pool.Exec(ctx, "update desk_trouble set filing_at = null")
	must(t, "not asked", err)
	begin(0)
	begin(0)
	repeated := troubles(2)[1]
	if repeated.Kind != "REPEATED" || !repeated.Since.Equal(at(1)) {
		t.Fatalf("%+v", repeated)
	}
	claim(failed, 8, 0)

	// It goes on while the desk is down, and for a time after that. Its failures are kept until the issue has counted them.
	end(repeated.ID, 40, 0)
	last := list(4)[2]
	for _, over := range []int{10, 11} { // the first counts
		must(t, "end by id", q.EndNotedDeskFailureByID(ctx, store.EndNotedDeskFailureByIDParams{ID: last.ID, OverAt: at(over)}))
	}
	end(repeated.ID, 9, 0)
	must(t, "delete", q.DeleteOldDeskFailures(ctx, at(20)))
	list(4)
	claim(repeated.ID, 8, 1)
	must(t, "issue", q.SetDeskTroubleIssue(ctx, store.SetDeskTroubleIssueParams{ID: repeated.ID, Issue: "qits-1"}))
	must(t, "delete", q.DeleteOldDeskFailures(ctx, at(9)))
	list(2)
	end(repeated.ID, 10, 1)
	end(repeated.ID, 10, 0)
	claim(failed, 12, 1)
	must(t, "delete", q.DeleteOldDeskFailures(ctx, at(10)))
	list(1)

	// A workspace that is closed has none, though it is down.
	must(t, "again", q.BeginDeskTrouble(ctx, store.BeginDeskTroubleParams{WorkspaceID: other.ID, Kind: "REPEATED", Since: at(6)}))
	again := troubles(3)[2].ID
	end(again, 40, 0)
	_, err = pool.Exec(ctx, "update workspace set status = 'ABANDONED' where id = $1", other.ID)
	must(t, "close", err)
	end(again, 40, 1)
}
