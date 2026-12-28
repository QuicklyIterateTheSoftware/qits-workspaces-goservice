package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// fullUpdate is the update that writes w back as it is.
func fullUpdate(w store.Workspace) store.UpdateWorkspaceParams { return w.UpdateParams() }

func ids(ws []store.Workspace) []int64 {
	out := make([]int64, len(ws))
	for i, w := range ws {
		out[i] = w.ID
	}
	return out
}

func sameIDs(t *testing.T, what string, got []int64, want ...int64) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
}

// A slot is ACTIVE and STOPPED, named after its own id, and read back by every finder.
func TestWorkspaceQueriesReadWhatTheyWrite(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	cause := uuid.New()
	a, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1", CausationID: &cause})
	must(t, "insert a", err)
	if a.WorkspaceID != fmt.Sprintf("ws-%d", a.ID) || a.Status != apigen.WorkspaceStatusActive.String() ||
		a.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || a.CausationID == nil || *a.CausationID != cause ||
		a.CreatedAt.IsZero() || a.ResolvedAt != nil {
		t.Fatalf("a new slot: %+v", a)
	}
	b, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert b", err)
	c, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r2"})
	must(t, "insert c", err)
	if b.ID <= a.ID || c.ID <= b.ID {
		t.Fatalf("ids do not grow: %d %d %d", a.ID, b.ID, c.ID)
	}

	// b resolves; a and c stay ACTIVE.
	b.Status = apigen.WorkspaceStatusAbandoned.String()
	b.ResolvedAt = ptr(at(5))
	b.Result = ptr("gone")
	b.Preamble = ptr("why")
	if n, err := q.UpdateWorkspace(ctx, fullUpdate(b)); err != nil || n != 1 {
		t.Fatalf("update: %d %v", n, err)
	}
	got, err := q.GetWorkspace(ctx, b.ID)
	must(t, "get", err)
	if got.Status != apigen.WorkspaceStatusAbandoned.String() || *got.Result != "gone" || *got.Preamble != "why" ||
		!got.ResolvedAt.Equal(at(5)) {
		t.Fatalf("after the update: %+v", got)
	}
	if _, err := q.FindActiveWorkspace(ctx, b.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a resolved row is found ACTIVE: %v", err)
	}
	if w, err := q.FindActiveWorkspace(ctx, a.ID); err != nil || w.ID != a.ID {
		t.Fatalf("find active: %v %v", w, err)
	}
	all, err := q.ListWorkspacesByIDs(ctx, []int64{c.ID, a.ID, b.ID, 999})
	must(t, "by ids", err)
	sameIDs(t, "by ids", ids(all), a.ID, b.ID, c.ID)
	active, err := q.ListActiveWorkspacesByIDs(ctx, []int64{a.ID, b.ID})
	must(t, "active by ids", err)
	sameIDs(t, "active by ids", ids(active), a.ID)
	byRepo, err := q.ListActiveWorkspacesByRepository(ctx, store.ListActiveWorkspacesByRepositoryParams{RepositoryID: "r1"})
	must(t, "active by repository", err)
	sameIDs(t, "active by repository", ids(byRepo), a.ID)
	if w, err := q.FindActiveWorkspaceByLabel(ctx, store.FindActiveWorkspaceByLabelParams{RepositoryID: "r1", WorkspaceID: a.WorkspaceID}); err != nil || w.ID != a.ID {
		t.Fatalf("by label: %v %v", w, err)
	}
	if _, err := q.FindActiveWorkspaceByLabel(ctx, store.FindActiveWorkspaceByLabelParams{RepositoryID: "r1", WorkspaceID: b.WorkspaceID}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a resolved label: %v", err)
	}
	slots, err := q.ListActiveSlots(ctx)
	must(t, "slots", err)
	sameIDs(t, "slots", ids(slots), a.ID, c.ID)
	history, err := q.ListWorkspacesByRepository(ctx, store.ListWorkspacesByRepositoryParams{RepositoryID: "r1"})
	must(t, "history", err)
	sameIDs(t, "history, newest first", ids(history), b.ID, a.ID)
}

