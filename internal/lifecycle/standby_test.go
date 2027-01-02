package lifecycle_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const qitsRepoID = "00000000-0000-4000-8000-0000000000a2"

// newStandbyEnv configures a lifecycle env with qits/qits-qits, mirrored nodes, standby enabled,
// and a controllable clock.
func newStandbyEnv(t *testing.T, nodes ...string) (*lt.Env, *time.Time) {
	t.Helper()
	e := lt.New(t, "")
	now := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	lifecycle.SetBegan(e.Service, now.Add(-10*time.Minute))
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	e.Service.Settings.StandbyEnabled = true
	e.Service.Settings.StandbyContainerMemoryMb = 1024
	e.Service.Settings.ContainerMemoryMb = 6144
	e.Service.Settings.WorkerContainerMemoryMb = 10240
	e.Repos.Byid[qitsRepoID] = lifecycle.RepositoryWithProject{
		Repository: lifecycle.Repository{ID: qitsRepoID, Name: "qits-qits", ProjectSlug: "qits", MainBranch: "main"},
		ProjectID:  lt.PlatformProjectID,
	}
	if len(nodes) == 0 {
		nodes = []string{lt.NodeLab, lt.NodeNas}
	}
	e.FillFromMirror(nodes...)
	e.PlaceOn(t, nodes...)
	lifecycle.DrainStandbyWake(e.Service)
	return e, &now
}

// bringStandbyUp runs ReconcileStandby, connects its daemon on the current image version, and
// returns the RUNNING standby row.
func bringStandbyUp(t *testing.T, e *lt.Env, now time.Time, version string) store.Workspace {
	t.Helper()
	ctx := context.Background()
	e.Service.ReconcileStandby(ctx)
	q := store.New(e.Service.DB)
	w, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil {
		t.Fatalf("expected active standby workspace after reconcile: %v", err)
	}
	if version == "" {
		version = e.Service.Settings.ImageVersion
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: now, Version: version})
	e.Service.DaemonConnected(w.ID, version)
	e.Service.Provisioned(w.ID, true, "")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w, err = q.GetWorkspace(ctx, w.ID)
		if err == nil && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			return w
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("standby workspace %d did not reach RUNNING (status=%s err=%v)", w.ID, w.RuntimeStatus, w.RuntimeError)
	return w
}

// AC 1 & 7: Maintains one warm standby at low idle memory (1024 MiB), exposes standby=true in DTO,
// and respects kill-switch & headroom / waiting-start guards.
func TestStandbyProvisioningIdleMemoryAndGuards(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeLab, lt.NodeNas)

	// Provision standby and verify container uses StandbyContainerMemoryMb (1024 MiB).
	w := bringStandbyUp(t, e, *now, "")
	if !w.Standby || w.Adhoc || w.Standing || w.ProjectAgents {
		t.Fatalf("unexpected standby flags: %+v", w)
	}
	if w.Home == nil || *w.Home != apigen.WorkspaceHomeNodes.String() {
		t.Fatalf("home=%v, want nodes", w.Home)
	}
	if w.QueuedAt != nil {
		t.Fatalf("standby must never set queued_at, got %v", w.QueuedAt)
	}
	c, req, ok := e.Nodes.Container(w.ContainerID.String())
	if !ok {
		t.Fatalf("container %s not in fake nodes-control", w.ContainerID)
	}
	if c.MemoryMb != 1024 || req.MemoryMb != 1024 {
		t.Fatalf("standby container memory=%d/%d, want 1024", c.MemoryMb, req.MemoryMb)
	}

	// WorkspaceDto exposes standby=true when standby, omitted when false.
	dto, err := e.Service.Get(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Standby == nil || !*dto.Standby {
		t.Fatalf("WorkspaceDto.Standby = %v, want true", dto.Standby)
	}
	regular, err := store.New(e.Service.DB).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	regDTO, err := e.Service.Get(ctx, regular.ID)
	if err != nil {
		t.Fatal(err)
	}
	if regDTO.Standby != nil {
		t.Fatalf("regular WorkspaceDto.Standby = %v, want nil", regDTO.Standby)
	}

	// Second reconcile is a no-op (still exactly 1 workspace put).
	putsBefore := len(e.Nodes.WorkspacePuts())
	e.Service.ReconcileStandby(ctx)
	if len(e.Nodes.WorkspacePuts()) != putsBefore {
		t.Fatalf("second reconcile created extra container: before=%d after=%d", putsBefore, len(e.Nodes.WorkspacePuts()))
	}

	// Disabling kill-switch discards existing unclaimed standby.
	e.Service.Settings.StandbyEnabled = false
	e.Service.ReconcileStandby(ctx)
	if _, err := store.New(e.Service.DB).FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected standby to be discarded when disabled")
	}
	if !e.Nodes.GaveUp(w.ContainerID.String()) {
		t.Fatalf("expected standby container to be given up when disabled")
	}

	// Re-enable, but shrink both nodes below required headroom (6144 MiB) -> skips provisioning.
	e.Service.Settings.StandbyEnabled = true
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		for i := range nc.Resources {
			nc.Resources[i].Memory.AvailableBytes = 4 << 30
		}
	})
	e.Service.ReconcileStandby(ctx)
	if _, err := store.New(e.Service.DB).FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected no standby when headroom < 6144 MiB")
	}

	// Restore headroom, but put a waiting non-standby workspace -> skips provisioning.
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		for i := range nc.Resources {
			nc.Resources[i].Memory.AvailableBytes = 16 << 30
		}
	})
	regular.QueuedAt = now
	e.Row(t, regular)
	e.Service.ReconcileStandby(ctx)
	if _, err := store.New(e.Service.DB).FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected no standby while a real workspace waits to start")
	}
}

