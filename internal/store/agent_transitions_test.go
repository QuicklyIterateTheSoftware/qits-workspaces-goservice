package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestAgentTransitionTargetColumns(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)

	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "insert slot", err)
	a, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "fox", 1))
	must(t, "insert agent", err)

	// 1. Insert with HARNESS target metadata.
	tr, err := q.UpsertAgentTransition(ctx, store.UpsertAgentTransitionParams{
		SourceAgentID: a.ID,
		TargetHarness: ptr(apigen.AgentHarnessAgy.String()),
		TargetAdmin:   ptr(false),
		TargetID:      ptr("harness:AGY"),
		TargetLabel:   ptr("Antigravity"),
		TargetKind:    ptr(apigen.TransitionTargetKindHarness.String()),
		RequestedBy:   "alice",
		Reason:        ptr("switch harness"),
		Prompt:        "handover prompt",
		RequestedAt:   at(2),
	})
	must(t, "upsert harness transition", err)
	if tr.TargetHarness == nil || *tr.TargetHarness != apigen.AgentHarnessAgy.String() ||
		tr.TargetAdmin == nil || *tr.TargetAdmin != false ||
		tr.TargetID == nil || *tr.TargetID != "harness:AGY" ||
		tr.TargetLabel == nil || *tr.TargetLabel != "Antigravity" ||
		tr.TargetKind == nil || *tr.TargetKind != apigen.TransitionTargetKindHarness.String() {
		t.Fatalf("unexpected harness transition row: %+v", tr)
	}

	got, err := q.GetAgentTransition(ctx, a.ID)
	must(t, "get harness transition", err)
	if got.TargetID == nil || *got.TargetID != "harness:AGY" || got.TargetAdmin == nil || *got.TargetAdmin != false {
		t.Fatalf("get mismatch: %+v", got)
	}

	// Cancel so conflict update can replace it with a BEARER target.
	must(t, "cancel", q.CancelAgentTransition(ctx, store.CancelAgentTransitionParams{
		CompletedAt:   ptr(at(3)),
		SourceAgentID: a.ID,
	}))

	// 2. Replace with BEARER target metadata (conflict update path).
	tr, err = q.UpsertAgentTransition(ctx, store.UpsertAgentTransitionParams{
		SourceAgentID: a.ID,
		TargetHarness: ptr(apigen.AgentHarnessClaude.String()),
		TargetAdmin:   ptr(true),
		TargetID:      ptr("bearer:ADMIN"),
		TargetLabel:   ptr("Admin"),
		TargetKind:    ptr(apigen.TransitionTargetKindBearer.String()),
		RequestedBy:   "alice",
		Reason:        ptr("escalate"),
		Prompt:        "bearer handover prompt",
		RequestedAt:   at(4),
	})
	must(t, "upsert bearer transition", err)
	if tr.TargetHarness == nil || *tr.TargetHarness != apigen.AgentHarnessClaude.String() ||
		tr.TargetAdmin == nil || *tr.TargetAdmin != true ||
		tr.TargetID == nil || *tr.TargetID != "bearer:ADMIN" ||
		tr.TargetLabel == nil || *tr.TargetLabel != "Admin" ||
		tr.TargetKind == nil || *tr.TargetKind != apigen.TransitionTargetKindBearer.String() {
		t.Fatalf("unexpected bearer transition row: %+v", tr)
	}

	// Fail so conflict update can replace it with handover-only (all target fields NULL).
	must(t, "fail", q.FailAgentTransition(ctx, store.FailAgentTransitionParams{
		FailureReason: ptr("timed out"),
		CompletedAt:   ptr(at(5)),
		SourceAgentID: a.ID,
	}))

	// 3. Replace with handover-only decommission (all target_* NULL).
	tr, err = q.UpsertAgentTransition(ctx, store.UpsertAgentTransitionParams{
		SourceAgentID: a.ID,
		RequestedBy:   "alice",
		Prompt:        "decommission prompt",
		RequestedAt:   at(6),
	})
	must(t, "upsert handover-only transition", err)
	if tr.TargetHarness != nil || tr.TargetAdmin != nil || tr.TargetID != nil || tr.TargetLabel != nil || tr.TargetKind != nil {
		t.Fatalf("expected all target_* columns NULL for handover-only, got %+v", tr)
	}

	// 4. Invalid target_kind violates ck_agent_transition_target_kind.
	a2, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "owl", 7))
	must(t, "insert second agent", err)
	if _, err := q.UpsertAgentTransition(ctx, store.UpsertAgentTransitionParams{
		SourceAgentID: a2.ID,
		TargetKind:    ptr("INVALID"),
		RequestedBy:   "alice",
		Prompt:        "bad kind",
		RequestedAt:   at(8),
	}); err == nil {
		t.Fatal("expected check constraint error for invalid target_kind")
	}

	// 5. ListAgentTransitionsByAgents returns the new columns as well.
	list, err := q.ListAgentTransitionsByAgents(ctx, []uuid.UUID{a.ID})
	must(t, "list transitions", err)
	if len(list) != 1 || list[0].SourceAgentID != a.ID {
		t.Fatalf("list = %+v", list)
	}
}
