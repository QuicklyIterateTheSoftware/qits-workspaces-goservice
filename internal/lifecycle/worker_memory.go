package lifecycle

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// workerMemorySettleWindow is how long after a worker is created its container memory stays at fullMb
// so 1-by-1 initial item assignment does not thrash down and back up (qits-5866).
const workerMemorySettleWindow = 2 * time.Minute

// WorkerMemorySnapshot is a worker's live memory state and target breakdown (qits-5869).
type WorkerMemorySnapshot struct {
	InitialMemoryMb  int32
	RuleMemoryMb     int32
	GrantMemoryMb    int32
	TargetMemoryMb   int32
	CurrentMemoryMb  *int32
	UsedMemoryMb     *int32
	Node             *string
	NodeFreeMemoryMb *int32
}

// WorkerMemoryApplyResult is the immediate outcome of attempting live container memory growth for a grant (qits-5869, qits-6148).
type WorkerMemoryApplyResult struct {
	Applied         bool
	ResizeRequested bool
	WaitingForRoom  bool
	CurrentMemoryMb *int32
	TargetMemoryMb  int32
	Reason          string
}

// WorkerMemoryTarget computes the target memory in MiB for a worker given its starting full size,
// floor, step, initial perWorker (n), open work items, and optional memory grant (qits-5866, qits-5869).
func WorkerMemoryTarget(fullMb, floorMb, stepMb, n, open, grantMb int) int {
	if fullMb <= 0 {
		return 0
	}
	if n <= 0 {
		return fullMb
	}
	if floorMb <= 0 {
		floorMb = 4096
	}
	if stepMb <= 0 {
		stepMb = 1024
	}
	floor := min(fullMb, floorMb)
	if open < 0 {
		open = 0
	}
	var rawMb int
	if open > 0 {
		rawMb = int((int64(fullMb)*int64(open) + int64(n) - 1) / int64(n))
	}
	var steppedMb int
	if rawMb > 0 {
		steppedMb = int((int64(rawMb) + int64(stepMb) - 1) / int64(stepMb) * int64(stepMb))
	}
	ruleMb := min(fullMb, max(floor, steppedMb))
	return min(fullMb, max(ruleMb, grantMb))
}

func (s *Service) workerInitialMemoryMb(w store.Worker, ws *store.Workspace) int {
	if w.InitialMemoryMb != nil && *w.InitialMemoryMb > 0 {
		return int(*w.InitialMemoryMb)
	}
	if ws != nil && ws.ContainerMemoryMb != nil && *ws.ContainerMemoryMb > 0 {
		return int(*ws.ContainerMemoryMb)
	}
	return s.Settings.WorkerContainerMemoryMb
}

