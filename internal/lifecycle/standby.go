package lifecycle

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Warm standby empty workspace pool on cluster nodes (qits-6193).
//
// Maintains at most one ACTIVE standby workspace (standby = true, home = "nodes") on a healthy
// placement node for the platform wrapper repository (qits/qits-qits) so new node-hosted ad-hoc
// agents and workers can claim a pre-filled, daemon-connected container immediately with a live
// PutContainerMemory resize and zero container restart.

const (
	// standbyDisconnectGrace is how long a RUNNING standby may stay without a connected daemon
	// (and how long after service start reconnects are waited out) before being replaced.
	standbyDisconnectGrace = time.Minute
	// standbyUnhealthyGrace is how long a standby's node may report NODE_AWAY or non-current
	// resources before the standby is discarded and replaced elsewhere.
	standbyUnhealthyGrace = time.Minute
	// standbyPreemptCooldown is how long a node is avoided for standby replenishment after a
	// standby on that node was preempted due to memory pressure.
	standbyPreemptCooldown = 2 * time.Minute
)

var standbyBackoffSteps = []time.Duration{
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
}

type standbyState struct {
	backoffCount      int
	backoffUntil      time.Time
	lastImage         string
	disconnectedSince map[int64]time.Time
	unhealthySince    map[int64]time.Time
	nodeCooldown      map[string]time.Time
}

func newStandbyState() standbyState {
	return standbyState{
		disconnectedSince: map[int64]time.Time{},
		unhealthySince:    map[int64]time.Time{},
		nodeCooldown:      map[string]time.Time{},
	}
}

func (s *Service) standbyMemoryMb() int {
	if s.Settings.StandbyContainerMemoryMb > 0 {
		return s.Settings.StandbyContainerMemoryMb
	}
	return 1024
}

func (s *Service) standbyRequiredHeadroomMb() int {
	return max(s.standbyMemoryMb(), s.Settings.ContainerMemoryMb)
}

func (s *Service) wakeStandby() {
	select {
	case s.standbyWake <- struct{}{}:
	default:
	}
}

func (s *Service) runStandby(ctx context.Context) {
	interval := s.Settings.StandbyReconcile
	if interval <= 0 {
		return
	}
	for ctx.Err() == nil {
		s.ReconcileStandby(ctx)
		t := time.NewTimer(interval)
		select {
		case <-ctx.Done():
		case <-s.standbyWake:
		case <-t.C:
		}
		t.Stop()
	}
}

func (s *Service) resetStandbyBackoff() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.standby.backoffCount = 0
	s.standby.backoffUntil = time.Time{}
}

func (s *Service) advanceStandbyBackoff() {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := min(s.standby.backoffCount, len(standbyBackoffSteps)-1)
	s.standby.backoffCount++
	s.standby.backoffUntil = s.now().Add(standbyBackoffSteps[idx])
}

func (s *Service) standbyInBackoff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.standby.backoffUntil.IsZero() && s.now().Before(s.standby.backoffUntil)
}

func (s *Service) standbyNodeCooledDown(node string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.standby.nodeCooldown[node]
	if !ok {
		return false
	}
	if !s.now().Before(until) {
		delete(s.standby.nodeCooldown, node)
		return false
	}
	return true
}

func (s *Service) setStandbyNodeCooldown(node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.standby.nodeCooldown[node] = s.now().Add(standbyPreemptCooldown)
}

func (s *Service) clearStandbyTracking(rowID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.standby.disconnectedSince, rowID)
	delete(s.standby.unhealthySince, rowID)
}

func isUniqueConstraint(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && (constraint == "" || pgErr.ConstraintName == constraint)
}

