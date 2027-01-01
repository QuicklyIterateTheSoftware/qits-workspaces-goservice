package lifecycle_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestWorkerMemoryTarget(t *testing.T) {
	// Full table for 10 GB full, 4 GB floor, 1 GB step, n = 15 (qits-5866).
	want15 := map[int]int{
		20: 10240,
		15: 10240,
		14: 10240,
		13: 9216,
		12: 8192,
		11: 8192,
		10: 7168,
		9:  6144,
		8:  6144,
		7:  5120,
		6:  4096,
		5:  4096,
		4:  4096,
		3:  4096,
		2:  4096,
		1:  4096,
		0:  4096,
	}
	for open, want := range want15 {
		got := lifecycle.WorkerMemoryTarget(10240, 4096, 1024, 15, open, 0)
		if got != want {
			t.Errorf("open=%d: got %d, want %d", open, got, want)
		}
	}

	// Legacy / unset perWorker (n <= 0) keeps fullMb.
	if got := lifecycle.WorkerMemoryTarget(10240, 4096, 1024, 0, 2, 0); got != 10240 {
		t.Errorf("n=0: got %d, want 10240", got)
	}

	// Grant (qits-5869 room): max(ruleMb, grantMb) capped at fullMb.
	if got := lifecycle.WorkerMemoryTarget(10240, 4096, 1024, 15, 2, 8192); got != 8192 {
		t.Errorf("grant=8192: got %d, want 8192", got)
	}
	if got := lifecycle.WorkerMemoryTarget(10240, 4096, 1024, 15, 2, 16384); got != 10240 {
		t.Errorf("grant>full: got %d, want 10240", got)
	}
}

