package store_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The wait of a desk is told once, its issue asked for by one process at a time, and another wait changes nothing of it (qits-5823).
func TestDeskMemoryWaitQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	tell := func(want int64) {
		t.Helper()
		if n, err := q.TellDeskMemoryWait(ctx, store.TellDeskMemoryWaitParams{WorkspaceID: w.ID, Since: at(1), ToldAt: at(6)}); err != nil || n != want {
			t.Fatalf("told %d, want %d: %v", n, want, err)
		}
	}
	claim := func(since, now int, want int64) {
		t.Helper()
		n, err := q.ClaimDeskMemoryWaitFiling(ctx, store.ClaimDeskMemoryWaitFilingParams{WorkspaceID: w.ID, Since: at(since), FilingAt: at(now), Before: at(now - 2)})
		if err != nil || n != want {
			t.Fatalf("claimed %d at %d, want %d: %v", n, now, want, err)
		}
	}
	tell(1)
	tell(0)
	claim(2, 6, 0)
	claim(1, 6, 1)
	claim(1, 7, 0)
	claim(1, 9, 1)
	must(t, "issue", q.SetDeskMemoryWaitIssue(ctx, store.SetDeskMemoryWaitIssueParams{WorkspaceID: w.ID, Since: at(1), Issue: "qits-1"}))
	claim(1, 20, 0)
	must(t, "end another", q.EndDeskMemoryWait(ctx, store.EndDeskMemoryWaitParams{WorkspaceID: w.ID, Since: at(2)}))
	list, err := q.ListDeskMemoryWaits(ctx)
	if err != nil || len(list) != 1 || *list[0].Issue != "qits-1" || !list[0].FilingAt.Equal(at(9)) {
		t.Fatalf("%+v %v", list, err)
	}
	must(t, "end", q.EndDeskMemoryWait(ctx, store.EndDeskMemoryWaitParams{WorkspaceID: w.ID, Since: at(1)}))
	if list, err = q.ListDeskMemoryWaits(ctx); err != nil || len(list) != 0 {
		t.Fatalf("%+v %v", list, err)
	}
}

func TestListWantedProjectWorkspaces(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	_, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "another workspace", err)
	w, err := q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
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
	} {
		_, err := pool.Exec(ctx, "update workspace set "+c.set+" where id = $1", w.ID)
		must(t, c.set, err)
		if list, err := q.ListWantedProjectWorkspaces(ctx); err != nil || len(list) != c.want {
			t.Fatalf("%s: %d, want %d: %v", c.set, len(list), c.want, err)
		}
	}
}