// ReconcileStandby maintains one warm standby empty workspace on a healthy placement node.
// It discards disabled/outdated/unhealthy/maintenance/unlisted standbys and provisions a fresh one
// when healthy placement headroom is available and no real workspace is waiting to start.
func (s *Service) ReconcileStandby(ctx context.Context) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	s.standbyLock.Lock()
	defer s.standbyLock.Unlock()

	wantImage := strings.TrimSpace(s.Settings.ImageVersion)
	s.mu.Lock()
	if s.standby.lastImage != "" && s.standby.lastImage != wantImage {
		s.standby.backoffCount = 0
		s.standby.backoffUntil = time.Time{}
	}
	s.standby.lastImage = wantImage
	s.mu.Unlock()

	listed, err := s.q.ListPlacementNodes(ctx)
	if err != nil {
		s.log().Warn("could not read placement nodes during standby reconcile", "error", err)
		return
	}
	existing, err := s.q.FindActiveStandbyWorkspace(ctx)
	hasExisting := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log().Warn("could not read active standby workspace during reconcile", "error", err)
		return
	}

	if !s.Settings.StandbyEnabled || len(listed) == 0 {
		if hasExisting {
			if _, err := s.discardStandby(ctx, existing, "Standby pool is disabled or has no placement nodes."); err != nil {
				s.log().Warn("could not discard standby workspace while pool disabled", "workspace", existing.ID, "error", err)
			}
		}
		return
	}

	if hasExisting {
		reprovision, err := s.inspectStandby(ctx, existing, listed, wantImage)
		if err != nil {
			s.log().Warn("could not inspect active standby workspace", "workspace", existing.ID, "error", err)
			return
		}
		if !reprovision {
			return
		}
	}

	s.provisionStandby(ctx)
}

// inspectStandby checks an existing active standby workspace. It returns reprovision=true when
// the existing standby was discarded for image rotation, node maintenance/unlisting/unhealthiness,
// or daemon disconnect and a replacement should be provisioned immediately.
func (s *Service) inspectStandby(ctx context.Context, existing store.Workspace, listed []store.PlacementNode, wantImage string) (reprovision bool, err error) {
	if s.StartsNow(existing) {
		return false, nil
	}
	liveAgents, err := s.q.ListLiveAgentsByWorkspace(ctx, existing.ID)
	if err != nil {
		return false, err
	}
	if len(liveAgents) > 0 {
		s.log().Warn("standby workspace unexpectedly has live agents; leaving it alone", "workspace", existing.ID, "agents", len(liveAgents))
		return false, nil
	}

	if existing.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() ||
		(existing.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && existing.CommissionedTokenID == nil) {
		discarded, err := s.discardStandby(ctx, existing, "Standby workspace failed or stopped; replacing after backoff.")
		if err != nil {
			return false, err
		}
		if discarded {
			s.advanceStandbyBackoff()
		}
		return false, nil
	}

	now := s.now()
	if existing.Node != nil && *existing.Node != "" {
		node := *existing.Node
		allNodes := len(listed) == 1 && listed[0].Name == AllNodes
		if !allNodes && !slices.ContainsFunc(listed, func(p store.PlacementNode) bool { return p.Name == node }) {
			discarded, err := s.discardStandby(ctx, existing, "Standby node "+node+" is no longer in placement_node; replacing.")
			if discarded {
				s.resetStandbyBackoff()
			}
			return discarded, err
		}
		if isStoppedByMaintenance(existing) {
			discarded, err := s.discardStandby(ctx, existing, "Standby node "+node+" entered maintenance; replacing.")
			if discarded {
				s.resetStandbyBackoff()
			}
			return discarded, err
		}
		known, err := s.Containers.ListNodes(ctx)
		if err != nil {
			s.log().Debug("could not list nodes during standby reconcile; leaving standby alone", "workspace", existing.ID, "error", err)
			return false, nil
		}
		ni := slices.IndexFunc(known, func(n nodescontrol.Node) bool { return n.Target == node })
		if ni >= 0 && known[ni].Maintenance != nil {
			discarded, err := s.discardStandby(ctx, existing, "Standby node "+node+" entered maintenance; replacing.")
			if discarded {
				s.resetStandbyBackoff()
			}
			return discarded, err
		}
		resources, resErr := s.Containers.ListResources(ctx)
		unhealthy := saysNodeAway(existing) || ni < 0 || !known[ni].Capabilities.Docker
		if !unhealthy && resErr == nil {
			ri := slices.IndexFunc(resources, func(r nodescontrol.Resources) bool { return r.Target == node })
			unhealthy = ri < 0 || resources[ri].State != "current"
		}
		if unhealthy {
			s.mu.Lock()
			since, ok := s.standby.unhealthySince[existing.ID]
			if !ok {
				since = now
				s.standby.unhealthySince[existing.ID] = now
			}
			s.mu.Unlock()
			if !now.Before(since.Add(standbyUnhealthyGrace)) {
				discarded, err := s.discardStandby(ctx, existing, "Standby node "+node+" is away or unhealthy past grace; replacing.")
				if discarded {
					s.resetStandbyBackoff()
				}
				return discarded, err
			}
			return false, nil
		}
		s.mu.Lock()
		delete(s.standby.unhealthySince, existing.ID)
		s.mu.Unlock()
	}

	if existing.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return false, nil
	}

	info, connected := s.Registry.Info(existing.ID)
	if connected {
		s.mu.Lock()
		delete(s.standby.disconnectedSince, existing.ID)
		s.mu.Unlock()
		s.resetStandbyBackoff()
		if wantImage != "" && info.Version != "" && info.Version != wantImage {
			discarded, err := s.discardStandby(ctx, existing, "Standby workspace runs outdated image "+info.Version+" (want "+wantImage+"); replacing.")
			if discarded {
				s.resetStandbyBackoff()
			}
			return discarded, err
		}
		return false, nil
	}

	// RUNNING with daemon disconnected: allow ordinary service restarts 1m for reconnect before churning.
	if now.Sub(s.began) < standbyDisconnectGrace {
		return false, nil
	}
	s.mu.Lock()
	since, ok := s.standby.disconnectedSince[existing.ID]
	if !ok {
		since = now
		s.standby.disconnectedSince[existing.ID] = now
	}
	s.mu.Unlock()
	if !now.Before(since.Add(standbyDisconnectGrace)) {
		discarded, err := s.discardStandby(ctx, existing, "Standby workspace daemon remained disconnected past grace; replacing.")
		return discarded, err
	}
	return false, nil
}