func newScaledWorker(t *testing.T, e *lt.Env, createdAt time.Time, perWorker, initialMb *int32) uuid.UUID {
	t.Helper()
	q, id := store.New(e.Service.DB), uuid.New()
	if _, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID: id, RepositoryID: lt.RepoID, Harness: "CLAUDE", CreatedAt: createdAt,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertWorker(ctx, store.InsertWorkerParams{
		AgentID: id, CreatedAt: createdAt, CreatedBy: "qits-projects",
		InitialPerWorker: perWorker, InitialMemoryMb: initialMb,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func addWorkerClaim(t *testing.T, e *lt.Env, agentID uuid.UUID, qid, archetype, entityStatus string, released bool) {
	t.Helper()
	q := store.New(e.Service.DB)
	now := time.Now().UTC().Truncate(time.Microsecond)
	st := entityStatus
	var stPtr *string
	if st != "" {
		stPtr = &st
	}
	c, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
		ID: uuid.New(), AgentID: agentID, QualifiedID: qid, Archetype: archetype,
		Title: "item " + qid, ClaimedAt: now, EntityStatus: stPtr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if released {
		if _, err := q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{
			ID: c.ID, ReleasedAt: &now, ReleasedBy: strPtr("test"), ReleasedOn: stPtr,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func int32Ptr(v int32) *int32 { return &v }
func strPtr(v string) *string { return &v }
func setupWorkerContainer(t *testing.T, e *lt.Env, workerID uuid.UUID, memoryMb int) (store.Workspace, string) {
	t.Helper()
	e.Service.Settings.WorkerContainerMemoryMb = 10240
	e.Service.Settings.WorkerContainerMemoryFloorMb = 4096
	e.Service.Settings.WorkerContainerMemoryStepMb = 1024
	w, err := e.Service.CreateWorkerSlot(ctx, lt.RepoID, workerID)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	row, err := store.New(e.Service.DB).GetWorkspace(ctx, w.ID)
	if err != nil || row.ContainerID == nil {
		t.Fatalf("workspace %d container: %v", w.ID, err)
	}
	if _, err := e.Service.DB.Exec(ctx, "update workspace set runtime_status = 'RUNNING' where id = $1", w.ID); err != nil {
		t.Fatal(err)
	}
	cid := row.ContainerID.String()
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.MemoryMb = memoryMb
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: memoryMb, Change: 1}
	})
	row, _ = store.New(e.Service.DB).GetWorkspace(ctx, w.ID)
	return row, cid
}

func TestWorkerMemorySettleGuardAndLiveScaling(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	// Create worker with perWorker=15, initialMb=10240.
	wID := newScaledWorker(t, e, now, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 10240)

	// 1 open item within 2-minute settle window -> must stay at 10240.
	addWorkerClaim(t, e, wID, "qits-1", "TICKET", "IMPLEMENTING", false)
	e.Service.ReconcileContainers(ctx)
	if len(e.Nodes.MemoryPuts) != 0 {
		t.Fatalf("resized during 2-minute settle window: %+v", e.Nodes.MemoryPuts)
	}

	// Advance past 2-minute settle window: 7 open items (plus 2 VERIFIED, 1 DONE, 1 DROPPED) -> 5120 MiB.
	for i := 2; i <= 7; i++ {
		addWorkerClaim(t, e, wID, fmt.Sprintf("qits-%d", i), "TICKET", "IMPLEMENTING", false)
	}
	addWorkerClaim(t, e, wID, "qits-8", "TICKET", "VERIFIED", false)
	addWorkerClaim(t, e, wID, "qits-9", "EPIC", "VERIFIED", false)
	addWorkerClaim(t, e, wID, "qits-10", "TICKET", "DONE", true)
	addWorkerClaim(t, e, wID, "qits-11", "TICKET", "DROPPED", true)

	now = now.Add(3 * time.Minute)
	e.Nodes.LowerWaits = true // simulate nodes-69 waiting to lower
	e.Service.ReconcileContainers(ctx)

	if len(e.Nodes.MemoryPuts) != 1 || e.Nodes.MemoryPuts[0].ID != cid || e.Nodes.MemoryPuts[0].MemoryMb != 5120 {
		t.Fatalf("MemoryPuts = %+v, want [{%s 5120}]", e.Nodes.MemoryPuts, cid)
	}
	got, err := store.New(e.Service.DB).GetWorkspace(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	// memoryInForce is still 10240 while waiting, target is 5120, waits reason recorded.
	if got.ContainerMemoryMb == nil || *got.ContainerMemoryMb != 10240 {
		t.Fatalf("ContainerMemoryMb = %v, want 10240", got.ContainerMemoryMb)
	}
	if got.ContainerMemoryTargetMb == nil || *got.ContainerMemoryTargetMb != 5120 {
		t.Fatalf("ContainerMemoryTargetMb = %v, want 5120", got.ContainerMemoryTargetMb)
	}
	if got.ContainerMemoryWaits == nil || !strings.Contains(*got.ContainerMemoryWaits, "5120") {
		t.Fatalf("ContainerMemoryWaits = %v, want reason mentioning 5120", got.ContainerMemoryWaits)
	}
}

func TestWorkerMemoryRaiseRespectsRoomAndRetries(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)

	// 10 open items -> target 7168 MiB.
	for i := 1; i <= 10; i++ {
		addWorkerClaim(t, e, wID, fmt.Sprintf("qits-%d", i), "TICKET", "IMPLEMENTING", false)
	}

	// Node lacks room: PutContainerMemory returns 409 no-space -> deferred, target recorded as 7168, worker stays running.
	e.Nodes.NoSpace[lt.NodeLab] = 512
	e.Service.ReconcileContainers(ctx)
	got, _ := store.New(e.Service.DB).GetWorkspace(ctx, row.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatalf("worker stopped on no-space raise: %s", got.RuntimeStatus)
	}
	if got.ContainerMemoryTargetMb == nil || *got.ContainerMemoryTargetMb != 7168 {
		t.Fatalf("ContainerMemoryTargetMb = %v, want 7168", got.ContainerMemoryTargetMb)
	}
	if got.ContainerMemoryMb == nil || *got.ContainerMemoryMb != 4096 {
		t.Fatalf("ContainerMemoryMb = %v, want 4096", got.ContainerMemoryMb)
	}

	// Room becomes available -> next reconcile raises to 7168.
	delete(e.Nodes.NoSpace, lt.NodeLab)
	e.Service.ReconcileContainers(ctx)
	got, _ = store.New(e.Service.DB).GetWorkspace(ctx, row.ID)
	if got.ContainerMemoryMb == nil || *got.ContainerMemoryMb != 7168 {
		t.Fatalf("ContainerMemoryMb after retry = %v, want 7168", got.ContainerMemoryMb)
	}
	c, _, _ := e.Nodes.Container(cid)
	if c.MemoryMb != 7168 {
		t.Fatalf("container MemoryMb = %d, want 7168", c.MemoryMb)
	}
}

func TestWorkerMemorySharedWorkspaceAndGoneRestart(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	// Two workers sharing one workspace: w1 has 2 open items (4096), w2 has 11 open items (8192) -> max = 8192.
	w1 := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	w2 := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, w1, 10240)
	if _, err := store.New(e.Service.DB).SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{
		WorkspaceID: &row.ID, AgentID: w2,
	}); err != nil {
		t.Fatal(err)
	}
	addWorkerClaim(t, e, w1, "qits-1", "TICKET", "IMPLEMENTING", false)
	addWorkerClaim(t, e, w1, "qits-2", "TICKET", "IMPLEMENTING", false)
	for i := 1; i <= 11; i++ {
		addWorkerClaim(t, e, w2, fmt.Sprintf("proj-%d", i), "TICKET", "IMPLEMENTING", false)
	}

	e.Service.ReconcileContainers(ctx)
	if len(e.Nodes.MemoryPuts) != 1 || e.Nodes.MemoryPuts[0].MemoryMb != 8192 {
		t.Fatalf("shared workspace MemoryPuts = %+v, want 8192", e.Nodes.MemoryPuts)
	}

	// Simulate container gone while its stored MemoryMb on nodes-control is 10240:
	// startAgain must call PutContainerMemory(8192) before StartContainer.
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.State = nodescontrol.StateGone
		c.MemoryMb = 10240
	})
	e.Nodes.MemoryPuts = nil
	e.Service.ReconcileContainers(ctx)
	if len(e.Nodes.MemoryPuts) != 1 || e.Nodes.MemoryPuts[0].MemoryMb != 8192 {
		t.Fatalf("startAgain MemoryPuts = %+v, want 8192", e.Nodes.MemoryPuts)
	}
	if len(e.Nodes.Starts) != 1 || e.Nodes.Starts[0] != cid {
		t.Fatalf("Starts = %+v, want [%s]", e.Nodes.Starts, cid)
	}
}