// AC 2: Node-hosted ad-hoc agent claims warm standby atomically with live PutContainerMemory resize,
// zero container restart, replenishment wake, and clean fallback on mismatch/outdated/no-space.
func TestStandbyClaimForAdhocAtomicAndFallbacks(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeLab, lt.NodeNas)
	q := store.New(e.Service.DB)

	standby := bringStandbyUp(t, e, *now, "")
	origContainer := standby.ContainerID.String()
	putsBefore := len(e.Nodes.WorkspacePuts())

	// Non-qits repository mismatch -> returns claimed=false, standby stays intact.
	if _, claimed, err := e.Service.ClaimStandbyForAdhoc(ctx, lt.RepoID, "alice"); err != nil || claimed {
		t.Fatalf("repo mismatch: claimed=%v err=%v", claimed, err)
	}

	// Outdated daemon version -> returns claimed=false.
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: standby.ID, ConnectedAt: *now, Version: "old-version"})
	if _, claimed, err := e.Service.ClaimStandbyForAdhoc(ctx, qitsRepoID, "alice"); err != nil || claimed {
		t.Fatalf("outdated daemon: claimed=%v err=%v", claimed, err)
	}

	// Disconnected daemon -> returns claimed=false.
	e.Daemons.Disconnect(standby.ID)
	if _, claimed, err := e.Service.ClaimStandbyForAdhoc(ctx, qitsRepoID, "alice"); err != nil || claimed {
		t.Fatalf("disconnected daemon: claimed=%v err=%v", claimed, err)
	}

	// Reconnect on current version, but node has no space to grow 1024 -> 6144 -> returns claimed=false (never under-provisions).
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: standby.ID, ConnectedAt: *now, Version: e.Service.Settings.ImageVersion})
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		for i := range nc.Resources {
			if nc.Resources[i].Target == *standby.Node {
				nc.Resources[i].Memory.AvailableBytes = 2 << 30
			}
		}
	})
	if _, claimed, err := e.Service.ClaimStandbyForAdhoc(ctx, qitsRepoID, "alice"); err != nil || claimed {
		t.Fatalf("resize no-space: claimed=%v err=%v", claimed, err)
	}

	// Restore node memory and race two concurrent claims: exactly one must win!
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		for i := range nc.Resources {
			nc.Resources[i].Memory.AvailableBytes = 16 << 30
		}
	})
	var wg sync.WaitGroup
	results := make([]bool, 2)
	rows := make([]store.Workspace, 2)
	errs := make([]error, 2)
	leaders := []string{"alice", "bob"}
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rows[idx], results[idx], errs[idx] = e.Service.ClaimStandbyForAdhoc(ctx, qitsRepoID, leaders[idx])
		}(i)
	}
	wg.Wait()
	wins := 0
	var winner store.Workspace
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("claim %d err: %v", i, errs[i])
		}
		if results[i] {
			wins++
			winner = rows[i]
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent claim wins = %d, want 1", wins)
	}
	if winner.ID != standby.ID || winner.Standby || !winner.Adhoc ||
		winner.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() ||
		winner.ContainerMemoryMb == nil || *winner.ContainerMemoryMb != 6144 {
		t.Fatalf("unexpected claimed adhoc row: %+v", winner)
	}
	// Zero container restarts: no new PutContainer, exactly one live PutContainerMemory to 6144.
	if len(e.Nodes.WorkspacePuts()) != putsBefore {
		t.Fatalf("claim restarted container: puts before=%d after=%d", putsBefore, len(e.Nodes.WorkspacePuts()))
	}
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		if len(nc.MemoryPuts) != 1 || nc.MemoryPuts[0].ID != origContainer || nc.MemoryPuts[0].MemoryMb != 6144 {
			t.Fatalf("MemoryPuts = %+v, want [{%s 6144}]", nc.MemoryPuts, origContainer)
		}
	})
	// Immediate replenishment was woken.
	if !lifecycle.DrainStandbyWake(e.Service) {
		t.Fatalf("expected standby wake signal after ad-hoc claim")
	}
	replacement := bringStandbyUp(t, e, *now, "")
	if replacement.ID == standby.ID {
		t.Fatalf("replacement should be a new workspace row")
	}
	if _, err := q.FindActiveStandbyWorkspace(ctx); err != nil {
		t.Fatalf("expected active replacement standby: %v", err)
	}
}