// The lease writes: RecordLease and StopLeaseless change a row only on their condition, and the
// lease finders read it back.
func TestWorkspaceLeaseQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	lease, target := uuid.New(), uuid.New()
	record := store.RecordLeaseParams{ID: w.ID, LeaseID: lease, TargetID: &target,
		Detail: ptr("waiting"), QueuedAt: ptr(at(1)), TokenID: "tok-1"}

	if n, err := q.RecordLease(ctx, record); err != nil || n != 0 {
		t.Fatalf("a row with no token took a lease: %d %v", n, err)
	}
	w.CommissionedTokenID, w.CommissionedTokenSubject, w.CommissionedToken = ptr("tok-1"), ptr("tok-workspace-1"), ptr("secret")
	w.OomKills, w.OomScope = ptr(int64(3)), ptr("NODE")
	w.RecreateRequestedAt, w.RecreateRequestedBy = ptr(at(1)), ptr("desk")
	if _, err := q.UpdateWorkspace(ctx, fullUpdate(w)); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RecordLease(ctx, store.RecordLeaseParams{ID: w.ID, LeaseID: lease, TokenID: "tok-other"}); err != nil || n != 0 {
		t.Fatalf("a lease asked with another token was recorded: %d %v", n, err)
	}
	if n, err := q.RecordLease(ctx, record); err != nil || n != 1 {
		t.Fatalf("record: %d %v", n, err)
	}
	if n, err := q.RecordLease(ctx, record); err != nil || n != 0 {
		t.Fatalf("a second lease was recorded: %d %v", n, err)
	}
	got, err := q.FindWorkspaceByLease(ctx, lease)
	must(t, "by lease", err)
	if got.ID != w.ID || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || *got.RuntimeError != "waiting" ||
		*got.TargetID != target || !got.QueuedAt.Equal(at(1)) || got.OomKills != nil || got.OomScope != nil ||
		got.RecreateRequestedAt != nil || got.RecreateRequestedBy != nil {
		t.Fatalf("after the lease: %+v", got)
	}
	if n, err := q.CountWaitingForTarget(ctx); err != nil || n != 1 {
		t.Fatalf("waiting: %d %v", n, err)
	}
	tokens, err := q.LiveWorkspaceTokenIDs(ctx)
	if err != nil || len(tokens) != 1 || tokens[0] != "tok-1" {
		t.Fatalf("live tokens: %v %v", tokens, err)
	}
	withLease, err := q.ListWorkspacesWithLease(ctx)
	must(t, "with lease", err)
	sameIDs(t, "with lease", ids(withLease), w.ID)

	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	locked, err := q.WithTx(tx).LockWorkspaceByLease(ctx, lease)
	must(t, "lock by lease", err)
	if locked.ID != w.ID {
		t.Fatalf("locked %d", locked.ID)
	}
	must(t, "rollback", tx.Rollback(ctx))
	if _, err := q.FindWorkspaceByLease(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown lease: %v", err)
	}

	// The lease ends while the row reads RUNNING: a leaseless live row, which StopLeaseless stops.
	got.LeaseID, got.RuntimeStatus = nil, apigen.WorkspaceRuntimeStatusRunning.String()
	got.RecreateRequestedAt, got.RecreateRequestedBy = ptr(at(2)), ptr("desk")
	if _, err := q.UpdateWorkspace(ctx, fullUpdate(got)); err != nil {
		t.Fatal(err)
	}
	if asked, err := q.GetWorkspace(ctx, w.ID); err != nil || asked.RecreateRequestedAt == nil ||
		!asked.RecreateRequestedAt.Equal(at(2)) || asked.RecreateRequestedBy == nil || *asked.RecreateRequestedBy != "desk" {
		t.Fatalf("the request to recreate: %+v %v", asked, err)
	}
	tokens, err = q.LiveWorkspaceTokenIDs(ctx)
	if err != nil || len(tokens) != 1 {
		t.Fatalf("a RUNNING row with no lease still holds its token for a container: %v %v", tokens, err)
	}
	live, err := q.ListLeaselessLive(ctx)
	must(t, "leaseless live", err)
	sameIDs(t, "leaseless live", ids(live), w.ID)
	if n, err := q.StopLeaseless(ctx, store.StopLeaselessParams{ID: w.ID, Detail: ptr("gone")}); err != nil || n != 1 {
		t.Fatalf("stop: %d %v", n, err)
	}
	if n, err := q.StopLeaseless(ctx, store.StopLeaselessParams{ID: w.ID, Detail: ptr("again")}); err != nil || n != 0 {
		t.Fatalf("a second stop: %d %v", n, err)
	}
	got, _ = q.GetWorkspace(ctx, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || *got.RuntimeError != "gone" || got.QueuedAt != nil ||
		got.RecreateRequestedAt != nil || got.RecreateRequestedBy != nil {
		t.Fatalf("after the stop: %+v", got)
	}
	if tokens, err := q.LiveWorkspaceTokenIDs(ctx); err != nil || len(tokens) != 0 {
		t.Fatalf("a STOPPED row with no lease holds no token for a container: %v %v", tokens, err)
	}

	// SetWorkspaceRuntimeError updates ACTIVE STOPPED/FAILED rows and leaves RUNNING/ABANDONED rows alone.
	if n, err := q.SetWorkspaceRuntimeError(ctx, store.SetWorkspaceRuntimeErrorParams{ID: w.ID, RuntimeError: "leftover work"}); err != nil || n != 1 {
		t.Fatalf("set runtime error on STOPPED: %d %v", n, err)
	}
	if got, _ = q.GetWorkspace(ctx, w.ID); got.RuntimeError == nil || *got.RuntimeError != "leftover work" {
		t.Fatalf("runtime error not persisted: %+v", got)
	}
	got.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	if _, err := q.UpdateWorkspace(ctx, fullUpdate(got)); err != nil {
		t.Fatal(err)
	}
	if n, err := q.SetWorkspaceRuntimeError(ctx, store.SetWorkspaceRuntimeErrorParams{ID: w.ID, RuntimeError: "ignored"}); err != nil || n != 0 {
		t.Fatalf("set runtime error on RUNNING should affect 0 rows: %d %v", n, err)
	}
}