func TestContainerOomRecordsLimitAndNotifiesAgent(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	if _, err := e.Service.DB.Exec(ctx, "update agent_worktree set workspace_id = $1, run_state = 'RUNNING' where id = $2", row.ID, wID); err != nil {
		t.Fatal(err)
	}

	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.OutOfMemory = true
		c.MemoryMb = 4096
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: 4096, Change: 2}
	})
	e.Service.ReconcileContainers(ctx)

	got, err := store.New(e.Service.DB).GetWorkspace(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.OomKills == nil || *got.OomKills != 1 {
		t.Fatalf("OomKills = %v, want 1", got.OomKills)
	}
	if got.LastOomMemoryMb == nil || *got.LastOomMemoryMb != 4096 {
		t.Fatalf("LastOomMemoryMb = %v, want 4096", got.LastOomMemoryMb)
	}
	if got.LastOomAt == nil || !got.LastOomAt.Equal(now) {
		t.Fatalf("LastOomAt = %v, want %v", got.LastOomAt, now)
	}
	said := e.Agents.Delivered[wID.String()]
	if len(said) != 1 || !strings.Contains(said[0], "at 4096 MiB (4 GB)") {
		t.Fatalf("oomTurn = %v, want limit 'at 4096 MiB (4 GB)'", said)
	}
}