// AC 3: Worker creation claims warm standby atomically without container restart, resizes memory
// live to WorkerContainerMemoryMb (10240 MiB), binds worker row, and triggers replenishment.
func TestStandbyClaimForWorkerAndFallback(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeNas)
	q := store.New(e.Service.DB)

	standby := bringStandbyUp(t, e, *now, "")
	origContainer := standby.ContainerID.String()
	putsBefore := len(e.Nodes.WorkspacePuts())

	workerID := uuid.Must(uuid.NewV7())
	proj, name := "qits", "qits-qits"
	_, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID: workerID, RepositoryID: qitsRepoID, RepositoryProject: &proj, RepositoryName: &name,
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: *now,
	})
	if err != nil {
		t.Fatal(err)
	}
	initMem := int32(10240)
	_, err = q.InsertWorker(ctx, store.InsertWorkerParams{
		AgentID: workerID, CreatedAt: *now, CreatedBy: "desk", InitialMemoryMb: &initMem,
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := e.Service.CreateWorkerSlot(ctx, qitsRepoID, workerID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != standby.ID || got.Standby || !got.Standing ||
		got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() ||
		got.ContainerMemoryMb == nil || *got.ContainerMemoryMb != 10240 {
		t.Fatalf("unexpected claimed worker workspace: %+v", got)
	}
	wRow, err := q.GetWorker(ctx, workerID)
	if err != nil || wRow.WorkspaceID == nil || *wRow.WorkspaceID != standby.ID {
		t.Fatalf("worker row not bound to claimed standby: %+v err=%v", wRow, err)
	}
	if len(e.Nodes.WorkspacePuts()) != putsBefore {
		t.Fatalf("worker claim restarted container: puts before=%d after=%d", putsBefore, len(e.Nodes.WorkspacePuts()))
	}
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		if len(nc.MemoryPuts) != 1 || nc.MemoryPuts[0].ID != origContainer || nc.MemoryPuts[0].MemoryMb != 10240 {
			t.Fatalf("MemoryPuts = %+v, want [{%s 10240}]", nc.MemoryPuts, origContainer)
		}
	})
	if !lifecycle.DrainStandbyWake(e.Service) {
		t.Fatalf("expected standby wake signal after worker claim")
	}

	// Fallback when no standby exists: creates a fresh standing slot normally.
	worker2 := uuid.Must(uuid.NewV7())
	_, err = q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID: worker2, RepositoryID: qitsRepoID, RepositoryProject: &proj, RepositoryName: &name,
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: *now,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = q.InsertWorker(ctx, store.InsertWorkerParams{
		AgentID: worker2, CreatedAt: *now, CreatedBy: "desk", InitialMemoryMb: &initMem,
	})
	if err != nil {
		t.Fatal(err)
	}
	got2, err := e.Service.CreateWorkerSlot(ctx, qitsRepoID, worker2)
	if err != nil {
		t.Fatal(err)
	}
	if got2.ID == standby.ID || !got2.Standing || got2.Standby {
		t.Fatalf("fallback worker slot unexpected: %+v", got2)
	}
}

