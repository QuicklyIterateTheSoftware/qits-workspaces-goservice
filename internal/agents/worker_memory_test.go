package agents_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestWorkerMemoryCapturesPerWorkerAndExposesFields(t *testing.T) {
	e := newWorkers(t)
	e.svc.WorkerMemoryMb = 10240

	w, err := e.svc.CreateWorker(context.Background(), "go", "", "qits-projects", 1, apigen.AgentHarnessClaude, 15)
	if err != nil {
		t.Fatal(err)
	}
	e.idle()
	if w.InitialMemoryMb == nil || *w.InitialMemoryMb != 10240 {
		t.Fatalf("InitialMemoryMb = %v, want 10240", w.InitialMemoryMb)
	}
	row, err := e.q.GetWorker(context.Background(), uuid.MustParse(w.ID))
	if err != nil {
		t.Fatal(err)
	}
	if row.InitialPerWorker == nil || *row.InitialPerWorker != 15 {
		t.Fatalf("InitialPerWorker = %v, want 15", row.InitialPerWorker)
	}

	// Simulate workspace memory & OOM fields persisted on the workspace row.
	slot := *e.row(w.ID).WorkspaceID
	oomAt := time.Date(2026, 12, 29, 12, 30, 0, 0, time.UTC)
	if _, err := e.svc.DB.Exec(context.Background(), `
		update workspace
		set container_memory_mb = 6144, container_memory_target_mb = 5120,
		    oom_kills = 2, last_oom_memory_mb = 4096, last_oom_at = $2
		where id = $1`, slot, oomAt); err != nil {
		t.Fatal(err)
	}

	view := e.worker(w.ID)
	if view.MemoryMb == nil || *view.MemoryMb != 6144 {
		t.Fatalf("MemoryMb = %v, want 6144", view.MemoryMb)
	}
	if view.MemoryTargetMb == nil || *view.MemoryTargetMb != 5120 {
		t.Fatalf("MemoryTargetMb = %v, want 5120", view.MemoryTargetMb)
	}
	if view.OomKills == nil || *view.OomKills != 2 {
		t.Fatalf("OomKills = %v, want 2", view.OomKills)
	}
	if view.LastOomMemoryMb == nil || *view.LastOomMemoryMb != 4096 {
		t.Fatalf("LastOomMemoryMb = %v, want 4096", view.LastOomMemoryMb)
	}
	if view.LastOomAt == nil || !view.LastOomAt.Equal(oomAt) {
		t.Fatalf("LastOomAt = %v, want %v", view.LastOomAt, oomAt)
	}
}

func TestStandingClaimTracksEntityStatusAcrossTransitions(t *testing.T) {
	e := newWorkers(t)
	w, _ := e.atWork()
	agentID := uuid.MustParse(w.ID)
	itemID := uuid.NewString()
	now := e.clock()

	// Assign a TICKET in IMPLEMENTING.
	if err := e.svc.OnStandingEntityAssigned(context.Background(), "ev-1", agents.EntityAssignedEvent{
		EntityID:     itemID,
		ProjectID:    projectID,
		ProjectSlug:  "qits",
		QualifiedID:  "qits-999",
		Archetype:    "TICKET",
		Title:        "Test ticket",
		Status:       "IMPLEMENTING",
		Assignee:     ptr(w.Name),
		AssigneeType: ptr("AGENT"),
		AssigneeID:   ptr(w.ID),
		AssignedAt:   &now,
	}, now); err != nil {
		t.Fatal(err)
	}

	openCount, err := e.q.CountOpenWorkItemsByAgent(context.Background(), agentID)
	if err != nil || openCount != 1 {
		t.Fatalf("openCount after assign = %d (%v), want 1", openCount, err)
	}

	// Transition to VERIFIED: claim stays open for git-refs, but entity_status becomes VERIFIED so openCount drops to 0.
	t2 := now.Add(time.Minute)
	if err := e.svc.OnStandingEntityTransitioned(context.Background(), "ev-2", agents.EntityTransitionedEvent{
		TransitionedAt: &t2,
		Entities: []agents.EntityTransitionedEntity{{
			EntityID:     itemID,
			QualifiedID:  "qits-999",
			Status:       "VERIFIED",
			StatusBefore: ptr("IMPLEMENTING"),
		}},
	}, t2); err != nil {
		t.Fatal(err)
	}

	claims, err := e.q.ListOpenStandingClaimsByAgent(context.Background(), agentID)
	if err != nil || len(claims) != 1 {
		t.Fatalf("open claims = %d (%v), want 1 (VERIFIED keeps git-ref claim open)", len(claims), err)
	}
	if claims[0].EntityStatus == nil || *claims[0].EntityStatus != "VERIFIED" {
		t.Fatalf("EntityStatus = %v, want VERIFIED", claims[0].EntityStatus)
	}
	openCount, err = e.q.CountOpenWorkItemsByAgent(context.Background(), agentID)
	if err != nil || openCount != 0 {
		t.Fatalf("openCount after VERIFIED = %d (%v), want 0", openCount, err)
	}
	_ = store.StandingAgentClaim{}
}