func (s *Service) resolveStandbyRepo(ctx context.Context) (RepositoryWithProject, bool, error) {
	if s.FillProjects == nil || s.Repositories == nil {
		return RepositoryWithProject{}, false, nil
	}
	projects, err := s.FillProjects(ctx)
	if err != nil {
		return RepositoryWithProject{}, false, err
	}
	var wrapper string
	for _, p := range projects {
		if strings.EqualFold(strings.TrimSpace(p.Slug), PlatformProject) && strings.TrimSpace(p.Wrapper) != "" {
			wrapper = strings.TrimSpace(p.Wrapper)
			break
		}
	}
	if wrapper == "" {
		return RepositoryWithProject{}, false, nil
	}
	repo, found, err := s.Repositories.FindWithProject(ctx, PlatformProject+"/"+wrapper)
	if err != nil || !found {
		return RepositoryWithProject{}, false, err
	}
	if !hasWrapper(projects, repo) {
		return RepositoryWithProject{}, false, nil
	}
	return repo, true, nil
}

func (s *Service) provisionStandby(ctx context.Context) {
	if s.standbyInBackoff() {
		return
	}
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.log().Warn("could not list active workspaces before provisioning standby", "error", err)
		return
	}
	for _, w := range slots {
		if !w.Standby && waitsToStart(w) {
			return
		}
	}
	repo, found, err := s.resolveStandbyRepo(ctx)
	if err != nil {
		s.log().Debug("could not resolve platform wrapper repository for standby; will retry", "error", err)
		return
	}
	if !found {
		return
	}

	cands, _, err := s.candidates(ctx, store.Workspace{})
	if err != nil || len(cands) == 0 {
		return
	}
	room, err := s.measure(ctx, nil)
	if err != nil {
		return
	}
	need := int64(s.standbyRequiredHeadroomMb()) * mib
	eligible := false
	for _, c := range cands {
		node := c.node.Target
		if s.standbyNodeCooledDown(node) || !c.node.Capabilities.Docker || c.node.Maintenance != nil {
			continue
		}
		if s.whyNotFilled(room, c.node) != nil {
			continue
		}
		r := room.room(s, node)
		if r.unfit == "" && r.claim.who == "" && r.fits(need) {
			eligible = true
			break
		}
	}
	if !eligible {
		return
	}

	r := repo.Ref()
	project, name := r.Names()
	var row store.Workspace
	inserted := false
	err = s.tx(ctx, func(q *store.Queries) error {
		var err error
		row, err = q.InsertStandbySlot(ctx, store.InsertStandbySlotParams{
			RepositoryID:      r.RepositoryID,
			RepositoryProject: project,
			RepositoryName:    name,
		})
		if isUniqueConstraint(err, "uq_workspace_active_standby") {
			return nil
		}
		if err != nil {
			return err
		}
		inserted = true
		return s.recordEvent(ctx, q, row.ID, apigen.WorkspaceEventTypeCreated.String())
	})
	if err != nil {
		s.log().Warn("could not insert warm standby workspace row", "error", err)
		return
	}
	if !inserted {
		return
	}
	s.log().Info("provisioning warm standby workspace", "workspace", row.ID, "memoryMb", s.standbyMemoryMb())
	if _, err := s.beginStart(ctx, row, false); err != nil {
		s.log().Info("warm standby workspace could not start; discarding with backoff", "workspace", row.ID, "error", err)
		if current, readErr := s.q.GetWorkspace(ctx, row.ID); readErr == nil &&
			!s.StartsNow(current) && !live(current.RuntimeStatus) && current.Status == apigen.WorkspaceStatusActive.String() && current.Standby {
			if discarded, _ := s.discardStandby(ctx, current, "Standby workspace start failed: "+err.Error()); discarded {
				s.advanceStandbyBackoff()
			}
		}
	}
}

