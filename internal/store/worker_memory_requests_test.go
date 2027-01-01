package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestWorkerMemoryRequestQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))

	agentID := uuid.New()
	a, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID:           agentID,
		RepositoryID: "repo-1",
		Harness:      "CLAUDE",
		CreatedAt:    at(1),
	})
	must(t, "insert worker agent", err)
	initialMb := int32(10240)
	_, err = q.InsertWorker(ctx, store.InsertWorkerParams{
		AgentID:         agentID,
		CreatedAt:       at(1),
		CreatedBy:       "qits-projects",
		InitialMemoryMb: &initialMb,
	})
	must(t, "insert worker", err)

	// GetWorkerByName finds the worker case-insensitively.
	foundW, err := q.GetWorkerByName(ctx, *a.AgentName)
	must(t, "get worker by name", err)
	if foundW.AgentID != agentID {
		t.Fatalf("GetWorkerByName = %v, want %v", foundW.AgentID, agentID)
	}

	// Insert PENDING request and check unique partial index prevents duplicate PENDING for same item.
	req1ID := uuid.New()
	r1, err := q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              req1ID,
		AgentID:         agentID,
		ItemQualifiedID: "qits-5869",
		ItemEntityID:    "ent-1",
		AskedMb:         12288,
		RequestedMb:     10240,
		Reason:          "full suite",
		CreatedAt:       at(2),
	})
	must(t, "insert req1", err)
	if r1.State != "PENDING" {
		t.Fatalf("state = %s, want PENDING", r1.State)
	}

	if _, err := q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              uuid.New(),
		AgentID:         agentID,
		ItemQualifiedID: "qits-5869",
		ItemEntityID:    "ent-1",
		AskedMb:         8192,
		RequestedMb:     8192,
		Reason:          "dup",
		CreatedAt:       at(3),
	}); err == nil {
		t.Fatal("expected unique violation for duplicate pending request")
	}

	pend, err := q.FindPendingWorkerMemoryRequestByAgentAndItem(ctx, store.FindPendingWorkerMemoryRequestByAgentAndItemParams{
		AgentID:         agentID,
		ItemEntityID:    "ent-1",
		ItemQualifiedID: "qits-5869",
	})
	must(t, "find pending", err)
	if pend.ID != req1ID {
		t.Fatalf("FindPending = %v, want %v", pend.ID, req1ID)
	}

	// Grant req1 with 8192 MiB.
	granted := int32(8192)
	by := "desk"
	decAt := at(4)
	r1, err = q.GrantWorkerMemoryRequest(ctx, store.GrantWorkerMemoryRequestParams{
		ID:        req1ID,
		GrantedMb: &granted,
		DecidedBy: &by,
		DecidedAt: &decAt,
	})
	must(t, "grant req1", err)
	if r1.State != "GRANTED" || *r1.GrantedMb != 8192 {
		t.Fatalf("granted req1 = %+v", r1)
	}

	maxMb, err := q.MaxGrantedMemoryMbByAgent(ctx, agentID)
	must(t, "max granted", err)
	if maxMb != 8192 {
		t.Fatalf("MaxGrantedMemoryMbByAgent = %d, want 8192", maxMb)
	}

	// Link workspace and verify ListUnappliedWorkerMemoryRequestsByWorkspace finds unapplied grants
	// both before and after waiting_for_room is set, then verify idempotent SQL guards (qits-6148).
	ws, err := q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: "repo-1"})
	must(t, "insert slot", err)
	_, err = q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &ws.ID, AgentID: agentID})
	must(t, "set worker workspace", err)

	unapplied, err := q.ListUnappliedWorkerMemoryRequestsByWorkspace(ctx, ws.ID)
	must(t, "list unapplied (waiting=false)", err)
	if len(unapplied) != 1 || unapplied[0].ID != req1ID {
		t.Fatalf("unapplied (waiting=false) = %+v, want [req1]", unapplied)
	}

	notifAt := at(5)
	r1, err = q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
		ID:         req1ID,
		NotifiedAt: &notifAt,
	})
	must(t, "mark waiting", err)
	if !r1.WaitingForRoom || r1.RoomNotifiedAt == nil {
		t.Fatalf("waiting req1 = %+v", r1)
	}
	unapplied, err = q.ListUnappliedWorkerMemoryRequestsByWorkspace(ctx, ws.ID)
	must(t, "list unapplied (waiting=true)", err)
	if len(unapplied) != 1 || unapplied[0].ID != req1ID {
		t.Fatalf("unapplied (waiting=true) = %+v, want [req1]", unapplied)
	}
	appAt := at(6)
	r1, err = q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
		ID:        req1ID,
		AppliedAt: &appAt,
	})
	must(t, "mark applied", err)
	if r1.WaitingForRoom || r1.AppliedAt == nil {
		t.Fatalf("applied req1 = %+v", r1)
	}

	// Second MarkWorkerMemoryRequestApplied or MarkWorkerMemoryRequestWaitingForRoom on an already-applied grant returns pgx.ErrNoRows.
	if _, err := q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
		ID:        req1ID,
		AppliedAt: &appAt,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second MarkWorkerMemoryRequestApplied err = %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
		ID:         req1ID,
		NotifiedAt: &notifAt,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("MarkWorkerMemoryRequestWaitingForRoom after applied err = %v, want pgx.ErrNoRows", err)
	}
	// Applied grant is no longer returned by ListUnappliedWorkerMemoryRequestsByWorkspace.
	unapplied, err = q.ListUnappliedWorkerMemoryRequestsByWorkspace(ctx, ws.ID)
	must(t, "list unapplied after applied", err)
	if len(unapplied) != 0 {
		t.Fatalf("unapplied after applied = %+v, want empty", unapplied)
	}

	// Second request for same item can be inserted now that req1 is GRANTED, and granting supersedes req1.
	req2ID := uuid.New()
	_, err = q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              req2ID,
		AgentID:         agentID,
		ItemQualifiedID: "qits-5869",
		ItemEntityID:    "ent-1",
		AskedMb:         10240,
		RequestedMb:     10240,
		Reason:          "bigger",
		CreatedAt:       at(7),
	})
	must(t, "insert req2", err)
	supAt := at(8)
	n, err := q.SupersedeGrantedWorkerMemoryRequests(ctx, store.SupersedeGrantedWorkerMemoryRequestsParams{
		AgentID:         agentID,
		ExcludeID:       req2ID,
		ItemEntityID:    "ent-1",
		ItemQualifiedID: "qits-5869",
		EndedAt:         &supAt,
	})
	must(t, "supersede", err)
	if n != 1 {
		t.Fatalf("superseded = %d, want 1", n)
	}
	g2 := int32(10240)
	_, err = q.GrantWorkerMemoryRequest(ctx, store.GrantWorkerMemoryRequestParams{
		ID:        req2ID,
		GrantedMb: &g2,
		DecidedBy: &by,
		DecidedAt: &supAt,
	})
	must(t, "grant req2", err)

	// ListWorkerMemoryRequests default (PENDING/GRANTED) vs include_all.
	activeList, err := q.ListWorkerMemoryRequests(ctx, store.ListWorkerMemoryRequestsParams{
		AgentID:    &agentID,
		IncludeAll: false,
	})
	must(t, "list active", err)
	if len(activeList) != 1 || activeList[0].ID != req2ID {
		t.Fatalf("activeList = %+v, want [req2]", activeList)
	}
	allList, err := q.ListWorkerMemoryRequests(ctx, store.ListWorkerMemoryRequestsParams{
		AgentID:    &agentID,
		IncludeAll: true,
	})
	must(t, "list all", err)
	if len(allList) != 2 {
		t.Fatalf("allList = %d, want 2", len(allList))
	}

	// Refuse a third request.
	req3ID := uuid.New()
	_, err = q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              req3ID,
		AgentID:         agentID,
		ItemQualifiedID: "qits-9999",
		ItemEntityID:    "ent-2",
		AskedMb:         8192,
		RequestedMb:     8192,
		Reason:          "test",
		CreatedAt:       at(9),
	})
	must(t, "insert req3", err)
	refReason := "use flock"
	refAt := at(10)
	r3, err := q.RefuseWorkerMemoryRequest(ctx, store.RefuseWorkerMemoryRequestParams{
		ID:             req3ID,
		DecidedBy:      &by,
		DecidedAt:      &refAt,
		DecisionReason: &refReason,
	})
	must(t, "refuse req3", err)
	if r3.State != "REFUSED" || *r3.DecisionReason != refReason {
		t.Fatalf("refused r3 = %+v", r3)
	}

	// Release req2 by item.
	relAt := at(11)
	relReason := "returned by worker"
	n, err = q.ReleaseWorkerMemoryRequestsByAgentAndItem(ctx, store.ReleaseWorkerMemoryRequestsByAgentAndItemParams{
		AgentID:         agentID,
		ItemEntityID:    "ent-1",
		ItemQualifiedID: "qits-5869",
		EndedAt:         &relAt,
		EndedReason:     &relReason,
	})
	must(t, "release by item", err)
	if n != 1 {
		t.Fatalf("released = %d, want 1", n)
	}
	maxMb, err = q.MaxGrantedMemoryMbByAgent(ctx, agentID)
	must(t, "max granted after release", err)
	if maxMb != 0 {
		t.Fatalf("MaxGrantedMemoryMbByAgent after release = %d, want 0", maxMb)
	}

	// Released/ended grants cannot be marked applied or waiting for room, and are excluded from ListUnappliedWorkerMemoryRequestsByWorkspace.
	if _, err := q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
		ID:        req2ID,
		AppliedAt: &relAt,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("MarkWorkerMemoryRequestApplied on RELEASED err = %v, want pgx.ErrNoRows", err)
	}
	if _, err := q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
		ID:         req2ID,
		NotifiedAt: &relAt,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("MarkWorkerMemoryRequestWaitingForRoom on RELEASED err = %v, want pgx.ErrNoRows", err)
	}
	unapplied, err = q.ListUnappliedWorkerMemoryRequestsByWorkspace(ctx, ws.ID)
	must(t, "list unapplied after release", err)
	if len(unapplied) != 0 {
		t.Fatalf("unapplied after release = %+v, want empty", unapplied)
	}
}