func TestWorkerMemoryGrantApplyWaitAndSettle(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	addWorkerClaim(t, e, wID, "qits-5869", "TICKET", "IMPLEMENTING", false)

	// Insert a GRANTED request for 8192 MiB.
	q := store.New(e.Service.DB)
	reqID := uuid.New()
	if _, err := q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              reqID,
		AgentID:         wID,
		ItemQualifiedID: "qits-5869",
		ItemEntityID:    "ent-5869",
		AskedMb:         8192,
		RequestedMb:     8192,
		Reason:          "suite",
		CreatedAt:       now,
	}); err != nil {
		t.Fatal(err)
	}
	grantedMb := int32(8192)
	by := "desk"
	if _, err := q.GrantWorkerMemoryRequest(ctx, store.GrantWorkerMemoryRequestParams{
		ID:        reqID,
		GrantedMb: &grantedMb,
		DecidedBy: &by,
		DecidedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}

	// Node lacks space -> ApplyWorkerMemoryGrant returns WaitingForRoom without restarting.
	e.Nodes.NoSpace[lt.NodeLab] = 512
	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied || !res.WaitingForRoom || res.TargetMemoryMb != 8192 {
		t.Fatalf("ApplyWorkerMemoryGrant under no-space = %+v, want WaitingForRoom=true Target=8192", res)
	}
	if _, err := q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
		ID:         reqID,
		NotifiedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}

	// Free room on node -> next ReconcileContainers raises container to 8192 and fires OnWorkerMemoryApplied once.
	var notified []uuid.UUID
	e.Service.OnWorkerMemoryApplied = func(_ context.Context, req store.WorkerMemoryRequest, effectiveMb int) {
		if effectiveMb >= 8192 {
			notified = append(notified, req.ID)
		}
	}
	delete(e.Nodes.NoSpace, lt.NodeLab)
	e.Service.ReconcileContainers(ctx)

	c, _, _ := e.Nodes.Container(cid)
	if c.MemoryMb != 8192 {
		t.Fatalf("container MemoryMb = %d, want 8192", c.MemoryMb)
	}
	if len(notified) != 1 || notified[0] != reqID {
		t.Fatalf("OnWorkerMemoryApplied = %v, want [%v]", notified, reqID)
	}
	updatedReq, err := q.GetWorkerMemoryRequest(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedReq.WaitingForRoom || updatedReq.AppliedAt == nil {
		t.Fatalf("updatedReq = %+v, want waiting_for_room=false applied_at!=nil", updatedReq)
	}

	// Second reconcile does not notify again.
	e.Service.ReconcileContainers(ctx)
	if len(notified) != 1 {
		t.Fatalf("OnWorkerMemoryApplied fired twice: %v", notified)
	}

	// Snapshot reflects rule=4096, grant=8192, target=8192, initial=10240.
	usedBytes := int64(3072) << 20
	e.Nodes.Set(cid, func(c *nodescontrol.Container) { c.MemoryUsedBytes = &usedBytes })
	snap, err := e.Service.WorkerMemorySnapshot(ctx, wID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.InitialMemoryMb != 10240 || snap.RuleMemoryMb != 4096 || snap.GrantMemoryMb != 8192 || snap.TargetMemoryMb != 8192 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.UsedMemoryMb == nil || *snap.UsedMemoryMb != 3072 {
		t.Fatalf("UsedMemoryMb = %v, want 3072", snap.UsedMemoryMb)
	}
	if snap.Node == nil || *snap.Node != lt.NodeLab || snap.NodeFreeMemoryMb == nil || *snap.NodeFreeMemoryMb <= 0 {
		t.Fatalf("node/free = %v/%v", snap.Node, snap.NodeFreeMemoryMb)
	}
}

func insertGrantedMemoryRequest(t *testing.T, q *store.Queries, agentID uuid.UUID, qid string, grantedMb int32, now time.Time) uuid.UUID {
	t.Helper()
	reqID := uuid.New()
	if _, err := q.InsertWorkerMemoryRequest(ctx, store.InsertWorkerMemoryRequestParams{
		ID:              reqID,
		AgentID:         agentID,
		ItemQualifiedID: qid,
		ItemEntityID:    "ent-" + qid,
		AskedMb:         grantedMb,
		RequestedMb:     grantedMb,
		Reason:          "suite",
		CreatedAt:       now,
	}); err != nil {
		t.Fatal(err)
	}
	by := "desk"
	if _, err := q.GrantWorkerMemoryRequest(ctx, store.GrantWorkerMemoryRequestParams{
		ID:        reqID,
		GrantedMb: &grantedMb,
		DecidedBy: &by,
		DecidedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func TestWorkerMemoryGrantAsyncRaiseSettlesWhenInForce(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	addWorkerClaim(t, e, wID, "qits-6147", "TICKET", "IMPLEMENTING", false)

	q := store.New(e.Service.DB)
	reqID := insertGrantedMemoryRequest(t, q, wID, "qits-6147", 6144, now)

	// Simulate async nodes-control resize: PutContainerMemory updates desired MemoryMb to 6144,
	// while MemoryInForce remains at the pre-resize 4096 until the node agent reports back.
	e.Nodes.RaiseWaits = true
	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied || !res.ResizeRequested || res.WaitingForRoom {
		t.Fatalf("ApplyWorkerMemoryGrant = %+v, want Applied=false ResizeRequested=true WaitingForRoom=false", res)
	}
	if res.CurrentMemoryMb == nil || *res.CurrentMemoryMb != 4096 || res.TargetMemoryMb != 6144 {
		t.Fatalf("ApplyWorkerMemoryGrant limits = %v -> %d, want 4096 -> 6144", res.CurrentMemoryMb, res.TargetMemoryMb)
	}
	c, _, _ := e.Nodes.Container(cid)
	if c.MemoryMb != 6144 || c.MemoryInForce == nil || c.MemoryInForce.MemoryMb != 4096 {
		t.Fatalf("container after PutContainerMemory = desired:%d inForce:%+v, want 6144/4096", c.MemoryMb, c.MemoryInForce)
	}

	type notice struct {
		reqID       uuid.UUID
		effectiveMb int
	}
	var notified []notice
	e.Service.OnWorkerMemoryApplied = func(_ context.Context, req store.WorkerMemoryRequest, effectiveMb int) {
		notified = append(notified, notice{reqID: req.ID, effectiveMb: effectiveMb})
	}

	// Reconcile while MemoryInForce is still 4096 -> must NOT settle or notify.
	e.Service.ReconcileContainers(ctx)
	if len(notified) != 0 {
		t.Fatalf("notified prematurely while MemoryInForce=4096: %+v", notified)
	}
	gotReq, err := q.GetWorkerMemoryRequest(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if gotReq.AppliedAt != nil {
		t.Fatalf("AppliedAt = %v, want nil while MemoryInForce=4096", gotReq.AppliedAt)
	}

	// Node agent finishes docker update and reports MemoryInForce = 6144 -> settles once with effectiveMb = 6144.
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: 6144, Change: 2}
	})
	e.Service.ReconcileContainers(ctx)
	if len(notified) != 1 || notified[0].reqID != reqID || notified[0].effectiveMb != 6144 {
		t.Fatalf("notified = %+v, want [{%v 6144}]", notified, reqID)
	}
	gotReq, err = q.GetWorkerMemoryRequest(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if gotReq.AppliedAt == nil || gotReq.WaitingForRoom {
		t.Fatalf("gotReq = %+v, want AppliedAt!=nil WaitingForRoom=false", gotReq)
	}

	// Subsequent reconcile must NOT duplicate.
	e.Service.ReconcileContainers(ctx)
	if len(notified) != 1 {
		t.Fatalf("duplicate notification on second reconcile: %+v", notified)
	}
}

func TestWorkerMemoryGrantWaitingForRoomWaitsForInForce(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	addWorkerClaim(t, e, wID, "qits-6148", "TICKET", "IMPLEMENTING", false)

	q := store.New(e.Service.DB)
	reqID := insertGrantedMemoryRequest(t, q, wID, "qits-6148", 8192, now)

	// Start with no space -> WaitingForRoom.
	e.Nodes.RaiseWaits = true
	e.Nodes.NoSpace[lt.NodeLab] = 512
	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied || !res.WaitingForRoom {
		t.Fatalf("ApplyWorkerMemoryGrant under no-space = %+v, want WaitingForRoom", res)
	}
	if _, err := q.MarkWorkerMemoryRequestWaitingForRoom(ctx, store.MarkWorkerMemoryRequestWaitingForRoomParams{
		ID:         reqID,
		NotifiedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}

	var notified []int
	e.Service.OnWorkerMemoryApplied = func(_ context.Context, req store.WorkerMemoryRequest, effectiveMb int) {
		if req.ID == reqID {
			notified = append(notified, effectiveMb)
		}
	}

	// Room frees up -> ReconcileContainers calls PutContainerMemory(8192), but RaiseWaits keeps MemoryInForce=4096.
	delete(e.Nodes.NoSpace, lt.NodeLab)
	e.Service.ReconcileContainers(ctx)
	c, _, _ := e.Nodes.Container(cid)
	if c.MemoryMb != 8192 || c.MemoryInForce.MemoryMb != 4096 {
		t.Fatalf("container after room freed = desired:%d inForce:%+v, want 8192/4096", c.MemoryMb, c.MemoryInForce)
	}
	if len(notified) != 0 {
		t.Fatalf("waiting grant settled before MemoryInForce updated: %v", notified)
	}

	// Node agent reports MemoryInForce=8192 -> settles once with effectiveMb=8192 and RoomNotifiedAt preserved.
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: 8192, Change: 3}
	})
	e.Service.ReconcileContainers(ctx)
	if len(notified) != 1 || notified[0] != 8192 {
		t.Fatalf("notified = %v, want [8192]", notified)
	}
	gotReq, err := q.GetWorkerMemoryRequest(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if gotReq.AppliedAt == nil || gotReq.WaitingForRoom || gotReq.RoomNotifiedAt == nil {
		t.Fatalf("gotReq = %+v, want AppliedAt!=nil WaitingForRoom=false RoomNotifiedAt!=nil", gotReq)
	}
}

func TestWorkerMemoryGrantNilInForceNeverSettles(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.MemoryInForce = nil
	})
	addWorkerClaim(t, e, wID, "qits-nil", "TICKET", "IMPLEMENTING", false)

	q := store.New(e.Service.DB)
	reqID := insertGrantedMemoryRequest(t, q, wID, "qits-nil", 6144, now)

	// 1. PutContainerMemory with RaiseWaits and nil MemoryInForce -> ResizeRequested, CurrentMemoryMb nil.
	e.Nodes.RaiseWaits = true
	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied || !res.ResizeRequested || res.CurrentMemoryMb != nil || res.TargetMemoryMb != 6144 {
		t.Fatalf("ApplyWorkerMemoryGrant with nil MemoryInForce = %+v, want Applied=false ResizeRequested=true Current=nil Target=6144", res)
	}

	// 2. targetMb <= c.MemoryMb while MemoryInForce is still nil -> still ResizeRequested, NOT Applied.
	res2, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Applied || !res2.ResizeRequested || res2.CurrentMemoryMb != nil {
		t.Fatalf("second ApplyWorkerMemoryGrant with nil MemoryInForce = %+v, want Applied=false ResizeRequested=true Current=nil", res2)
	}

	// 3. ReconcileContainers while MemoryInForce is nil -> never settles.
	var notified int
	e.Service.OnWorkerMemoryApplied = func(_ context.Context, _ store.WorkerMemoryRequest, _ int) {
		notified++
	}
	e.Service.ReconcileContainers(ctx)
	if notified != 0 {
		t.Fatalf("notified = %d with nil MemoryInForce, want 0", notified)
	}
	gotReq, _ := q.GetWorkerMemoryRequest(ctx, reqID)
	if gotReq.AppliedAt != nil {
		t.Fatalf("AppliedAt = %v with nil MemoryInForce, want nil", gotReq.AppliedAt)
	}
}