func (s *Service) discardStandby(ctx context.Context, row store.Workspace, result string) (bool, error) {
	var token string
	var abandoned store.Workspace
	discarded := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() || !w.Standby {
			return nil
		}
		liveAgents, err := q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err != nil {
			return err
		}
		if len(liveAgents) > 0 {
			return nil
		}
		token = clearToken(&w)
		clearRecreate(&w)
		now := s.now().UTC()
		w.Status = apigen.WorkspaceStatusAbandoned.String()
		w.ResolvedAt = &now
		w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
		w.QueuedAt = nil
		if strings.TrimSpace(result) != "" {
			w.Result = &result
		}
		if _, err := q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
			return err
		}
		if err := s.recordEvent(ctx, q, w.ID, apigen.WorkspaceEventTypeAbandoned.String()); err != nil {
			return err
		}
		abandoned = w
		discarded = true
		return nil
	})
	if err != nil || !discarded {
		return false, err
	}
	s.clearStandbyTracking(abandoned.ID)
	s.Tokens.Delete(ctx, token)
	s.releaseFromTarget(ctx, abandoned)
	s.Registry.Drop(abandoned.ID)
	if s.OnResolved != nil {
		s.OnResolved(ctx, abandoned.ID)
	}
	s.changedHint(abandoned.Repository().Key(), abandoned.ID)
	s.log().Info("discarded warm standby workspace", "workspace", abandoned.ID, "node", deref(abandoned.Node), "reason", result)
	return true, nil
}

// preemptStandbyOnNode discards an unclaimed standby workspace on node to free its memory
// when a real workspace placement or worker memory raise hits no-space, and applies a 2m
// cooldown before replenishing on that node. Must NOT be called while holding placeLock/lockedNode.
func (s *Service) preemptStandbyOnNode(ctx context.Context, node, why string) bool {
	if s.Containers == nil || strings.TrimSpace(node) == "" {
		return false
	}
	standby, err := s.q.FindActiveStandbyWorkspace(ctx)
	if err != nil || !standby.Standby || standby.Status != apigen.WorkspaceStatusActive.String() || deref(standby.Node) != node {
		return false
	}
	discarded, err := s.discardStandby(ctx, standby, "Preempted on node "+node+" due to memory pressure: "+why)
	if err != nil {
		s.log().Warn("could not preempt warm standby workspace on memory pressure", "workspace", standby.ID, "node", node, "error", err)
		return false
	}
	if !discarded {
		return false
	}
	s.setStandbyNodeCooldown(node)
	s.log().Info("preempted warm standby workspace to free memory", "workspace", standby.ID, "node", node, "why", why)
	s.wakeStandby()
	return true
}

