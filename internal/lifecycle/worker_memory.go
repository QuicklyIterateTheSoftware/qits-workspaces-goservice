package lifecycle

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// workerMemorySettleWindow is how long after a worker is created its container memory stays at fullMb
// so 1-by-1 initial item assignment does not thrash down and back up (qits-5866).
const workerMemorySettleWindow = 2 * time.Minute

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

func (s *Service) workerTargetMemoryMb(ctx context.Context, w store.Worker) (targetMb, initialMb int, err error) {
	fullMb := s.Settings.WorkerContainerMemoryMb
	if w.InitialMemoryMb != nil && *w.InitialMemoryMb > 0 {
		fullMb = int(*w.InitialMemoryMb)
	}
	if w.InitialPerWorker == nil || *w.InitialPerWorker <= 0 {
		return fullMb, fullMb, nil
	}
	// Startup / initial batch guard: stay at fullMb within the initial settle window
	// or until the worker has had at least one item claimed.
	if s.now().Before(w.CreatedAt.Add(workerMemorySettleWindow)) {
		return fullMb, fullMb, nil
	}
	hasClaim, err := s.q.HasAnyStandingClaimByAgent(ctx, w.AgentID)
	if err != nil {
		return 0, 0, err
	}
	if !hasClaim {
		return fullMb, fullMb, nil
	}
	open, err := s.q.CountOpenWorkItemsByAgent(ctx, w.AgentID)
	if err != nil {
		return 0, 0, err
	}
	target := WorkerMemoryTarget(fullMb, s.Settings.WorkerContainerMemoryFloorMb, s.Settings.WorkerContainerMemoryStepMb, int(*w.InitialPerWorker), int(open), 0)
	return target, fullMb, nil
}

// workerWorkspaceTargetMb computes the container memory target for a workspace that has live workers.
// For a shared workspace (workersPerWorkspace > 1), it is max(targetMb_i) capped at max(initial_memory_mb_i).
func (s *Service) workerWorkspaceTargetMb(ctx context.Context, workspaceID int64) (targetMb int, isWorker bool, err error) {
	workers, err := s.q.ListLiveWorkersByWorkspace(ctx, workspaceID)
	if err != nil {
		return 0, false, err
	}
	if len(workers) == 0 {
		return 0, false, nil
	}
	var maxTarget, maxInitial int
	for _, w := range workers {
		t, initMb, err := s.workerTargetMemoryMb(ctx, w)
		if err != nil {
			return 0, true, err
		}
		maxTarget = max(maxTarget, t)
		maxInitial = max(maxInitial, initMb)
	}
	return min(maxTarget, maxInitial), true, nil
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
	targetMb, isWorker, err := s.workerWorkspaceTargetMb(ctx, row.ID)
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
		err := s.lockedNode(ctx, c.Node.Target, func(*store.Queries) error {
			room, err := s.measure(ctx, &row)
			if err != nil {
				return err
			}
			r := room.room(s, c.Node.Target)
			// A container that runs gets more memory also while its node is in maintenance: nodes-control tells whether there is some.
			if r.unfit != "" && r.closed == nil || r.forTheDesk(delta) || (r.claim.desks > 0 && !r.fits(delta)) {
				s.log().Debug("deferring worker container memory raise: node unfit or reserved for desk",
					"workspace", row.ID, "container", c.ID, "node", c.Node.Target, "fromMb", c.MemoryMb, "targetMb", targetMb)
				return nil
			}
			updated, err := s.Containers.PutContainerMemory(ctx, c.ID, targetMb)
			if err != nil {
				if nodescontrol.Is(err, nodescontrol.CodeNoSpace) || nodescontrol.Is(err, nodescontrol.CodeNodeUnfit) {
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
		if err != nil {
			s.log().Warn("could not raise worker container memory; will retry", "workspace", row.ID, "container", c.ID,
				"fromMb", c.MemoryMb, "targetMb", targetMb, "error", err)
		}
	}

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

func sameInt32(a, b *int32) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
