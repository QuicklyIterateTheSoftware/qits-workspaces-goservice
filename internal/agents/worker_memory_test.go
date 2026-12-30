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
