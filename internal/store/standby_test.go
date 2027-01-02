package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestStandbyWorkspaceQueriesAndUniqueness(t *testing.T) {
	ctx := context.Background()
	db := testkit.Database(t)
	q := store.New(db)

	// No active standby initially.
	if _, err := q.FindActiveStandbyWorkspace(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("empty db: got %v, want ErrNoRows", err)
	}

	proj, name := "qits", "qits-qits"
	first, err := q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID:      "repo-qits",
		RepositoryProject: &proj,
		RepositoryName:    &name,
	})
	must(t, "insert standby", err)
	if !first.Standby || first.Status != apigen.WorkspaceStatusActive.String() ||
		first.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
		first.Home == nil || *first.Home != apigen.WorkspaceHomeNodes.String() ||
		first.Adhoc || first.Standing || first.ProjectAgents {
		t.Fatalf("unexpected standby row: %+v", first)
	}

	// Partial unique index enforces at most one ACTIVE standby cluster-wide.
	_, err = q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID:      "repo-qits",
		RepositoryProject: &proj,
		RepositoryName:    &name,
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "uq_workspace_active_standby" {
		t.Fatalf("second active standby: got %v, want 23505 on uq_workspace_active_standby", err)
	}

	found, err := q.FindActiveStandbyWorkspace(ctx)
	must(t, "find active standby", err)
	if found.ID != first.ID || !found.Standby {
		t.Fatalf("found=%+v, want id=%d", found, first.ID)
	}

	// UpdateWorkspace does not alter standby/adhoc/standing/leader.
	first.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	n, err := q.UpdateWorkspace(ctx, fullUpdate(first))
	must(t, "update workspace", err)
	if n != 1 {
		t.Fatalf("updated %d rows", n)
	}
	reloaded, err := q.GetWorkspace(ctx, first.ID)
	must(t, "get workspace", err)
	if !reloaded.Standby || reloaded.Adhoc || reloaded.Standing || reloaded.Leader != nil {
		t.Fatalf("UpdateWorkspace mutated standby/role columns: %+v", reloaded)
	}

	// Atomic PromoteStandbyToAdhoc succeeds once and fails on second attempt.
	promoted, err := q.PromoteStandbyToAdhoc(ctx, store.PromoteStandbyToAdhocParams{
		ID:       first.ID,
		Leader:   "person-alice",
		MemoryMb: 6144,
		TargetMb: 6144,
	})
	must(t, "promote to adhoc", err)
	if promoted.Standby || !promoted.Adhoc || promoted.Standing ||
		promoted.Leader == nil || *promoted.Leader != "person-alice" ||
		promoted.Home == nil || *promoted.Home != apigen.WorkspaceHomeNodes.String() ||
		promoted.ContainerMemoryMb == nil || *promoted.ContainerMemoryMb != 6144 ||
		promoted.ContainerMemoryTargetMb == nil || *promoted.ContainerMemoryTargetMb != 6144 {
		t.Fatalf("unexpected promoted adhoc row: %+v", promoted)
	}
	if _, err := q.PromoteStandbyToAdhoc(ctx, store.PromoteStandbyToAdhocParams{
		ID:       first.ID,
		Leader:   "person-bob",
		MemoryMb: 6144,
		TargetMb: 6144,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second promote to adhoc: got %v, want ErrNoRows", err)
	}

	// After promotion, a new active standby can be inserted and promoted to standing.
	second, err := q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID:      "repo-qits",
		RepositoryProject: &proj,
		RepositoryName:    &name,
	})
	must(t, "insert second standby", err)
	standing, err := q.PromoteStandbyToStanding(ctx, store.PromoteStandbyToStandingParams{
		ID:       second.ID,
		MemoryMb: 10240,
		TargetMb: 10240,
	})
	must(t, "promote to standing", err)
	if standing.Standby || !standing.Standing || standing.Adhoc ||
		standing.Home == nil || *standing.Home != apigen.WorkspaceHomeNodes.String() ||
		standing.ContainerMemoryMb == nil || *standing.ContainerMemoryMb != 10240 ||
		standing.ContainerMemoryTargetMb == nil || *standing.ContainerMemoryTargetMb != 10240 {
		t.Fatalf("unexpected promoted standing row: %+v", standing)
	}
	if _, err := q.PromoteStandbyToStanding(ctx, store.PromoteStandbyToStandingParams{
		ID:       second.ID,
		MemoryMb: 10240,
		TargetMb: 10240,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("second promote to standing: got %v, want ErrNoRows", err)
	}

	// After abandoning a standby, another active standby can be inserted.
	third, err := q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID:      "repo-qits",
		RepositoryProject: &proj,
		RepositoryName:    &name,
	})
	must(t, "insert third standby", err)
	third.Status = apigen.WorkspaceStatusAbandoned.String()
	_, err = q.UpdateWorkspace(ctx, fullUpdate(third))
	must(t, "abandon third standby", err)
	fourth, err := q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID:      "repo-qits",
		RepositoryProject: &proj,
		RepositoryName:    &name,
	})
	must(t, "insert fourth standby", err)
	if !fourth.Standby {
		t.Fatalf("fourth should be standby")
	}

	// Rollback safety: legacy insert without standby column receives default false.
	legacy, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "repo-other"})
	must(t, "insert legacy slot", err)
	if legacy.Standby {
		t.Fatalf("legacy slot should default standby=false")
	}
}