func (s *Service) standbyClaimable(w store.Workspace, repo store.Repository) bool {
	if w.Status != apigen.WorkspaceStatusActive.String() || !w.Standby ||
		w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() ||
		!isNodeHome(w) || w.ContainerID == nil || w.Node == nil || *w.Node == "" ||
		isStoppedByMaintenance(w) || saysNodeAway(w) {
		return false
	}
	if !w.Repository().Is(repo) {
		return false
	}
	info, connected := s.Registry.Info(w.ID)
	if !connected {
		return false
	}
	if want := strings.TrimSpace(s.Settings.ImageVersion); want != "" && (info.Version == "" || info.Version != want) {
		return false
	}
	return true
}

func (s *Service) standbyResizeFits(room measured, node string, targetMb int) bool {
	need := int64(targetMb) * mib
	if !room.applies(node) && room.ownNode == node {
		need = max(need-room.ownUsed, 0)
	}
	r := room.room(s, node)
	return r.unfit == "" && r.fits(need)
}

// ClaimStandbyForAdhoc atomically claims the warm standby empty workspace for a new node-hosted
// non-admin ad-hoc agent, resizing its container memory live to ContainerMemoryMb without restart
// and triggering immediate standby replenishment. Returns claimed=false when no eligible warm
// standby exists or the live memory resize cannot fit, allowing a clean fallback.
func (s *Service) ClaimStandbyForAdhoc(ctx context.Context, repositoryID, leader string) (store.Workspace, bool, error) {
	if !s.Settings.StandbyEnabled || s.Containers == nil {
		return store.Workspace{}, false, nil
	}
	repo, err := s.requireRepository(ctx, repositoryID)
	if err != nil {
		return store.Workspace{}, false, nil
	}
	wantRepo := refOf(repo, repositoryID)
	standby, err := s.q.FindActiveStandbyWorkspace(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Workspace{}, false, nil
	}
	if err != nil {
		return store.Workspace{}, false, err
	}
	if !s.standbyClaimable(standby, wantRepo) {
		return store.Workspace{}, false, nil
	}

	node := *standby.Node
	targetMb := s.Settings.ContainerMemoryMb
	var promoted store.Workspace
	claimed := false
	resizedContainerID := ""

	err = s.lockedNode(ctx, node, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, standby.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !s.standbyClaimable(w, wantRepo) || deref(w.Node) != node {
			return nil
		}
		liveAgents, err := q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err != nil {
			return err
		}
		if len(liveAgents) > 0 {
			return nil
		}
		room, err := s.measure(ctx, &w)
		if err != nil {
			s.log().Debug("could not measure node room for standby ad-hoc claim; falling back", "workspace", w.ID, "node", node, "error", err)
			return nil
		}
		if !s.standbyResizeFits(room, node, targetMb) {
			s.log().Info("standby node lacks room for ad-hoc memory resize; falling back", "workspace", w.ID, "node", node, "targetMb", targetMb)
			return nil
		}
		updated, err := s.Containers.PutContainerMemory(ctx, w.ContainerID.String(), targetMb)
		if err != nil {
			s.log().Info("could not resize standby container memory for ad-hoc claim; falling back", "workspace", w.ID, "node", node, "targetMb", targetMb, "error", err)
			return nil
		}
		resizedContainerID = w.ContainerID.String()
		memMb := int32(updated.EffectiveMemoryMb())
		if memMb <= 0 {
			memMb = int32(targetMb)
		}
		promoted, err = q.PromoteStandbyToAdhoc(ctx, store.PromoteStandbyToAdhocParams{
			ID:       w.ID,
			Leader:   leader,
			MemoryMb: memMb,
			TargetMb: int32(targetMb),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil || !claimed {
		if resizedContainerID != "" {
			if _, revErr := s.Containers.PutContainerMemory(context.WithoutCancel(ctx), resizedContainerID, s.standbyMemoryMb()); revErr != nil {
				s.log().Warn("could not revert standby container memory after failed ad-hoc claim", "container", resizedContainerID, "error", revErr)
			}
		}
		return store.Workspace{}, false, err
	}

	s.clearStandbyTracking(promoted.ID)
	s.changedHint(promoted.Repository().Key(), promoted.ID)
	s.wakeStandby()
	s.log().Info("claimed warm standby workspace for ad-hoc agent", "workspace", promoted.ID, "node", node, "leader", leader, "memoryMb", targetMb)
	return promoted, true, nil
}

// claimStandbyForWorker atomically claims the warm standby empty workspace for a new worker using
// consistent lock order (lockedNode -> LockWorkspace -> LockWorkersMovingWith), resizing container
// memory live to WorkerContainerMemoryMb without restart and triggering immediate replenishment.
func (s *Service) claimStandbyForWorker(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, bool, error) {
	if !s.Settings.StandbyEnabled || s.Containers == nil {
		return store.Workspace{}, false, nil
	}
	repo, err := s.requireRepository(ctx, repositoryID)
	if err != nil {
		return store.Workspace{}, false, err
	}
	wantRepo := refOf(repo, repositoryID)
	standby, err := s.q.FindActiveStandbyWorkspace(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Workspace{}, false, nil
	}
	if err != nil {
		return store.Workspace{}, false, err
	}
	if !s.standbyClaimable(standby, wantRepo) {
		return store.Workspace{}, false, nil
	}

	node := *standby.Node
	var promoted store.Workspace
	claimed := false
	resizedContainerID := ""
	targetMb := s.Settings.WorkerContainerMemoryMb

	err = s.lockedNode(ctx, node, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, standby.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !s.standbyClaimable(w, wantRepo) || deref(w.Node) != node {
			return nil
		}
		liveAgents, err := q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err != nil {
			return err
		}
		if len(liveAgents) > 0 {
			return nil
		}
		moving, err := q.LockWorkersMovingWith(ctx, worker)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(moving, func(mw store.Worker) bool { return mw.AgentID == worker })
		if i < 0 {
			return pgx.ErrNoRows
		}
		wRow := moving[i]
		if wRow.EndingAt != nil {
			return errors.New("the worker is being ended")
		}
		if wRow.WorkspaceID != nil {
			if _, err := q.FindActiveWorkspace(ctx, *wRow.WorkspaceID); err == nil {
				return errors.New("the worker has a workspace by now")
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		for _, m := range moving {
			if mb := s.workerInitialMemoryMb(m, nil); mb > targetMb {
				targetMb = mb
			}
		}
		room, err := s.measure(ctx, &w)
		if err != nil {
			s.log().Debug("could not measure node room for standby worker claim; falling back", "workspace", w.ID, "node", node, "error", err)
			return nil
		}
		if !s.standbyResizeFits(room, node, targetMb) {
			s.log().Info("standby node lacks room for worker memory resize; falling back", "workspace", w.ID, "node", node, "targetMb", targetMb)
			return nil
		}
		updated, err := s.Containers.PutContainerMemory(ctx, w.ContainerID.String(), targetMb)
		if err != nil {
			s.log().Info("could not resize standby container memory for worker claim; falling back", "workspace", w.ID, "node", node, "targetMb", targetMb, "error", err)
			return nil
		}
		resizedContainerID = w.ContainerID.String()
		memMb := int32(updated.EffectiveMemoryMb())
		if memMb <= 0 {
			memMb = int32(targetMb)
		}
		promoted, err = q.PromoteStandbyToStanding(ctx, store.PromoteStandbyToStandingParams{
			ID:       w.ID,
			MemoryMb: memMb,
			TargetMb: int32(targetMb),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, m := range moving {
			if _, err := q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &promoted.ID, AgentID: m.AgentID}); err != nil {
				return err
			}
		}
		claimed = true
		return nil
	})
	if err != nil || !claimed {
		if resizedContainerID != "" {
			if _, revErr := s.Containers.PutContainerMemory(context.WithoutCancel(ctx), resizedContainerID, s.standbyMemoryMb()); revErr != nil {
				s.log().Warn("could not revert standby container memory after failed worker claim", "container", resizedContainerID, "error", revErr)
			}
		}
		return store.Workspace{}, false, err
	}

	s.clearStandbyTracking(promoted.ID)
	s.changedHint(promoted.Repository().Key(), promoted.ID)
	s.wakeStandby()
	s.log().Info("claimed warm standby workspace for worker", "workspace", promoted.ID, "node", node, "worker", worker, "memoryMb", targetMb)
	return promoted, true, nil
}
