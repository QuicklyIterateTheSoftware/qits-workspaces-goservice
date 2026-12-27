package contracts_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	platformWrapper = "00000000-0000-4000-8000-0000000000c1"
	workerID        = "00000000-0000-4000-8000-0000000000a7"
)

// mayHaveWorkers turns the workers on, with room for one in the platform's wrapper.
func (b *backend) mayHaveWorkers() {
	b.agents.Settings.Workers = true
	b.system.Capacity = leases.Capacity{Grantable: 1, Targets: []leases.TargetCapacity{{Name: lt.NodeLab, Grantable: 1}}}
	b.life.Repos.Byid[platformWrapper] = lifecycle.RepositoryWithProject{Repository: lifecycle.Repository{ID: platformWrapper,
		Name: "qits-qits", MainBranch: "main", ProjectSlug: "qits"}, ProjectID: lt.PlatformProjectID}
}

// aWorkerAtWork holds the ticket and is idle.
func aWorkerAtWork(t testing.TB, b *backend) {
	ctx, at := context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b.mayHaveWorkers()
	id := uuid.MustParse(workerID)
	if _, err := b.q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{ID: id, RepositoryID: platformWrapper, Surface: ptr("project.agent"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.q.InsertWorker(ctx, store.InsertWorkerParams{AgentID: id, CreatedAt: at, CreatedBy: "qits-projects"}); err != nil {
		t.Fatal(err)
	}
	slot, err := b.q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: platformWrapper})
	if err != nil {
		t.Fatal(err)
	}
	b.rowIDs = append(b.rowIDs, slot.ID)
	b.exec(t, "update workspace set runtime_status = 'RUNNING', node = $2 where id = $1", slot.ID, lt.NodeLab)
	b.exec(t, "update worker set workspace_id = $1, working_at = $2 where agent_id = $3", slot.ID, at, id)
	b.change(t, workerID, func(a *store.AgentWorktree) {
		a.WorkspaceID, a.StartedWorkspaceID, a.RunState = &slot.ID, &slot.ID, apigen.AgentRunStateRunning.String()
		a.StartedAt, a.WaitingSince, a.LastActivityAt = &at, &at, &at
	})
	if _, err := b.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: id, QualifiedID: bugTicket.qualified,
		Archetype: "TICKET", Title: bugTicket.title, ClaimedAt: at}); err != nil {
		t.Fatal(err)
	}
}
