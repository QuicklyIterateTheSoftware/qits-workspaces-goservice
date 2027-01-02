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

// AC 2: CreateAdhoc with home=nodes claims warm standby without calling StartAdhoc, falls back when
// claim returns false, and never attempts standby claim for local lease or existing workspace.
func TestCreateAdhocClaimsStandbyOrFallsBack(t *testing.T) {
	ctx := context.Background()
	e := newAdhocEnv(t)

	// Prepare a running warm standby row in DB and wire fakeLife.claimStandby to promote it.
	proj, name := "qits", "qits-qits"
	standby, err := e.q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID: repoID, RepositoryProject: &proj, RepositoryName: &name,
	})
	if err != nil {
		t.Fatal(err)
	}
	cid := uuid.New()
	node := "nas"
	standby.ContainerID = &cid
	standby.Node = &node
	standby.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	if _, err := e.q.UpdateWorkspace(ctx, updateOf(standby)); err != nil {
		t.Fatal(err)
	}
	e.daemon.setLive(standby.ID, true)

	claimCalls := 0
	e.life.claimStandby = func(ctx context.Context, repositoryID, leader string) (store.Workspace, bool, error) {
		claimCalls++
		w, err := e.q.PromoteStandbyToAdhoc(ctx, store.PromoteStandbyToAdhocParams{
			ID: standby.ID, Leader: leader, MemoryMb: 6144, TargetMb: 6144,
		})
		if err != nil {
			return store.Workspace{}, false, nil
		}
		return w, true, nil
	}

	got := e.adhoc("fast-agent", func(r *agents.AdhocRequest) {
		r.Home = apigen.WorkspaceHomeNodes.String()
	})
	if claimCalls != 1 {
		t.Fatalf("claimCalls = %d, want 1", claimCalls)
	}
	if got.Workspace.ID != standby.ID {
		t.Fatalf("agent workspace = %d, want claimed standby %d", got.Workspace.ID, standby.ID)
	}
	if len(e.life.adhocStarts) != 0 {
		t.Fatalf("claimed standby should not trigger StartAdhoc, got starts=%v", e.life.adhocStarts)
	}

	// Second node-hosted ad-hoc agent: standby is gone -> ClaimStandbyForAdhoc returns false ->
	// falls back cleanly to CreateAdhocSlotOnNodes + StartAdhoc.
	got2 := e.adhoc("fallback-agent", func(r *agents.AdhocRequest) {
		r.Home = apigen.WorkspaceHomeNodes.String()
	})
	if claimCalls != 2 {
		t.Fatalf("claimCalls = %d, want 2", claimCalls)
	}
	if got2.Workspace.ID == standby.ID {
		t.Fatalf("fallback should open a new workspace, got %d", got2.Workspace.ID)
	}
	if len(e.life.adhocStarts) != 1 || e.life.adhocStarts[0] != got2.Workspace.ID {
		t.Fatalf("expected fallback StartAdhoc for %d, got %v", got2.Workspace.ID, e.life.adhocStarts)
	}

	// Local-leased ad-hoc agent (default home) never attempts standby claim.
	_ = e.adhoc("local-agent")
	if claimCalls != 2 {
		t.Fatalf("local ad-hoc should not call ClaimStandbyForAdhoc, claimCalls=%d", claimCalls)
	}
}

// AC 5 & 8: Standby is exempt from empty-workspace cleanup, stopped-slot release, retired-standing
// cleanup, ad-hoc sweep, dispatched work slot selection, standing slot selection, and worker counts;
// and has rollback-safe columns (adhoc=false, standing=false, project_agents=false).
func TestStandbyExemptionsAndRollbackSafety(t *testing.T) {
	ctx := context.Background()
	e := newAdhocEnv(t)

	proj, name := "qits", "qits-qits"
	standby, err := e.q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID: repoID, RepositoryProject: &proj, RepositoryName: &name,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Rollback safety invariant: an unclaimed standby has adhoc=false, standing=false, project_agents=false
	// so rolling back to the previous release automatically reaps it after orphanSlotGrace.
	if standby.Adhoc || standby.Standing || standby.ProjectAgents || !standby.Standby {
		t.Fatalf("rollback-safety flags violated: %+v", standby)
	}

	// Age the standby well past orphanSlotGrace and make it RUNNING with daemon connected.
	cid := uuid.New()
	node := "nas"
	standby.ContainerID = &cid
	standby.Node = &node
	standby.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	if _, err := e.q.UpdateWorkspace(ctx, updateOf(standby)); err != nil {
		t.Fatal(err)
	}
	e.daemon.setLive(standby.ID, true)
	if _, err := e.db.Exec(ctx, "update workspace set created_at = now() - interval '1 hour' where id = $1", standby.ID); err != nil {
		t.Fatal(err)
	}

	// Run full scheduler Reconcile (includes sweepAdhoc, releaseStoppedSlots, removeEmptyWorkspaces,
	// cleanUpRetiredStanding): standby must remain untouched!
	e.svc.Reconcile(ctx)
	reloaded, err := e.q.GetWorkspace(ctx, standby.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != apigen.WorkspaceStatusActive.String() || !reloaded.Standby {
		t.Fatalf("scheduler touched standby workspace: %+v", reloaded)
	}
	if len(e.life.discards) != 0 || len(e.life.stops) != 0 {
		t.Fatalf("standby should not be discarded or stopped by scheduler: discards=%v stops=%v", e.life.discards, e.life.stops)
	}

	// Dispatched regular work agent must NOT be placed into the standby slot (slotsOf skips standby).
	workID := uuid.NewString()
	entity := "qits-999"
	branch := "ticket/qits-999"
	a, err := e.q.InsertAgent(ctx, store.InsertAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID, WorkID: &workID, EntityID: &entity,
		WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Reconcile(ctx)
	aReloaded, err := e.q.GetAgent(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if aReloaded.WorkspaceID == nil || *aReloaded.WorkspaceID == standby.ID {
		t.Fatalf("work agent must not be placed into standby %d, got %v", standby.ID, aReloaded.WorkspaceID)
	}

	// Standby is not counted as a worker workspace.
	isWorker, err := e.q.IsWorkerWorkspace(ctx, standby.ID)
	if err != nil || isWorker {
		t.Fatalf("standby should not be a worker workspace: isWorker=%v err=%v", isWorker, err)
	}
}
