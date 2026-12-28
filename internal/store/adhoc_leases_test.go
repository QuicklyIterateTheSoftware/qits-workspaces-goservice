package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func adhocLease(t *testing.T, q *store.Queries, minute int) store.AdhocLease {
	t.Helper()
	ctx := context.Background()
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "slot", err)
	l, err := q.InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: w.ID, Holder: "alice",
		Spec: []byte(`{"image":"i"}`), RequestedAt: at(minute)})
	must(t, "lease", err)
	return l
}

func leaseUpdate(l store.AdhocLease) store.UpdateAdhocLeaseParams {
	return store.UpdateAdhocLeaseParams{ID: l.ID, State: l.State, Detail: l.Detail, ExitCode: l.ExitCode, StartedAt: l.StartedAt,
		LastReportAt: l.LastReportAt, EndingSince: l.EndingSince, EndedAt: l.EndedAt}
}

func leaseIDs(rows []store.AdhocLease) (out []uuid.UUID) {
	for _, l := range rows {
		out = append(out, l.ID)
	}
	return out
}

func TestAdhocLeaseQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	l := adhocLease(t, q, 1)
	if l.State != "QUEUED" || l.Holder != "alice" || string(l.Spec) == "" || l.Claimant != nil || !l.RequestedAt.Equal(at(1)) {
		t.Fatalf("inserted %+v", l)
	}
	_, err := q.InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: l.WorkspaceID, Holder: "alice",
		Spec: []byte(`{}`), RequestedAt: at(1)})
	refused(t, "a second live lease", err, "23505", "uq_adhoc_lease_live")
	if _, err := q.GetAdhocLease(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown lease: %v", err)
	}

	claim := store.ClaimAdhocLeaseParams{ID: l.ID, Claimant: "cli", Host: "laptop", At: at(2)}
	l, err = q.ClaimAdhocLease(ctx, claim)
	if err != nil || l.State != "GRANTED" || *l.Claimant != "cli" || *l.Host != "laptop" || !l.GrantedAt.Equal(at(2)) || !l.LastReportAt.Equal(at(2)) {
		t.Fatalf("claimed %+v %v", l, err)
	}
	l.State, l.StartedAt = "RUNNING", ptr(at(3))
	l, err = q.UpdateAdhocLease(ctx, leaseUpdate(l))
	if err != nil || l.State != "RUNNING" || !l.StartedAt.Equal(at(3)) || l.Spec == nil {
		t.Fatalf("running %+v %v", l, err)
	}
	claim.Host, claim.At = "desktop", at(4)
	l, err = q.ClaimAdhocLease(ctx, claim)
	if err != nil || l.State != "RUNNING" || *l.Host != "desktop" || !l.GrantedAt.Equal(at(2)) || !l.LastReportAt.Equal(at(4)) {
		t.Fatalf("claimed again %+v %v", l, err)
	}

	// Only a claimed lease can be without a report; one that waits is not.
	queued := adhocLease(t, q, 2)
	for minute, want := range map[int][]uuid.UUID{3: nil, 4: {l.ID}} {
		if got, err := q.ListUnreportedAdhocLeases(ctx, at(minute)); err != nil || !slices.Equal(got, want) {
			t.Errorf("unreported since %d: %v %v", minute, got, err)
		}
	}

	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	defer tx.Rollback(ctx)
	if _, err := q.WithTx(tx).LockAdhocLease(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "select 1 from adhoc_lease where id = $1 for update nowait", l.ID); err == nil {
		t.Fatal("LockAdhocLease took no lock")
	}
	must(t, "rollback", tx.Rollback(ctx))

	// The spec goes with the end. A lease a workspace still names stays in the list and in the table.
	must(t, "name it", errOf(pool.Exec(ctx, "update workspace set lease_id = $1 where id = $2", l.ID, l.WorkspaceID)))
	l.State, l.EndedAt, l.Detail, l.ExitCode, l.EndingSince = "ENDED", ptr(at(5)), ptr("done"), ptr(int32(3)), ptr(at(4))
	must(t, "end", errOf(q.UpdateAdhocLease(ctx, leaseUpdate(l))))
	l, err = q.GetAdhocLease(ctx, l.ID)
	if err != nil || l.Spec != nil || *l.Detail != "done" || *l.ExitCode != 3 || !l.EndedAt.Equal(at(5)) || !l.EndingSince.Equal(at(4)) {
		t.Fatalf("ended %+v %v", l, err)
	}
	list := func(want ...uuid.UUID) {
		t.Helper()
		if rows, err := q.ListAdhocLeases(ctx); err != nil || !slices.Equal(leaseIDs(rows), want) {
			t.Fatalf("list %v %v, want %v", leaseIDs(rows), err, want)
		}
	}
	prune := func(minute int, want int64) {
		t.Helper()
		if n, err := q.DeleteEndedAdhocLeases(ctx, at(minute)); err != nil || n != want {
			t.Fatalf("pruned %d %v, want %d", n, err, want)
		}
	}
	list(l.ID, queued.ID)
	prune(6, 0)
	must(t, "forget it", errOf(pool.Exec(ctx, "update workspace set lease_id = null where id = $1", l.WorkspaceID)))
	list(queued.ID)
	prune(6, 0) // its leader may still remove the workspace, and then the machine asks by this lease
	removed := func(want ...uuid.UUID) {
		t.Helper()
		rows, err := q.ListRemovedAdhocLeases(ctx, store.ListRemovedAdhocLeasesParams{Ids: []uuid.UUID{l.ID, queued.ID}, Holder: "alice", Claimant: "cli"})
		if err != nil || len(rows) != len(want) || len(rows) == 1 && rows[0].ID != want[0] {
			t.Fatalf("removed %v %v, want %v", rows, err, want)
		}
	}
	must(t, "remove it", errOf(pool.Exec(ctx, "update workspace set status = 'ABANDONED', removed_by_leader_at = now() where id = $1", l.WorkspaceID)))
	removed(l.ID)
	prune(6, 0)
	must(t, "end it otherwise", errOf(pool.Exec(ctx, "update workspace set removed_by_leader_at = null where id = $1", l.WorkspaceID)))
	removed()
	prune(5, 0)
	prune(6, 1)
	list(queued.ID)
}

func TestAdhocLeaseChecks(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	l := adhocLease(t, store.New(pool), 1)
	for set, constraint := range map[string]string{
		"state = 'LOST', claimant = 'x', host = 'h', granted_at = now(), last_report_at = now()": "ck_adhoc_lease_state",
		"holder = ''":                       "ck_adhoc_lease_holder",
		"claimant = 'x'":                    "ck_adhoc_lease_claim",
		"state = 'ENDED', ended_at = now()": "ck_adhoc_lease_spec",
		"spec = null":                       "ck_adhoc_lease_spec",
		"state = 'ENDED', spec = null":      "ck_adhoc_lease_ended",
	} {
		_, err := pool.Exec(ctx, "update adhoc_lease set "+set+" where id = $1", l.ID)
		refused(t, set, err, "23514", constraint)
	}
}
