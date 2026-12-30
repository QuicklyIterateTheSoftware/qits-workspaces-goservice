package contracts_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	platformWrapper     = "00000000-0000-4000-8000-0000000000c1"
	workerID            = "00000000-0000-4000-8000-0000000000a7"
	workerMemoryReqID   = "00000000-0000-4000-8000-0000000000d1"
	workerMemoryContID  = "00000000-0000-4000-8000-0000000000d9"
	workerMemoryItemID  = "00000000-0000-4000-8000-0000000000e9"
	workerMemoryItemQID = "contract-00000001-10"
)

// mayHaveWorkers turns the workers on, with room for one in the platform's wrapper, on a node with a mirror.
func (b *backend) mayHaveWorkers(t testing.TB) {
	t.Helper()
	b.life.WithNodes(t)
	b.life.PlaceOn(t, lt.NodeLab)
	b.life.FillFromMirror(lt.NodeLab)
	b.agents.Settings.Workers = true
	b.agents.WorkerMemoryMb = 10240
	b.life.Repos.Byid[platformWrapper] = lifecycle.RepositoryWithProject{Repository: lifecycle.Repository{ID: platformWrapper,
		Name: "qits-qits", MainBranch: "main", ProjectSlug: "qits"}, ProjectID: lt.PlatformProjectID}
}

// aWorkerAtWork holds the ticket and is idle.
func aWorkerAtWork(t testing.TB, b *backend) {
	ctx, at := context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b.mayHaveWorkers(t)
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
	b.exec(t, "update workspace set runtime_status = 'RUNNING', node = $2, container_memory_mb = 8192, container_memory_target_mb = 8192, oom_kills = 1, last_oom_memory_mb = 4096, last_oom_at = $3 where id = $1", slot.ID, lt.NodeLab, at)
	b.exec(t, "update worker set workspace_id = $1, working_at = $2, initial_per_worker = 15, initial_memory_mb = 10240 where agent_id = $3", slot.ID, at, id)
	b.change(t, workerID, func(a *store.AgentWorktree) {
		a.WorkspaceID, a.StartedWorkspaceID, a.RunState = &slot.ID, &slot.ID, apigen.AgentRunStateRunning.String()
		a.StartedAt, a.WaitingSince, a.LastActivityAt = &at, &at, &at
	})
	if _, err := b.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: id, QualifiedID: bugTicket.qualified,
		Archetype: "TICKET", Title: bugTicket.title, ClaimedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// aWorkerThatWaitsForQuota stopped at a usage limit (qits-5716).
func aWorkerThatWaitsForQuota(t testing.TB, b *backend) {
	aWorkerAtWork(t, b)
	since, until := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 3, 20, 0, 0, 0, time.UTC)
	if err := b.q.SetAgentUsageLimit(context.Background(), store.SetAgentUsageLimitParams{ID: uuid.MustParse(workerID), Since: since, Until: &until,
		QuotaWindow: ptr(apigen.QuotaWindowWeekly.String()), Command: ptr("cmd-1")}); err != nil {
		t.Fatal(err)
	}
}

// theQuotas are what the status lines of the workers reported (qits-5715).
func theQuotas(t testing.TB, b *backend) {
	aWorkerAtWork(t, b)
	ctx, at, id := context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), uuid.MustParse(workerID)
	b.change(t, workerID, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })
	if err := b.q.SetAgentQuotaModel(ctx, store.SetAgentQuotaModelParams{ID: id, Model: "gemini-4-neon", At: at}); err != nil {
		t.Fatal(err)
	}
	fiveHour, weekly := at.Add(3*time.Hour), at.Add(68*time.Hour)
	for _, q := range []store.ProviderQuota{
		{Harness: "CLAUDE", QuotaWindow: "FIVE_HOUR", UsedPercent: 62, ResetsAt: &fiveHour},
		{Harness: "CLAUDE", QuotaWindow: "WEEKLY", UsedPercent: 31.5, ResetsAt: &weekly},
		{Harness: "AGY", QuotaGroup: "gemini", QuotaWindow: "FIVE_HOUR", UsedPercent: 0},
		{Harness: "AGY", QuotaGroup: "3p", QuotaWindow: "WEEKLY", UsedPercent: 100, ResetsAt: &weekly},
	} {
		q.ReportedAt, q.SessionID, q.AgentID = at, "session-1", id
		if n, err := b.q.InsertProviderQuota(ctx, store.InsertProviderQuotaParams(q)); err != nil || n != 1 {
			t.Fatal(n, err)
		}
	}
}

// aWorkerWithMemoryRequest is a running worker holding two open items, with one pending memory request (qits-5869).
func aWorkerWithMemoryRequest(t testing.TB, b *backend) {
	aWorkerAtWork(t, b)
	ctx, at := context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	id := uuid.MustParse(workerID)
	b.change(t, workerID, func(a *store.AgentWorktree) {
		a.CommissionedTokenSubject = ptr(contractCaller)
	})
	used, ref := int64(3072)<<20, "ws-1"
	b.life.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	b.life.Nodes.Add(nodescontrol.Container{
		ID:              workerMemoryContID,
		Consumer:        lifecycle.Consumer,
		Reference:       &ref,
		Node:            nodescontrol.NodeRef{Target: lt.NodeLab},
		MemoryMb:        8192,
		MemoryInForce:   &nodescontrol.MemoryInForce{MemoryMb: 8192, Change: 1},
		Wanted:          "running",
		State:           nodescontrol.StateRunning,
		MemoryUsedBytes: &used,
	})
	b.exec(t, "update workspace set container_id = $1 where id = $2", workerMemoryContID, b.rowIDs[0])
	if _, err := b.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
		ID:           uuid.New(),
		AgentID:      id,
		EntityID:     ptr(workerMemoryItemID),
		QualifiedID:  workerMemoryItemQID,
		Archetype:    "TICKET",
		Title:        "Second ticket",
		ClaimedAt:    at,
		EntityStatus: ptr("IMPLEMENTING"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              uuid.MustParse(workerMemoryReqID),
		AgentID:         id,
		ItemQualifiedID: workerMemoryItemQID,
		ItemEntityID:    workerMemoryItemID,
		AskedMb:         9216,
		RequestedMb:     9216,
		Reason:          "running full integration suite",
		CreatedAt:       at,
	}); err != nil {
		t.Fatal(err)
	}
}