func (s *Service) workerMemoryBreakdown(ctx context.Context, w store.Worker, ws *store.Workspace) (ruleMb, grantMb, targetMb, initialMb int, err error) {
	fullMb := s.workerInitialMemoryMb(w, ws)
	grant, err := s.q.MaxGrantedMemoryMbByAgent(ctx, w.AgentID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	grantMb = int(grant)
	if w.InitialPerWorker == nil || *w.InitialPerWorker <= 0 {
		return fullMb, grantMb, fullMb, fullMb, nil
	}
	// Startup / initial batch guard: stay at fullMb within the initial settle window
	// or until the worker has had at least one item claimed.
	if s.now().Before(w.CreatedAt.Add(workerMemorySettleWindow)) {
		return fullMb, grantMb, fullMb, fullMb, nil
	}
	hasClaim, err := s.q.HasAnyStandingClaimByAgent(ctx, w.AgentID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !hasClaim {
		return fullMb, grantMb, fullMb, fullMb, nil
	}
	open, err := s.q.CountOpenWorkItemsByAgent(ctx, w.AgentID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	ruleMb = WorkerMemoryTarget(fullMb, s.Settings.WorkerContainerMemoryFloorMb, s.Settings.WorkerContainerMemoryStepMb, int(*w.InitialPerWorker), int(open), 0)
	targetMb = WorkerMemoryTarget(fullMb, s.Settings.WorkerContainerMemoryFloorMb, s.Settings.WorkerContainerMemoryStepMb, int(*w.InitialPerWorker), int(open), grantMb)
	return ruleMb, grantMb, targetMb, fullMb, nil
}

func (s *Service) workerTargetMemoryMb(ctx context.Context, w store.Worker, ws *store.Workspace) (targetMb, initialMb int, err error) {
	_, _, targetMb, initialMb, err = s.workerMemoryBreakdown(ctx, w, ws)
	return targetMb, initialMb, err
}

// workerWorkspaceTargetMb computes the container memory target for a workspace that has live workers.
// For a shared workspace (workersPerWorkspace > 1), it is max(targetMb_i) capped at max(initial_memory_mb_i).
func (s *Service) workerWorkspaceTargetMb(ctx context.Context, workspaceID int64, ws ...*store.Workspace) (targetMb int, isWorker bool, err error) {
	var row *store.Workspace
	if len(ws) > 0 {
		row = ws[0]
	}
	workers, err := s.q.ListLiveWorkersByWorkspace(ctx, workspaceID)
	if err != nil {
		return 0, false, err
	}
	if len(workers) == 0 {
		return 0, false, nil
	}
	var maxTarget, maxInitial int
	for _, w := range workers {
		t, initMb, err := s.workerTargetMemoryMb(ctx, w, row)
		if err != nil {
			return 0, true, err
		}
		maxTarget = max(maxTarget, t)
		maxInitial = max(maxInitial, initMb)
	}
	return min(maxTarget, maxInitial), true, nil
}

// WorkerMemorySnapshot reads the worker's live container memory state and target breakdown (qits-5869).
func (s *Service) WorkerMemorySnapshot(ctx context.Context, agentID uuid.UUID) (WorkerMemorySnapshot, error) {
	w, err := s.q.GetWorker(ctx, agentID)
	if err != nil {
		return WorkerMemorySnapshot{}, err
	}
	var ws *store.Workspace
	if w.WorkspaceID != nil {
		if row, err := s.q.FindActiveWorkspace(ctx, *w.WorkspaceID); err == nil {
			ws = &row
		}
	}
	ruleMb, grantMb, targetMb, initialMb, err := s.workerMemoryBreakdown(ctx, w, ws)
	if err != nil {
		return WorkerMemorySnapshot{}, err
	}
	snap := WorkerMemorySnapshot{
		InitialMemoryMb: int32(initialMb),
		RuleMemoryMb:    int32(ruleMb),
		GrantMemoryMb:   int32(grantMb),
		TargetMemoryMb:  int32(targetMb),
	}
	if ws != nil {
		snap.CurrentMemoryMb = ws.ContainerMemoryMb
		snap.Node = ws.Node
		if s.Containers != nil && ws.ContainerID != nil && ws.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			if c, found, err := s.Containers.GetContainer(ctx, ws.ContainerID.String()); err == nil && found {
				if eff := c.EffectiveMemoryMb(); eff > 0 {
					v := int32(eff)
					snap.CurrentMemoryMb = &v
				}
				if c.MemoryUsedBytes != nil {
					v := int32(*c.MemoryUsedBytes / mib)
					snap.UsedMemoryMb = &v
				}
				if c.Node.Target != "" {
					n := c.Node.Target
					snap.Node = &n
				}
				if room, err := s.measure(ctx, ws); err == nil && c.Node.Target != "" {
					r := room.room(s, c.Node.Target)
					var freeBytes int64
					if r.room != nil {
						freeBytes = *r.room
					} else {
						freeBytes = r.free
					}
					if freeBytes < 0 {
						freeBytes = 0
					}
					v := int32(freeBytes / mib)
					snap.NodeFreeMemoryMb = &v
				}
			}
		}
	}
	return snap, nil
}

// ApplyWorkerMemoryGrant attempts to raise a running worker container's memory limit live
// without restarting it or evicting other containers (qits-5869).
func (s *Service) ApplyWorkerMemoryGrant(ctx context.Context, workspaceID int64) (WorkerMemoryApplyResult, error) {
	if s.Containers == nil {
		return WorkerMemoryApplyResult{Applied: false, Reason: "nodes-control is not configured for live memory resize"}, nil
	}
	row, err := s.q.FindActiveWorkspace(ctx, workspaceID)
	if err != nil {
		return WorkerMemoryApplyResult{Applied: false, Reason: "worker has no active workspace"}, nil
	}
	targetMb, isWorker, err := s.workerWorkspaceTargetMb(ctx, row.ID, &row)
	if err != nil {
		return WorkerMemoryApplyResult{}, err
	}
	if !isWorker || targetMb <= 0 {
		return WorkerMemoryApplyResult{Applied: false, Reason: "workspace has no live worker target"}, nil
	}
	if row.ContainerID == nil || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return WorkerMemoryApplyResult{
			Applied:         false,
			CurrentMemoryMb: row.ContainerMemoryMb,
			TargetMemoryMb:  int32(targetMb),
			Reason:          "container is not running on a node",
		}, nil
	}
	c, found, err := s.Containers.GetContainer(ctx, row.ContainerID.String())
	if err != nil {
		return WorkerMemoryApplyResult{
			Applied:         false,
			CurrentMemoryMb: row.ContainerMemoryMb,
			TargetMemoryMb:  int32(targetMb),
			Reason:          err.Error(),
		}, nil
	}
	if !found || c.State != nodescontrol.StateRunning || c.Wanted != "running" {
		return WorkerMemoryApplyResult{
			Applied:         false,
			CurrentMemoryMb: row.ContainerMemoryMb,
			TargetMemoryMb:  int32(targetMb),
			Reason:          "container is not running",
		}, nil
	}
	inForceMb, hasInForce := c.InForceMemoryMb()
	var currentPtr *int32
	if hasInForce {
		v := int32(inForceMb)
		currentPtr = &v
	}
	if targetMb <= c.MemoryMb {
		s.persistWorkerContainerMemory(ctx, row, c, targetMb)
		if hasInForce && inForceMb >= targetMb {
			return WorkerMemoryApplyResult{
				Applied:         true,
				CurrentMemoryMb: currentPtr,
				TargetMemoryMb:  int32(targetMb),
			}, nil
		}
		return WorkerMemoryApplyResult{
			Applied:         false,
			ResizeRequested: true,
			CurrentMemoryMb: currentPtr,
			TargetMemoryMb:  int32(targetMb),
		}, nil
	}

	var res WorkerMemoryApplyResult
	res.CurrentMemoryMb = currentPtr
	res.TargetMemoryMb = int32(targetMb)
	observed := c
	delta := int64(targetMb-c.MemoryMb) * mib
	err = s.lockedNode(ctx, c.Node.Target, func(*store.Queries) error {
		room, err := s.measure(ctx, &row)
		if err != nil {
			res.Reason = err.Error()
			return nil
		}
		r := room.room(s, c.Node.Target)
		if (r.unfit != "" && r.closed == nil) || r.forTheDesk(delta) || (r.claim.desks > 0 && !r.fits(delta)) {
			res.WaitingForRoom = true
			res.Reason = "node lacks free room or reserves memory for the desk"
			return nil
		}
		updated, err := s.Containers.PutContainerMemory(ctx, c.ID, targetMb)
		if err != nil {
			if nodescontrol.Is(err, nodescontrol.CodeNoSpace) || nodescontrol.Is(err, nodescontrol.CodeNodeUnfit) {
				res.WaitingForRoom = true
				res.Reason = err.Error()
				return nil
			}
			res.Reason = err.Error()
			return nil
		}
		observed = updated
		newInForce, ok := updated.InForceMemoryMb()
		if ok {
			v := int32(newInForce)
			res.CurrentMemoryMb = &v
			if newInForce >= targetMb {
				res.Applied = true
			} else {
				res.ResizeRequested = true
			}
		} else {
			res.CurrentMemoryMb = nil
			res.ResizeRequested = true
		}
		s.log().Info("requested worker container memory raise for grant", "workspace", row.ID, "container", c.ID,
			"fromMb", c.MemoryMb, "targetMb", targetMb, "inForceMb", newInForce, "applied", res.Applied)
		return nil
	})
	if err != nil {
		return WorkerMemoryApplyResult{}, err
	}
	if res.WaitingForRoom {
		s.preemptStandbyOnNode(ctx, c.Node.Target, "worker memory grant for workspace "+row.WorkspaceID)
	}
	s.persistWorkerContainerMemory(ctx, row, observed, targetMb)
	return res, nil
}

// ReconcileWorkerMemory reconciles the live container memory limit of a single worker workspace.
// Called after claim or status changes so memory adjusts promptly without waiting for the next sweep.
func (s *Service) ReconcileWorkerMemory(ctx context.Context, workspaceID int64) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	row, err := s.q.FindActiveWorkspace(ctx, workspaceID)
	if err != nil || row.ContainerID == nil || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return
	}
	c, found, err := s.Containers.GetContainer(ctx, row.ContainerID.String())
	if err != nil || !found {
		return
	}
	s.reconcileWorkerContainerMemory(ctx, row, c)
}