func TestWorkerMemoryRequestLifecycleAndAutoExpiry(t *testing.T) {
	e := newWorkers(t)
	e.svc.WorkerMemoryMb = 10240
	w, _ := e.atWork()
	agentID := uuid.MustParse(w.ID)
	subject := "worker-tok-subject"
	if _, err := e.svc.DB.Exec(context.Background(),
		`update agent_worktree set commissioned_token_subject = $1 where id = $2`, subject, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DB.Exec(context.Background(),
		`update worker set initial_memory_mb = 6144 where agent_id = $1`, agentID); err != nil {
		t.Fatal(err)
	}

	// Non-worker caller is refused 403 NOT_A_WORKER.
	if _, err := e.svc.RequestWorkerMemory(context.Background(), "unknown-subject", 4, "qits-5869", "need ram"); err == nil {
		t.Fatal("expected refusal for non-worker")
	} else if ref, ok := lifecycle.AsRefusal(err); !ok || ref.Status != 403 || ref.Code != agents.CodeNotAWorker {
		t.Fatalf("non-worker err = %v, want 403 NOT_A_WORKER", err)
	}

	// Unheld item is refused 409 ITEM_NOT_HELD.
	if _, err := e.svc.RequestWorkerMemory(context.Background(), subject, 4, "qits-5869", "need ram"); err == nil {
		t.Fatal("expected refusal for unheld item")
	} else if ref, ok := lifecycle.AsRefusal(err); !ok || ref.Status != 409 || ref.Code != agents.CodeItemNotHeld {
		t.Fatalf("unheld err = %v, want 409 ITEM_NOT_HELD", err)
	}

	// Assign an open ticket to the worker.
	now := e.clock()
	itemID := uuid.NewString()
	if err := e.svc.OnStandingEntityAssigned(context.Background(), "ev-assign-1", agents.EntityAssignedEvent{
		EntityID:     itemID,
		ProjectID:    projectID,
		ProjectSlug:  "qits",
		QualifiedID:  "qits-5869",
		Archetype:    "TICKET",
		Title:        "Memory request",
		Status:       "IMPLEMENTING",
		Assignee:     ptr(w.Name),
		AssigneeType: ptr("AGENT"),
		AssigneeID:   ptr(w.ID),
		AssignedAt:   &now,
	}, now); err != nil {
		t.Fatal(err)
	}

	// Request 10 GB when initial_memory_mb is 6144 (6 GB) -> cut to 6144, cappedToInitial=true, publishes WorkerMemoryRequested.
	e.bus.Take()
	res, err := e.svc.RequestWorkerMemory(context.Background(), subject, 10, "qits-5869", "full integration suite")
	if err != nil {
		t.Fatal(err)
	}
	if !res.CappedToInitial || res.Request.AskedMb != 10240 || res.Request.RequestedMb != 6144 || res.InitialMemoryMb != 6144 {
		t.Fatalf("capped request = %+v", res)
	}
	if !strings.Contains(res.Message, "cut") {
		t.Fatalf("message should state cut: %q", res.Message)
	}
	events := e.bus.Take()
	foundEvent := false
	for _, ev := range events {
		if ev.Name == agents.EventWorkerMemoryRequested {
			foundEvent = true
		}
	}
	if !foundEvent {
		t.Fatalf("expected WorkerMemoryRequested event, got %+v", events)
	}

	// Duplicate pending request is refused 409 MEMORY_REQUEST_PENDING with existing id.
	if _, err := e.svc.RequestWorkerMemory(context.Background(), subject, 5, "qits-5869", "again"); err == nil {
		t.Fatal("expected duplicate pending refusal")
	} else if ref, ok := lifecycle.AsRefusal(err); !ok || ref.Status != 409 || ref.Code != agents.CodeMemoryRequestPending || !strings.Contains(ref.Message, res.Request.ID) {
		t.Fatalf("dup err = %v, want 409 MEMORY_REQUEST_PENDING with %s", err, res.Request.ID)
	}

	// Desk attempting to grant > initial_memory_mb (7 GB > 6 GB) is refused 400 EXCEEDS_INITIAL_MEMORY.
	reqID := uuid.MustParse(res.Request.ID)
	seven := int32(7)
	if _, err := e.svc.GrantWorkerMemoryRequest(context.Background(), reqID, &seven, "", "desk"); err == nil {
		t.Fatal("expected EXCEEDS_INITIAL_MEMORY")
	} else if ref, ok := lifecycle.AsRefusal(err); !ok || ref.Status != 400 || ref.Code != agents.CodeExceedsInitialMemory {
		t.Fatalf("exceeds initial err = %v, want 400 EXCEEDS_INITIAL_MEMORY", err)
	}

	// Grant 5 GB -> succeeds, applied live, workerView exposes memoryGrantMb=5120 and memoryGrantItem="qits-5869".
	five := int32(5)
	grantRes, err := e.svc.GrantWorkerMemoryRequest(context.Background(), reqID, &five, "ok", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if !grantRes.Applied || grantRes.Request.State != apigen.WorkerMemoryRequestStateGranted || *grantRes.Request.GrantedMb != 5120 {
		t.Fatalf("grantRes = %+v", grantRes)
	}
	view := e.worker(w.ID)
	if view.MemoryGrantMb == nil || *view.MemoryGrantMb != 5120 || view.MemoryGrantItem == nil || *view.MemoryGrantItem != "qits-5869" {
		t.Fatalf("workerView grant = %v / %v, want 5120 / qits-5869", view.MemoryGrantMb, view.MemoryGrantItem)
	}

	// Status shows active grant and recent request.
	st, err := e.svc.GetWorkerMemoryStatus(context.Background(), subject, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if st.GrantMemoryMb != 5120 || len(st.ActiveGrants) != 1 || len(st.RecentRequests) != 1 {
		t.Fatalf("status = %+v", st)
	}

	// Transition item to VERIFIED -> auto-expires grant!
	t2 := now.Add(time.Minute)
	if err := e.svc.OnStandingEntityTransitioned(context.Background(), "ev-ver-1", agents.EntityTransitionedEvent{
		TransitionedAt: &t2,
		Entities: []agents.EntityTransitionedEntity{{
			EntityID:     itemID,
			QualifiedID:  "qits-5869",
			Status:       "VERIFIED",
			StatusBefore: ptr("IMPLEMENTING"),
		}},
	}, t2); err != nil {
		t.Fatal(err)
	}
	updated, err := e.q.GetWorkerMemoryRequest(context.Background(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != apigen.WorkerMemoryRequestStateEnded.String() || updated.EndedReason == nil || *updated.EndedReason != "item VERIFIED" {
		t.Fatalf("after VERIFIED: state=%s reason=%v", updated.State, updated.EndedReason)
	}
	view = e.worker(w.ID)
	if view.MemoryGrantMb != nil || view.MemoryGrantItem != nil {
		t.Fatalf("workerView grant after VERIFIED = %v / %v, want nil", view.MemoryGrantMb, view.MemoryGrantItem)
	}
}

func setupWorkerWithPendingMemoryRequest(t *testing.T, itemQID string, initialMb, askGb int32) (*env, uuid.UUID, uuid.UUID) {
	t.Helper()
	e := newWorkers(t)
	e.svc.WorkerMemoryMb = int(initialMb)
	w, _ := e.atWork()
	agentID := uuid.MustParse(w.ID)
	subject := "worker-tok-" + itemQID
	if _, err := e.svc.DB.Exec(context.Background(),
		`update agent_worktree set commissioned_token_subject = $1 where id = $2`, subject, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DB.Exec(context.Background(),
		`update worker set initial_memory_mb = $1 where agent_id = $2`, initialMb, agentID); err != nil {
		t.Fatal(err)
	}
	now := e.clock()
	if err := e.svc.OnStandingEntityAssigned(context.Background(), "ev-assign-"+itemQID, agents.EntityAssignedEvent{
		EntityID:     uuid.NewString(),
		ProjectID:    projectID,
		ProjectSlug:  "qits",
		QualifiedID:  itemQID,
		Archetype:    "TICKET",
		Title:        "Memory request " + itemQID,
		Status:       "IMPLEMENTING",
		Assignee:     ptr(w.Name),
		AssigneeType: ptr("AGENT"),
		AssigneeID:   ptr(w.ID),
		AssignedAt:   &now,
	}, now); err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.RequestWorkerMemory(context.Background(), subject, askGb, itemQID, "heavy tests")
	if err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.daemon.forget()
	return e, agentID, uuid.MustParse(res.Request.ID)
}

func TestGrantWorkerMemoryRequestResizeRequestedDefersNotification(t *testing.T) {
	e, _, reqID := setupWorkerWithPendingMemoryRequest(t, "qits-6147", 10240, 6)

	cur := int32(4096)
	e.life.applyGrant = func(context.Context, int64) (lifecycle.WorkerMemoryApplyResult, error) {
		return lifecycle.WorkerMemoryApplyResult{
			Applied:         false,
			ResizeRequested: true,
			CurrentMemoryMb: &cur,
			TargetMemoryMb:  6144,
		}, nil
	}

	grantRes, err := e.svc.GrantWorkerMemoryRequest(context.Background(), reqID, nil, "node has room", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if grantRes.Applied || grantRes.WaitingForRoom || grantRes.Request.AppliedAt != nil {
		t.Fatalf("grantRes = %+v, want Applied=false WaitingForRoom=false AppliedAt=nil", grantRes)
	}
	if grantRes.CurrentMemoryMb == nil || *grantRes.CurrentMemoryMb != 4096 || grantRes.TargetMemoryMb != 6144 {
		t.Fatalf("grantRes limits = %v -> %d, want 4096 -> 6144", grantRes.CurrentMemoryMb, grantRes.TargetMemoryMb)
	}
	if strings.Contains(grantRes.Message, "applied live") || !strings.Contains(grantRes.Message, "live resize requested") ||
		!strings.Contains(grantRes.Message, "currently 4 GB (4096 MiB)") || !strings.Contains(grantRes.Message, "target 6 GB (6144 MiB)") {
		t.Fatalf("unexpected ResizeRequested message: %q", grantRes.Message)
	}
	e.idle()
	if turns := e.daemon.turns(); len(turns) != 0 {
		t.Fatalf("expected 0 worker notifications while resize is in flight, got %v", turns)
	}

	// Simulate ReconcileContainers settling once MemoryInForce reaches 6144.
	appAt := e.clock().Add(5 * time.Second)
	updated, err := e.q.MarkWorkerMemoryRequestApplied(context.Background(), store.MarkWorkerMemoryRequestAppliedParams{
		ID:        reqID,
		AppliedAt: &appAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.NotifyMemoryGrantApplied(context.Background(), updated, 6144)
	e.idle()
	turns := e.daemon.turns()
	if len(turns) != 1 {
		t.Fatalf("turns after NotifyMemoryGrantApplied = %v, want 1", turns)
	}
	if !strings.Contains(turns[0], "applied live — container limit is now 6 GB (6144 MiB)") ||
		!strings.Contains(turns[0], "Note: node has room") ||
		!strings.Contains(turns[0], "qits workers memory release --item qits-6147") {
		t.Fatalf("unexpected applied notice: %q", turns[0])
	}
}

func TestGrantWorkerMemoryRequestNilCurrentAndDuplicateRaceGuards(t *testing.T) {
	// Case 1: ResizeRequested with CurrentMemoryMb == nil.
	e1, _, req1 := setupWorkerWithPendingMemoryRequest(t, "qits-nilcur", 10240, 6)
	e1.life.applyGrant = func(context.Context, int64) (lifecycle.WorkerMemoryApplyResult, error) {
		return lifecycle.WorkerMemoryApplyResult{
			Applied:         false,
			ResizeRequested: true,
			CurrentMemoryMb: nil,
			TargetMemoryMb:  6144,
		}, nil
	}
	res1, err := e1.svc.GrantWorkerMemoryRequest(context.Background(), req1, nil, "", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if res1.Applied || res1.CurrentMemoryMb != nil || !strings.Contains(res1.Message, "live resize requested (target 6 GB (6144 MiB))") {
		t.Fatalf("nil-current ResizeRequested = %+v", res1)
	}
	e1.idle()
	if turns := e1.daemon.turns(); len(turns) != 0 {
		t.Fatalf("expected 0 turns for nil-current ResizeRequested, got %v", turns)
	}

	// Case 2: Concurrent reconcile marks applied before GrantWorkerMemoryRequest claims -> 0 duplicate deliveries.
	e2, _, req2 := setupWorkerWithPendingMemoryRequest(t, "qits-race-applied", 10240, 6)
	cur := int32(6144)
	e2.life.applyGrant = func(ctx context.Context, _ int64) (lifecycle.WorkerMemoryApplyResult, error) {
		appAt := e2.clock()
		if _, err := e2.q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
			ID:        req2,
			AppliedAt: &appAt,
		}); err != nil {
			t.Fatalf("simulate concurrent reconcile: %v", err)
		}
		return lifecycle.WorkerMemoryApplyResult{
			Applied:         true,
			CurrentMemoryMb: &cur,
			TargetMemoryMb:  6144,
		}, nil
	}
	res2, err := e2.svc.GrantWorkerMemoryRequest(context.Background(), req2, nil, "", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if !res2.Applied || res2.Request.AppliedAt == nil {
		t.Fatalf("race-applied res = %+v, want Applied=true AppliedAt!=nil", res2)
	}
	e2.idle()
	if turns := e2.daemon.turns(); len(turns) != 0 {
		t.Fatalf("expected 0 duplicate turns when reconcile already marked applied, got %v", turns)
	}

	// Case 3: Concurrent reconcile marks applied before WaitingForRoom claim -> aligns Applied=true, 0 duplicate deliveries.
	e3, _, req3 := setupWorkerWithPendingMemoryRequest(t, "qits-race-wait", 10240, 6)
	e3.life.applyGrant = func(ctx context.Context, _ int64) (lifecycle.WorkerMemoryApplyResult, error) {
		appAt := e3.clock()
		if _, err := e3.q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
			ID:        req3,
			AppliedAt: &appAt,
		}); err != nil {
			t.Fatalf("simulate concurrent reconcile: %v", err)
		}
		return lifecycle.WorkerMemoryApplyResult{
			WaitingForRoom: true,
			TargetMemoryMb: 6144,
			Reason:         "no space",
		}, nil
	}
	res3, err := e3.svc.GrantWorkerMemoryRequest(context.Background(), req3, nil, "", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if !res3.Applied || res3.WaitingForRoom || res3.Request.AppliedAt == nil {
		t.Fatalf("race-wait res = %+v, want Applied=true WaitingForRoom=false AppliedAt!=nil", res3)
	}
	e3.idle()
	if turns := e3.daemon.turns(); len(turns) != 0 {
		t.Fatalf("expected 0 duplicate turns when reconcile already marked applied during wait, got %v", turns)
	}
}

func TestNotifyMemoryGrantAppliedRoomNotifiedVsImmediate(t *testing.T) {
	e, _, reqID := setupWorkerWithPendingMemoryRequest(t, "qits-room", 10240, 8)
	e.life.applyGrant = func(context.Context, int64) (lifecycle.WorkerMemoryApplyResult, error) {
		return lifecycle.WorkerMemoryApplyResult{
			WaitingForRoom: true,
			TargetMemoryMb: 8192,
			Reason:         "node lacks free room",
		}, nil
	}
	grantRes, err := e.svc.GrantWorkerMemoryRequest(context.Background(), reqID, nil, "tight node", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if !grantRes.WaitingForRoom || grantRes.Applied || grantRes.Request.RoomNotifiedAt == nil {
		t.Fatalf("waiting grantRes = %+v", grantRes)
	}
	e.idle()
	if turns := e.daemon.turns(); len(turns) != 1 || !strings.Contains(turns[0], "does not have enough free memory right now") {
		t.Fatalf("initial waiting turns = %v", turns)
	}

	e.daemon.forget()
	appAt := e.clock().Add(time.Minute)
	updated, err := e.q.MarkWorkerMemoryRequestApplied(context.Background(), store.MarkWorkerMemoryRequestAppliedParams{
		ID:        reqID,
		AppliedAt: &appAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.NotifyMemoryGrantApplied(context.Background(), updated, 8192)
	e.idle()
	turns := e.daemon.turns()
	if len(turns) != 1 || !strings.Contains(turns[0], "Room freed up on your node") ||
		!strings.Contains(turns[0], "container limit is now 8 GB (8192 MiB)") {
		t.Fatalf("room-freed turns = %v", turns)
	}
}