// AC 4: Outdated empty standby on old WORKSPACE_IMAGE is automatically discarded and replaced on
// new image; startup daemon-reconnect grace prevents churn on ordinary restarts; failure backoff works.
func TestStandbyImageRotationDisconnectGraceAndBackoff(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeNas)
	q := store.New(e.Service.DB)

	// Bring up standby reporting an older image version.
	old := bringStandbyUp(t, e, *now, "2026.1201.000000")
	e.Service.ReconcileStandby(ctx)

	oldReloaded, err := q.GetWorkspace(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if oldReloaded.Status != apigen.WorkspaceStatusAbandoned.String() {
		t.Fatalf("outdated standby status=%s, want ABANDONED", oldReloaded.Status)
	}
	if !e.Nodes.GaveUp(old.ContainerID.String()) {
		t.Fatalf("outdated standby container was not given up")
	}
	fresh, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil || fresh.ID == old.ID {
		t.Fatalf("expected fresh replacement standby after image rotation, got %+v err=%v", fresh, err)
	}

	// Bring fresh standby RUNNING, then simulate a service restart (began = now) with daemon disconnected.
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: fresh.ID, ConnectedAt: *now, Version: e.Service.Settings.ImageVersion})
	e.Service.DaemonConnected(fresh.ID, e.Service.Settings.ImageVersion)
	e.Service.Provisioned(fresh.ID, true, "")
	for range 100 {
		if f, err := q.GetWorkspace(ctx, fresh.ID); err == nil && f.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			fresh = f
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.Daemons.Disconnect(fresh.ID)
	lifecycle.SetBegan(e.Service, *now)
	*now = now.Add(30 * time.Second)
	e.Service.ReconcileStandby(ctx)
	if cur, err := q.FindActiveStandbyWorkspace(ctx); err != nil || cur.ID != fresh.ID {
		t.Fatalf("standby should NOT be churned within 1m startup grace; got %+v err=%v", cur, err)
	}
	// Past 1m since service start, first disconnect observation starts 1m timer; after another 1m it is replaced.
	*now = now.Add(40 * time.Second) // 70s after began
	e.Service.ReconcileStandby(ctx)
	if cur, err := q.FindActiveStandbyWorkspace(ctx); err != nil || cur.ID != fresh.ID {
		t.Fatalf("standby should wait 1m after disconnect sighting; got %+v err=%v", cur, err)
	}
	*now = now.Add(time.Minute)
	e.Service.ReconcileStandby(ctx)
	afterDisc, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil || afterDisc.ID == fresh.ID {
		t.Fatalf("standby should be replaced after 1m disconnect past startup grace; got %+v err=%v", afterDisc, err)
	}

	// Failed standby triggers exponential backoff (1m), reset by SetPlacementNodes.
	afterDisc.RuntimeStatus = apigen.WorkspaceRuntimeStatusFailed.String()
	afterDisc.CommissionedTokenID = nil
	e.Row(t, afterDisc)
	e.Service.ReconcileStandby(ctx)
	if _, err := q.FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected failed standby to be discarded and in backoff")
	}
	*now = now.Add(30 * time.Second)
	e.Service.ReconcileStandby(ctx)
	if _, err := q.FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected backoff to prevent immediate reprovision within 1m")
	}
	*now = now.Add(31 * time.Second)
	e.Service.ReconcileStandby(ctx)
	if _, err := q.FindActiveStandbyWorkspace(ctx); err != nil {
		t.Fatalf("expected reprovision once 1m backoff elapsed: %v", err)
	}
}