// The timeline reads back in time order, and goes with a deleted workspace.
func TestWorkspaceEvents(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	second, err := q.InsertWorkspaceEvent(ctx, store.InsertWorkspaceEventParams{
		WorkspaceID: w.ID, Type: apigen.WorkspaceEventTypeAbandoned.String(), Note: ptr("bye"), At: at(2)})
	must(t, "second", err)
	first, err := q.InsertWorkspaceEvent(ctx, store.InsertWorkspaceEventParams{
		WorkspaceID: w.ID, Type: apigen.WorkspaceEventTypeCreated.String(), At: at(1)})
	must(t, "first", err)
	events, err := q.ListWorkspaceEvents(ctx, w.ID)
	if err != nil || len(events) != 2 || events[0].ID != first.ID || events[1].ID != second.ID ||
		*events[1].Note != "bye" {
		t.Fatalf("events: %+v %v", events, err)
	}
	_, err = q.InsertWorkspaceEvent(ctx, store.InsertWorkspaceEventParams{WorkspaceID: w.ID, Type: "MOVED", At: at(3)})
	refused(t, "an unknown type", err, checkViolation, "ck_workspace_event_type")
	_, err = q.InsertWorkspaceEvent(ctx, store.InsertWorkspaceEventParams{WorkspaceID: w.ID + 1000, Type: apigen.WorkspaceEventTypeCreated.String(), At: at(3)})
	refused(t, "a missing workspace", err, fkViolation, "fk_workspace_event_workspace")
	if _, err := pool.Exec(ctx, "delete from workspace where id = $1", w.ID); err != nil {
		t.Fatal(err)
	}
	if events, err := q.ListWorkspaceEvents(ctx, w.ID); err != nil || len(events) != 0 {
		t.Fatalf("the events outlived their workspace: %v %v", events, err)
	}
}

// The workspace checks refuse what the Java ones refuse.
func TestWorkspaceChecks(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	bad := w
	bad.Status = "DELETED"
	_, err = q.UpdateWorkspace(ctx, fullUpdate(bad))
	refused(t, "an unknown status", err, checkViolation, "ck_workspace_status")
	bad = w
	bad.RuntimeStatus = apigen.WorkspaceRuntimeStatusUnavailable.String()
	_, err = q.UpdateWorkspace(ctx, fullUpdate(bad))
	refused(t, "UNAVAILABLE is never stored", err, checkViolation, "ck_workspace_runtime_status")
}
