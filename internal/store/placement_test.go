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

// A row's container at nodes-control (qits-5341): its id is claimed once, recorded only with the
// start's token, and the lease queries leave such a row alone.
func TestWorkspaceContainerQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	if w.Home != nil || w.ContainerID != nil {
		t.Fatalf("a new slot has a placement: %+v", w)
	}
	id := uuid.New()
	n, err := q.ClaimContainerID(ctx, store.ClaimContainerIDParams{ID: w.ID, ContainerID: id})
	if err != nil || n != 1 {
		t.Fatalf("claim: %d %v", n, err)
	}
	if n, err := q.ClaimContainerID(ctx, store.ClaimContainerIDParams{ID: w.ID, ContainerID: uuid.New()}); err != nil || n != 0 {
		t.Fatalf("a second claim took: %d %v", n, err)
	}
	token := "tok-1"
	w, err = q.GetWorkspace(ctx, w.ID)
	must(t, "get", err)
	w.CommissionedTokenID = &token
	_, err = q.UpdateWorkspace(ctx, fullUpdate(w))
	must(t, "token", err)
	if n, err := q.RecordContainer(ctx, store.RecordContainerParams{ID: w.ID, ContainerID: id, Node: "lab", Generation: 1, TokenID: "other"}); err != nil || n != 0 {
		t.Fatalf("another start's token recorded: %d %v", n, err)
	}
	if n, err := q.RecordContainer(ctx, store.RecordContainerParams{ID: w.ID, ContainerID: uuid.New(), Node: "lab", Generation: 1, TokenID: token}); err != nil || n != 0 {
		t.Fatalf("another container recorded: %d %v", n, err)
	}
	if n, err := q.RecordContainer(ctx, store.RecordContainerParams{ID: w.ID, ContainerID: id, Node: "lab", Generation: 2, TokenID: token}); err != nil || n != 1 {
		t.Fatalf("record: %d %v", n, err)
	}
	got, err := q.LockWorkspaceByContainer(ctx, id)
	must(t, "by container", err)
	if got.ID != w.ID || deref(got.Home) != "nodes" || deref(got.Node) != "lab" || got.ContainerGeneration == nil || *got.ContainerGeneration != 2 ||
		got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("recorded: %+v", got)
	}
	// Its daemon connected (qits-5492): a row read before does not take that back, the next start does.
	if n, err := q.RecordDaemonConnected(ctx, w.ID); err != nil || n != 1 || got.DaemonConnectedAt != nil {
		t.Fatalf("connected: %d %v, before %v", n, err, got.DaemonConnectedAt)
	}
	_, err = q.UpdateWorkspace(ctx, fullUpdate(got))
	must(t, "update", err)
	if after, err := q.GetWorkspace(ctx, w.ID); err != nil || after.DaemonConnectedAt == nil {
		t.Fatalf("the connection was taken back: %v", err)
	}
	if n, err := q.RecordContainer(ctx, store.RecordContainerParams{ID: w.ID, ContainerID: id, Node: "lab", Generation: 2, TokenID: token}); err != nil || n != 1 {
		t.Fatalf("record again: %d %v", n, err)
	}
	if after, err := q.GetWorkspace(ctx, w.ID); err != nil || after.DaemonConnectedAt != nil {
		t.Fatalf("the new start has the old connection: %v", err)
	}
	with, err := q.ListWorkspacesWithContainer(ctx)
	must(t, "with container", err)
	sameIDs(t, "with a container", ids(with), w.ID)
	leaseless, err := q.ListLeaselessLive(ctx)
	must(t, "leaseless", err)
	sameIDs(t, "lease-less live", ids(leaseless))
	if n, err := q.StopLeaseless(ctx, store.StopLeaselessParams{ID: w.ID}); err != nil || n != 0 {
		t.Fatalf("a row on nodes was stopped as lease-less: %d %v", n, err)
	}
	if n, err := q.RecordLease(ctx, store.RecordLeaseParams{ID: w.ID, LeaseID: uuid.New(), TokenID: token}); err != nil || n != 0 {
		t.Fatalf("a row with a container took a lease: %d %v", n, err)
	}
	// Even once the container is gone, a non-adhoc row never takes a lease; only an ad-hoc row does.
	got.ContainerID, got.Node, got.ContainerGeneration = nil, nil, nil
	got.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
	_, err = q.UpdateWorkspace(ctx, fullUpdate(got))
	must(t, "clear", err)
	if n, err := q.RecordDaemonConnected(ctx, w.ID); err != nil || n != 0 {
		t.Fatalf("a row that is not PROVISIONING took a connection: %d %v", n, err)
	}
	if n, err := q.RecordLease(ctx, store.RecordLeaseParams{ID: w.ID, LeaseID: uuid.New(), TokenID: token}); err != nil || n != 0 {
		t.Fatalf("a non-adhoc row took a lease: %d %v", n, err)
	}
	adhoc, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "leader-1"})
	must(t, "insert adhoc", err)
	adhoc.CommissionedTokenID = &token
	_, err = q.UpdateWorkspace(ctx, fullUpdate(adhoc))
	must(t, "adhoc token", err)
	if n, err := q.RecordLease(ctx, store.RecordLeaseParams{ID: adhoc.ID, LeaseID: uuid.New(), TokenID: token}); err != nil || n != 1 {
		t.Fatalf("adhoc lease: %d %v", n, err)
	}
	got, err = q.GetWorkspace(ctx, adhoc.ID)
	must(t, "get adhoc", err)
	if deref(got.Home) != "lease" {
		t.Fatalf("an ad-hoc row with a lease is placed on %v", got.Home)
	}
	if _, err := pool.Exec(ctx, "update workspace set placement = 'moon' where id = $1", w.ID); err == nil {
		t.Fatal("a placement that is none was taken")
	}
}

// The list of placement nodes is replaced whole, in its order.
func TestPlacementNodeQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	list, err := q.ListPlacementNodes(ctx)
	if err != nil || len(list) != 0 {
		t.Fatalf("a new list: %v %v", list, err)
	}
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	by := "alice"
	must(t, "insert b", q.InsertPlacementNode(ctx, store.InsertPlacementNodeParams{Name: "b", Position: 2, AddedAt: at}))
	must(t, "insert a", q.InsertPlacementNode(ctx, store.InsertPlacementNodeParams{Name: "a", Position: 1, AddedAt: at, AddedBy: &by}))
	if err := q.InsertPlacementNode(ctx, store.InsertPlacementNodeParams{Name: "c", Position: 1, AddedAt: at}); err == nil {
		t.Fatal("two nodes took one place")
	}
	list, err = q.ListPlacementNodes(ctx)
	must(t, "list", err)
	if len(list) != 2 || list[0].Name != "a" || deref(list[0].AddedBy) != by || !list[0].AddedAt.Equal(at) || list[1].Name != "b" || list[1].AddedBy != nil {
		t.Fatalf("list: %+v", list)
	}
	must(t, "delete", q.DeletePlacementNodes(ctx))
	if list, err := q.ListPlacementNodes(ctx); err != nil || len(list) != 0 {
		t.Fatalf("after the delete: %v %v", list, err)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