// AC 6: Standby on a node entering maintenance, going away (NODE_AWAY / non-current), or removed
// from placement_node is discarded and replaced on another healthy node.
func TestStandbyMaintenanceAwayAndUnlistedReplacement(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeLab, lt.NodeNas)
	q := store.New(e.Service.DB)

	// Make lab the first node so standby lands on lab.
	w1 := bringStandbyUp(t, e, *now, "")
	if w1.Node == nil || *w1.Node != lt.NodeLab {
		t.Fatalf("expected standby on lab, got %v", w1.Node)
	}

	// 1. lab enters maintenance -> immediately discarded and replaced on nas.
	until := now.Add(time.Hour)
	e.Nodes.Maintain(lt.NodeLab, &until, "kernel upgrade", true)
	e.Service.ReconcileStandby(ctx)
	w2, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil || w2.ID == w1.ID {
		t.Fatalf("expected replacement standby after lab maintenance, got %+v err=%v", w2, err)
	}
	if !e.Nodes.GaveUp(w1.ContainerID.String()) {
		t.Fatalf("standby container on maintenance node was not given up")
	}
	if w2.Node == nil || *w2.Node != lt.NodeNas {
		t.Fatalf("replacement standby should land on nas, got %v", w2.Node)
	}
	e.Nodes.EndMaintenance(lt.NodeLab)

	// Bring w2 to RUNNING.
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w2.ID, ConnectedAt: *now, Version: e.Service.Settings.ImageVersion})
	e.Service.DaemonConnected(w2.ID, e.Service.Settings.ImageVersion)
	e.Service.Provisioned(w2.ID, true, "")
	for range 100 {
		if cur, err := q.GetWorkspace(ctx, w2.ID); err == nil && cur.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			w2 = cur
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. Unlist nas from placement_node -> immediately discarded and replaced on lab.
	e.PlaceOn(t, lt.NodeLab)
	e.Service.ReconcileStandby(ctx)
	w3, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil || w3.ID == w2.ID || w3.Node == nil || *w3.Node != lt.NodeLab {
		t.Fatalf("expected standby moved to lab after unlisting nas, got %+v err=%v", w3, err)
	}

	// Re-add nas to placement_node; simulate lab resources going stale (non-current / NODE_AWAY).
	e.PlaceOn(t, lt.NodeLab, lt.NodeNas)
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		for i := range nc.Resources {
			if nc.Resources[i].Target == lt.NodeLab {
				nc.Resources[i].State = "stale"
			}
		}
	})
	// Within 1m grace: kept.
	e.Service.ReconcileStandby(ctx)
	if cur, err := q.FindActiveStandbyWorkspace(ctx); err != nil || cur.ID != w3.ID {
		t.Fatalf("standby should wait 1m grace on stale node, got %+v err=%v", cur, err)
	}
	// Past 1m grace: discarded and replaced on nas.
	*now = now.Add(time.Minute)
	e.Service.ReconcileStandby(ctx)
	w4, err := q.FindActiveStandbyWorkspace(ctx)
	if err != nil || w4.ID == w3.ID || w4.Node == nil || *w4.Node != lt.NodeNas {
		t.Fatalf("expected standby replaced on nas past 1m stale grace, got %+v err=%v", w4, err)
	}
}