// reconcileWorkerContainerMemory compares a running worker container's memory limit with its present
// target, requests a live resize when needed, and records observed memory state on the workspace row.
func (s *Service) reconcileWorkerContainerMemory(ctx context.Context, row store.Workspace, c nodescontrol.Container) {
	if s.Containers == nil || row.Status != apigen.WorkspaceStatusActive.String() ||
		c.State != nodescontrol.StateRunning || c.Wanted != "running" {
		return
	}
	targetMb, isWorker, err := s.workerWorkspaceTargetMb(ctx, row.ID, &row)
	if err != nil {
		s.log().Warn("could not compute worker memory target", "workspace", row.ID, "error", err)
		return
	}
	if !isWorker || targetMb <= 0 {
		return
	}
	observed := c
	switch {
	case targetMb < c.MemoryMb:
		updated, err := s.Containers.PutContainerMemory(ctx, c.ID, targetMb)
		if err != nil {
			s.log().Warn("could not lower worker container memory; will retry", "workspace", row.ID, "container", c.ID,
				"fromMb", c.MemoryMb, "targetMb", targetMb, "error", err)
		} else {
			observed = updated
			s.log().Info("lowered worker container memory target", "workspace", row.ID, "container", c.ID,
				"fromMb", c.MemoryMb, "targetMb", targetMb, "inForceMb", updated.EffectiveMemoryMb())
		}
	case targetMb > c.MemoryMb:
		delta := int64(targetMb-c.MemoryMb) * mib
		preempt := false
		err := s.lockedNode(ctx, c.Node.Target, func(*store.Queries) error {
			room, err := s.measure(ctx, &row)
			if err != nil {
				return err
			}
			r := room.room(s, c.Node.Target)
			// A container that runs gets more memory also while its node is in maintenance: nodes-control tells whether there is some.
			if r.unfit != "" && r.closed == nil || r.forTheDesk(delta) || (r.claim.desks > 0 && !r.fits(delta)) {
				if r.unfit == "" {
					preempt = true
				}
				s.log().Debug("deferring worker container memory raise: node unfit or reserved for desk",
					"workspace", row.ID, "container", c.ID, "node", c.Node.Target, "fromMb", c.MemoryMb, "targetMb", targetMb)
				return nil
			}
			updated, err := s.Containers.PutContainerMemory(ctx, c.ID, targetMb)
			if err != nil {
				if nodescontrol.Is(err, nodescontrol.CodeNoSpace) || nodescontrol.Is(err, nodescontrol.CodeNodeUnfit) {
					if nodescontrol.Is(err, nodescontrol.CodeNoSpace) {
						preempt = true
					}
					s.log().Debug("deferring worker container memory raise: node lacks room",
						"workspace", row.ID, "container", c.ID, "node", c.Node.Target, "fromMb", c.MemoryMb, "targetMb", targetMb, "error", err)
					return nil
				}
				return err
			}
			observed = updated
			s.log().Info("raised worker container memory", "workspace", row.ID, "container", c.ID,
				"fromMb", c.MemoryMb, "targetMb", targetMb, "inForceMb", updated.EffectiveMemoryMb())
			return nil
		})
		if preempt {
			s.preemptStandbyOnNode(ctx, c.Node.Target, "worker memory raise for workspace "+row.WorkspaceID)
		}
		if err != nil {
			s.log().Warn("could not raise worker container memory; will retry", "workspace", row.ID, "container", c.ID,
				"fromMb", c.MemoryMb, "targetMb", targetMb, "error", err)
		}
	}

	s.persistWorkerContainerMemory(ctx, row, observed, targetMb)
	s.settlePendingMemoryGrants(ctx, row.ID, observed)
}

