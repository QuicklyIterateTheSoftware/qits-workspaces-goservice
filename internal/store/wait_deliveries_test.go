package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// A branch wait accounts for its branch's delivery up to a time that never
// moves back, also once it is closed, and its rows go with it (qits-5060).
func TestWaitDeliveryQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	a := newAgent(t, q, "w1", 1)
	declared := func(kind string, minute int) store.AgentWait {
		p := agentWait(a.ID, "BranchDeliveryChanged", minute)
		p.WaiterSubject, p.SubjectKind, p.SubjectRef = ptr("tok-a"), &kind, ptr("ticket/qits-1")
		return insertWait(t, q, p)
	}
	wait, other := declared("BRANCH", 1), declared("OTHER", 2)
	account := func(id uuid.UUID, repository string, at time.Time) {
		t.Helper()
		must(t, "account", q.AccountWaitDelivery(ctx, store.AccountWaitDeliveryParams{WaitID: id, Repository: repository, AccountedAt: at}))
	}
	account(wait.ID, "repo-b", at(3))
	account(wait.ID, "repo-a", at(5))
	account(wait.ID, "repo-a", at(4)) // never back
	account(other.ID, "repo-c", at(9))
	rows, err := q.ListWaitDeliveries(ctx, wait.ID)
	must(t, "list", err)
	if len(rows) != 2 || rows[0].Repository != "repo-a" || !rows[0].AccountedAt.Equal(at(5)) || !rows[1].AccountedAt.Equal(at(3)) {
		t.Fatalf("rows %+v", rows)
	}

	wait.State, wait.ClosedAt = apigen.AgentWaitStateMatched.String(), ptr(at(6))
	_, err = q.UpdateWait(ctx, waitUpdate(wait))
	must(t, "close", err)
	for _, c := range []struct {
		holder, branch, repository string
		at                         time.Time
		want                       bool
	}{
		{"tok-a", "ticket/qits-1", "repo-a", at(4), true},
		{"tok-a", "ticket/qits-1", "repo-a", at(5), true},
		{"tok-a", "ticket/qits-1", "repo-a", at(6), false},
		{"tok-a", "ticket/qits-1", "repo-b", at(4), false},
		{"tok-a", "ticket/qits-1", "repo-c", at(4), false}, // not a branch wait
		{"tok-a", "ticket/qits-2", "repo-a", at(4), false},
		{"tok-b", "ticket/qits-1", "repo-a", at(4), false},
	} {
		got, err := q.HolderAccountsForDelivery(ctx, store.HolderAccountsForDeliveryParams{Holder: c.holder,
			Branch: c.branch, Repository: c.repository, At: c.at})
		must(t, "accounts", err)
		if got != c.want {
			t.Fatalf("%+v: %v", c, got)
		}
	}

	_, err = pool.Exec(ctx, `delete from agent_wait where id = $1`, wait.ID)
	must(t, "delete wait", err)
	rows, err = q.ListWaitDeliveries(ctx, wait.ID)
	must(t, "list", err)
	if len(rows) != 0 {
		t.Fatalf("%d rows outlived their wait", len(rows))
	}
}
