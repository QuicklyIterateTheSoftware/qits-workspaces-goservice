package agents_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