func (s *Service) persistWorkerContainerMemory(ctx context.Context, row store.Workspace, observed nodescontrol.Container, targetMb int) {
	memMb := int32(observed.EffectiveMemoryMb())
	target := int32(targetMb)
	var waits *string
	if observed.MemoryWaits != nil && strings.TrimSpace(observed.MemoryWaits.Reason) != "" {
		r := strings.TrimSpace(observed.MemoryWaits.Reason)
		waits = &r
	}
	if sameInt32(row.ContainerMemoryMb, &memMb) && sameInt32(row.ContainerMemoryTargetMb, &target) && deref(row.ContainerMemoryWaits) == deref(waits) {
		return
	}
	if err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if err != nil || w.Status != apigen.WorkspaceStatusActive.String() {
			return err
		}
		w.ContainerMemoryMb = &memMb
		w.ContainerMemoryTargetMb = &target
		w.ContainerMemoryWaits = waits
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	}); err != nil {
		s.log().Warn("could not persist worker container memory state", "workspace", row.ID, "error", err)
	}
}

func (s *Service) settlePendingMemoryGrants(ctx context.Context, workspaceID int64, observed nodescontrol.Container) {
	inForceMb, ok := observed.InForceMemoryMb()
	if !ok {
		return
	}
	pending, err := s.q.ListUnappliedWorkerMemoryRequestsByWorkspace(ctx, workspaceID)
	if err != nil || len(pending) == 0 {
		return
	}
	now := s.now().Truncate(time.Microsecond)
	for _, req := range pending {
		if req.GrantedMb == nil || inForceMb < int(*req.GrantedMb) {
			continue
		}
		var updated store.WorkerMemoryRequest
		settled := false
		if err := s.tx(ctx, func(q *store.Queries) error {
			locked, err := q.LockWorkerMemoryRequest(ctx, req.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil || locked.State != apigen.WorkerMemoryRequestStateGranted.String() || locked.AppliedAt != nil {
				return err
			}
			updated, err = q.MarkWorkerMemoryRequestApplied(ctx, store.MarkWorkerMemoryRequestAppliedParams{
				ID:        locked.ID,
				AppliedAt: &now,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err == nil {
				settled = true
			}
			return err
		}); err != nil {
			s.log().Warn("could not mark worker memory grant applied", "request", req.ID, "error", err)
			continue
		}
		if settled && s.OnWorkerMemoryApplied != nil {
			s.OnWorkerMemoryApplied(ctx, updated, inForceMb)
		}
	}
}

func sameInt32(a, b *int32) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