// AC 7 & 5: WorkerRoom treats standby memory as reclaimable; memory pressure preempts standby with
// 2m per-node cooldown; standby is exempt from waiting starts, precedence, and PASSED issues.
func TestStandbyWorkerRoomPreemptionCooldownAndLifecycleExemptions(t *testing.T) {
	ctx := context.Background()
	e, now := newStandbyEnv(t, lt.NodeNas)
	q := store.New(e.Service.DB)

	// Set nas to exactly 10240 MiB usable via allotments so a 1024 MiB standby leaves 9216 MiB.
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		nc.Shares[lt.NodeNas] = &lt.Share{UsableMb: 10240, Percent: 100}
	})
	standby := bringStandbyUp(t, e, *now, "")

	// WorkerRoom must treat the 1024 MiB unclaimed standby as reclaimable -> room == 1!
	room, err := e.Service.WorkerRoom(ctx, qitsRepoID)
	if err != nil {
		t.Fatal(err)
	}
	if room != 1 {
		t.Fatalf("WorkerRoom with 1024 MiB standby on 10240 MiB node = %d, want 1", room)
	}

	// Start a desk (project workspace) that requires more memory than free on nas (simulate tight node: 3072 MiB usable,
	// standby holds 1024 MiB -> desk needs 3072 MiB -> hits no-space -> preempts standby!).
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		nc.Shares[lt.NodeNas] = &lt.Share{UsableMb: 3072, Percent: 100}
	})
	desk, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	// CreateProjectSlot invokes beginStart -> startOnNodes hits no-space on nas -> preempts standby!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := q.FindActiveStandbyWorkspace(ctx); err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := q.FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected standby on nas to be preempted on memory pressure for desk %d", desk.ID)
	}
	if !e.Nodes.GaveUp(standby.ContainerID.String()) {
		t.Fatalf("preempted standby container was not given up")
	}

	// Clear desk & restore ample headroom on nas: within 2m preemption cooldown, standby is NOT reprovisioned on nas.
	if err := e.Service.Discard(ctx, desk.ID, "done"); err != nil {
		t.Fatal(err)
	}
	e.Nodes.Forget(standby.ContainerID.String())
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		nc.Shares[lt.NodeNas] = &lt.Share{UsableMb: 16384, Percent: 100}
	})
	*now = now.Add(time.Minute)
	e.Service.ReconcileStandby(ctx)
	if _, err := q.FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected 2m per-node cooldown to block immediate replenishment on nas")
	}

	// Past 2m cooldown: replenishment succeeds on nas!
	*now = now.Add(2 * time.Minute)
	e.Service.ReconcileStandby(ctx)
	standby2 := bringStandbyUp(t, e, *now, "")

	// Preemption via ApplyWorkerMemoryGrant hitting no-space on the standby's node:
	// Create a running worker container on nas holding 6144 MiB on a 10240 MiB node with 1024 MiB standby
	// (leaving 3072 MiB free; raising worker to 10240 MiB needs 4096 MiB delta -> WaitingForRoom -> preempts standby2!).
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		nc.Shares[lt.NodeNas] = &lt.Share{UsableMb: 10240, Percent: 100}
	})
	workerID := uuid.Must(uuid.NewV7())
	proj, name := "qits", "qits-qits"
	_, err = q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID: workerID, RepositoryID: qitsRepoID, RepositoryProject: &proj, RepositoryName: &name,
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: *now,
	})
	if err != nil {
		t.Fatal(err)
	}
	wSlot, err := q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{
		RepositoryID: qitsRepoID, RepositoryProject: &proj, RepositoryName: &name,
	})
	if err != nil {
		t.Fatal(err)
	}
	workerCID := uuid.New()
	nasName := lt.NodeNas
	homeNodes := apigen.WorkspaceHomeNodes.String()
	wSlot.ContainerID = &workerCID
	wSlot.Node = &nasName
	wSlot.Home = &homeNodes
	wSlot.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	mem6144 := int32(6144)
	wSlot.ContainerMemoryMb = &mem6144
	e.Row(t, wSlot)
	e.Nodes.Add(nodescontrol.Container{
		ID: workerCID.String(), Consumer: lifecycle.Consumer,
		Node:     nodescontrol.NodeRef{ID: lt.NodeNasID, Target: lt.NodeNas},
		MemoryMb: 6144, Generation: 1, Wanted: "running", State: nodescontrol.StateRunning,
	})
	init10240 := int32(10240)
	_, err = q.InsertWorker(ctx, store.InsertWorkerParams{
		AgentID: workerID, CreatedAt: *now, CreatedBy: "desk", InitialMemoryMb: &init10240,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &wSlot.ID, AgentID: workerID}); err != nil {
		t.Fatal(err)
	}
	applyRes, err := e.Service.ApplyWorkerMemoryGrant(ctx, wSlot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !applyRes.WaitingForRoom {
		t.Fatalf("expected WaitingForRoom=true, got %+v", applyRes)
	}
	if _, err := q.FindActiveStandbyWorkspace(ctx); err == nil {
		t.Fatalf("expected ApplyWorkerMemoryGrant no-space to preempt standby2 %d", standby2.ID)
	}
	if !e.Nodes.GaveUp(standby2.ContainerID.String()) {
		t.Fatalf("standby2 container was not given up on worker memory grant pressure")
	}

	// Exemptions: even if a standby row somehow has queued_at set far in the past, StartWaiting and
	// TellOfDeskWaits (PASSED issues) ignore it completely.
	e.Nodes.Forget(standby2.ContainerID.String())
	e.Nodes.Snapshot(func(nc *lt.NodesControl) {
		nc.Shares[lt.NodeNas] = &lt.Share{UsableMb: 32768, Percent: 100}
	})
	*now = now.Add(3 * time.Minute)
	sb3, err := q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
		RepositoryID: qitsRepoID, RepositoryProject: &proj, RepositoryName: &name,
	})
	if err != nil {
		t.Fatal(err)
	}
	longAgo := now.Add(-2 * time.Hour)
	sb3.QueuedAt = &longAgo
	e.Row(t, sb3)
	e.Service.StartWaiting(ctx)
	e.Service.TellOfDeskWaits(ctx)
	troubles, err := q.ListDeskTroubles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range troubles {
		if tr.WorkspaceID == sb3.ID {
			t.Fatalf("standby must never create desk trouble / PASSED issue: %+v", tr)
		}
	}
}