func TestWorkerMemoryGrantAlreadySatisfiedAppliesImmediately(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, _ := setupWorkerContainer(t, e, wID, 8192)
	addWorkerClaim(t, e, wID, "qits-already", "TICKET", "IMPLEMENTING", false)

	q := store.New(e.Service.DB)
	insertGrantedMemoryRequest(t, q, wID, "qits-already", 6144, now)

	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Applied || res.ResizeRequested || res.CurrentMemoryMb == nil || *res.CurrentMemoryMb != 8192 || res.TargetMemoryMb != 6144 {
		t.Fatalf("ApplyWorkerMemoryGrant already satisfied = %+v, want Applied=true Current=8192 Target=6144", res)
	}
	if len(e.Nodes.MemoryPuts) != 0 {
		t.Fatalf("unexpected PutContainerMemory calls: %+v", e.Nodes.MemoryPuts)
	}
}

func TestWorkerMemoryGrantEndedBeforeInForceDoesNotNotify(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	created := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := created.Add(5 * time.Minute)
	lifecycle.SetClock(e.Service, func() time.Time { return now })

	wID := newScaledWorker(t, e, created, int32Ptr(15), int32Ptr(10240))
	row, cid := setupWorkerContainer(t, e, wID, 4096)
	addWorkerClaim(t, e, wID, "qits-ended", "TICKET", "IMPLEMENTING", false)

	q := store.New(e.Service.DB)
	reqID := insertGrantedMemoryRequest(t, q, wID, "qits-ended", 6144, now)

	e.Nodes.RaiseWaits = true
	res, err := e.Service.ApplyWorkerMemoryGrant(ctx, row.ID)
	if err != nil || !res.ResizeRequested {
		t.Fatalf("ApplyWorkerMemoryGrant = %+v (%v), want ResizeRequested", res, err)
	}

	// Release the grant before MemoryInForce catches up.
	relReason := "returned by worker"
	if _, err := q.ReleaseWorkerMemoryRequestByID(ctx, store.ReleaseWorkerMemoryRequestByIDParams{
		ID:          reqID,
		EndedAt:     &now,
		EndedReason: &relReason,
	}); err != nil {
		t.Fatal(err)
	}

	var notified int
	e.Service.OnWorkerMemoryApplied = func(_ context.Context, _ store.WorkerMemoryRequest, _ int) {
		notified++
	}
	e.Nodes.Set(cid, func(c *nodescontrol.Container) {
		c.MemoryInForce = &nodescontrol.MemoryInForce{MemoryMb: 6144, Change: 2}
	})
	e.Service.ReconcileContainers(ctx)
	if notified != 0 {
		t.Fatalf("notified = %d for released grant, want 0", notified)
	}
	gotReq, _ := q.GetWorkerMemoryRequest(ctx, reqID)
	if gotReq.AppliedAt != nil || gotReq.State != apigen.WorkerMemoryRequestStateReleased.String() {
		t.Fatalf("gotReq = %+v, want RELEASED with AppliedAt=nil", gotReq)
	}
}
