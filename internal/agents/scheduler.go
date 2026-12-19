package agents

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The scheduler (Java AgentService's reconcile): one pass at a time, asked
// for by Kick and every Settings.SweepInterval. Passes coalesce: a kick while
// one is pending asks nothing more.

type passState struct {
	kicked  atomic.Bool
	running atomic.Int32
	starts  atomic.Int32
}

// Run runs the scheduler, the frame sink, the slot starter and the activity
// sweep until ctx ends, and kicks the first pass (the startup kick). It
// returns at once; Wait waits for its goroutines.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
	s.activity.now = s.now
	s.wg.Add(5)
	go func() { defer s.wg.Done(); s.sink.run(ctx) }()
	go func() { defer s.wg.Done(); s.passes(ctx) }()
	go func() { defer s.wg.Done(); s.slotStarter(ctx) }()
	go func() { defer s.wg.Done(); s.activitySweep(ctx) }()
	go func() { defer s.wg.Done(); s.standingReconcileLoop(ctx) }()
	s.Kick()
}

// Wait waits for Run's goroutines to end.
func (s *Service) Wait() { s.wg.Wait() }

// Kick asks for a pass soon.
func (s *Service) Kick() {
	if !s.state().kicked.CompareAndSwap(false, true) {
		return
	}
	select {
	case s.kicks <- struct{}{}:
	default:
	}
}

func (s *Service) state() *passState { return &s.pass }

func (s *Service) passes(ctx context.Context) {
	interval := s.Settings.SweepInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	st := s.state()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kicks:
		case <-t.C:
		}
		st.running.Add(1)
		st.kicked.Store(false)
		s.Reconcile(ctx)
		st.running.Add(-1)
	}
}

// Idle tells whether no pass, frame or slot start is pending or running:
// what a test waits for.
func (s *Service) Idle() bool {
	st := s.state()
	s.sink.mu.Lock()
	queued := len(s.sink.queue)
	s.sink.mu.Unlock()
	return !st.kicked.Load() && st.running.Load() == 0 && st.starts.Load() == 0 && queued == 0 && !s.sinkBusy()
}

func (s *Service) sinkBusy() bool { return s.sink.pending.Load() > 0 }

// AwaitIdle waits up to timeout for Idle, twice in a row; false when it did
// not come.
func (s *Service) AwaitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.Idle() {
			time.Sleep(5 * time.Millisecond)
			if s.Idle() {
				return true
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// Reconcile is one scheduler pass, its steps in Java's order.
func (s *Service) Reconcile(ctx context.Context) {
	s.passLock.Lock()
	defer s.passLock.Unlock()
	defer func() {
		if r := recover(); r != nil {
			s.log().Warn("an agent scheduler pass failed", "panic", r)
		}
	}()
	s.retryPushes(ctx)
	s.Waits.Sweep(ctx)
	s.Waits.ResolveUnresolved(ctx)
	s.resumeYielded(ctx)
	s.placeQueued(ctx)
	s.repairStaleIdle(ctx)
	s.yieldBlocked(ctx)
	s.nudgeIdle(ctx)
	s.driveRunning(ctx)
	s.obsoleteDropped(ctx)
	s.obsoleteReleasedClosed(ctx)
	s.cleanUp(ctx)
	s.releaseStoppedSlots(ctx)
	s.removeEmptyWorkspaces(ctx)
	s.ReevaluateAll(ctx)
}

func (s *Service) warn(step string, err error) {
	// A step cut short by the shutdown is no failure.
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log().Warn("an agent scheduler step failed", "step", step, "error", err)
	}
}

// resumeYielded: every yielded agent with something to hear is RUNNING
// again, before anyone new is placed.
func (s *Service) resumeYielded(ctx context.Context) {
	s.placeLock.Lock()
	defer s.placeLock.Unlock()
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("resume", err)
		return
	}
	now := s.now()
	var resumed []*Resumed
	for _, c := range placed {
		if c.RunState != store.RunYielded || c.PendingText == nil {
			continue
		}
		err := s.tx(ctx, func(q *store.Queries) error {
			a, found, err := lockAgent(ctx, q, c.ID)
			if err != nil || !found || a.State == store.AgentRemoved || a.RunState != store.RunYielded || a.PendingText == nil {
				return err
			}
			a.RunState = store.RunRunning
			placedIfNot(&a, now)
			resumed = append(resumed, &Resumed{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
				RepositoryID: a.RepositoryID, Reason: ResumedTurnPending})
			return update(ctx, q, a)
		})
		s.warn("resume", err)
	}
	for _, e := range resumed {
		s.log().Info("an agent resumes", "agent", e.AgentID, "workspace", deref(e.WorkspaceID))
		s.announce(ctx, EventResumed, now, e.RepositoryID, e.WorkID, e)
	}
}

// placeQueued puts each QUEUED agent in a slot (D17).
func (s *Service) placeQueued(ctx context.Context) {
	s.placeLock.Lock()
	defer s.placeLock.Unlock()
	queued, err := s.q.ListQueuedAgents(ctx)
	if err != nil {
		s.warn("place", err)
		return
	}
	s.mu.Lock()
	still := map[uuid.UUID]bool{}
	for _, a := range queued {
		still[a.ID] = true
	}
	for id := range s.waitingForCapacity {
		if !still[id] {
			delete(s.waitingForCapacity, id)
		}
	}
	s.mu.Unlock()
	now := s.now()
	for _, agent := range queued {
		s.mu.Lock()
		held, ok := s.requeued[agent.ID]
		s.mu.Unlock()
		if ok && held.notBefore.After(now) {
			continue
		}
		var slot *int64
		var waiting int64 = -1
		if isStanding(agent) {
			slot = s.standingSlotFor(ctx, agent)
			if slot == nil {
				w, err := s.Lifecycle.CreateStandingSlot(ctx, agent.RepositoryID)
				if err != nil {
					s.log().Warn("could not create a dedicated standing workspace for an agent; it stays queued", "agent", agent.ID, "error", err)
				} else {
					slot = &w.ID
				}
			}
		} else {
			if own := s.ownFailedSlot(ctx, agent); own != nil {
				if own.RuntimeStatus == store.RuntimeFailed {
					s.restartInPlace(agent, *own)
					continue
				}
				if s.free(ctx, own.ID, agent) {
					s.mu.Lock()
					delete(s.slotStarts, own.ID)
					s.mu.Unlock()
					slot = &own.ID
				}
			}
			if slot == nil {
				slot = s.emptySlotFor(ctx, agent)
			}
			if slot == nil {
				waiting, err = s.q.CountWaitingForTarget(ctx)
				if err == nil && waiting == 0 {
					w, err := s.Lifecycle.CreateSlot(ctx, agent.RepositoryID)
					if err != nil {
						s.log().Warn("could not create a workspace for an agent; it stays queued", "agent", agent.ID, "error", err)
					} else {
						slot = &w.ID
					}
				}
			}
			if slot == nil {
				slot = s.yieldedSlotFor(ctx, agent)
			}
		}
		if slot == nil {
			if waiting > 0 {
				s.mu.Lock()
				first := !s.waitingForCapacity[agent.ID]
				s.waitingForCapacity[agent.ID] = true
				s.mu.Unlock()
				if first {
					s.log().Info("an agent stays queued for a workspace slot: workspaces of this service wait for one already",
						"agent", agent.ID, "waiting", waiting)
				}
			}
			continue
		}
		chosen := *slot
		placed := false
		err := s.tx(ctx, func(q *store.Queries) error {
			row, found, err := lockAgent(ctx, q, agent.ID)
			if err != nil || !found || row.State != store.AgentActive || row.RunState != store.RunQueued {
				return err
			}
			live, err := q.ListLiveAgentsByWorkspace(ctx, chosen)
			if err != nil {
				return err
			}
			if isStanding(row) {
				for _, o := range live {
					if o.ID != row.ID {
						return nil
					}
				}
			} else if !allYielded(live) || holdsBranchOf(live, row) {
				return nil
			}
			row.WorkspaceID = &chosen
			row.RunState = store.RunRunning
			row.PlacedAt = ptr(s.now())
			row.StartedAt = nil
			placed = true
			return update(ctx, q, row)
		})
		if err != nil || !placed {
			s.warn("place", err)
			continue
		}
		s.mu.Lock()
		delete(s.waitingForCapacity, agent.ID)
		s.mu.Unlock()
		s.log().Info("an agent was placed", "agent", agent.ID, "workspace", chosen)
		s.announce(ctx, EventPlaced, s.now(), agent.RepositoryID, deref(agent.WorkID), &Placed{AgentID: agent.ID.String(),
			WorkID: deref(agent.WorkID), WorkspaceID: ptr(itoa(chosen)), RepositoryID: agent.RepositoryID})
		s.changed(agent.RepositoryID, &chosen, TopicAgents)
	}
}

// ownFailedSlot is the slot a QUEUED agent starts over again in place
// (qits-3002), nil when none is kept for it.
func (s *Service) ownFailedSlot(ctx context.Context, a store.AgentWorktree) *store.Workspace {
	if a.ProvisionFailures <= 0 || a.State != store.AgentActive || a.RunState != store.RunQueued {
		return nil
	}
	id, ok := lastSlot(a.ProvisionFailureSlots)
	if !ok {
		return nil
	}
	w, err := s.activeWorkspace(ctx, id)
	if err != nil || w == nil || !s.keptFor(a, *w) {
		return nil
	}
	return w
}

// keptFor: whether the slot where the agent's last provision failure was
// counted is kept for it to start over again in place.
func (s *Service) keptFor(a store.AgentWorktree, slot store.Workspace) bool {
	if slot.Status != store.WorkspaceActive || slot.RepositoryID != a.RepositoryID {
		return false
	}
	bound := int32(s.Settings.ProvisionFailureLimit)
	if bound <= 0 {
		bound = reuseFailuresMax
	}
	if a.ProvisionFailures >= bound {
		return false
	}
	if slot.RuntimeStatus != store.RuntimeFailed {
		return true
	}
	if discardsVolume(slot.RuntimeError) {
		return false
	}
	s.mu.Lock()
	asked, ok := s.slotStarts[slot.ID]
	s.mu.Unlock()
	return !ok || asked.times < reuseAsksMax
}

func (s *Service) restartInPlace(a store.AgentWorktree, slot store.Workspace) {
	now := s.now()
	s.mu.Lock()
	asked, ok := s.slotStarts[slot.ID]
	if ok && asked.notBefore.After(now) {
		s.mu.Unlock()
		return
	}
	next := backoff{times: 1, notBefore: now.Add(requeueBackoff)}
	if ok {
		next = again(asked, now)
	}
	s.slotStarts[slot.ID] = next
	s.mu.Unlock()
	s.log().Info("an agent starts its failed workspace again in place, keeping its volume and the partial clone in it",
		"agent", a.ID, "workspace", slot.ID, "failures", a.ProvisionFailures, "asks", next.times)
	s.submitSlotStart(slot.ID)
}

// slotsOf are the ACTIVE, not FAILED, non-standing slots of the agent's repository.
func (s *Service) slotsOf(ctx context.Context, a store.AgentWorktree) []store.Workspace {
	all, err := s.q.ListActiveWorkspacesByRepository(ctx, a.RepositoryID)
	if err != nil {
		s.warn("slots", err)
		return nil
	}
	var out []store.Workspace
	for _, w := range all {
		if w.RuntimeStatus != store.RuntimeFailed && !w.Standing {
			out = append(out, w)
		}
	}
	return out
}

func (s *Service) emptySlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	for _, w := range s.slotsOf(ctx, a) {
		live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err == nil && len(live) == 0 {
			return &w.ID
		}
	}
	return nil
}

func (s *Service) yieldedSlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	for _, w := range s.slotsOf(ctx, a) {
		live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err == nil && len(live) > 0 && allYielded(live) && !holdsBranchOf(live, a) {
			return &w.ID
		}
	}
	return nil
}

func (s *Service) free(ctx context.Context, rowID int64, a store.AgentWorktree) bool {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	return err == nil && allYielded(live) && !holdsBranchOf(live, a)
}

// allYielded: a STOPPED agent holds no slot; a YIELDED one with nothing to
// hear gives it up.
func allYielded(live []store.AgentWorktree) bool {
	for _, a := range live {
		if !(a.RunState == store.RunStopped || (a.RunState == store.RunYielded && a.PendingText == nil)) {
			return false
		}
	}
	return true
}

// holdsBranchOf: another live agent there holds the agent's wrapper branch
// (git checks a branch out in one worktree at a time).
func holdsBranchOf(live []store.AgentWorktree, a store.AgentWorktree) bool {
	if deref(a.WrapperBranch) == "" {
		return false
	}
	for _, o := range live {
		if o.ID != a.ID && o.State != store.AgentRemoved && o.RepositoryID == a.RepositoryID && deref(o.WrapperBranch) == deref(a.WrapperBranch) {
			return true
		}
	}
	return false
}

func placedByWorkspace(placed []store.AgentWorktree) (map[int64][]store.AgentWorktree, []int64) {
	by := map[int64][]store.AgentWorktree{}
	var order []int64
	for _, a := range placed {
		if a.WorkspaceID == nil {
			continue
		}
		if _, ok := by[*a.WorkspaceID]; !ok {
			order = append(order, *a.WorkspaceID)
		}
		by[*a.WorkspaceID] = append(by[*a.WorkspaceID], a)
	}
	return by, order
}

func (s *Service) openWaitAgents(ctx context.Context, ids []uuid.UUID) map[uuid.UUID]bool {
	out := map[uuid.UUID]bool{}
	if len(ids) == 0 {
		return out
	}
	open, err := s.q.ListOpenWaitsOfAgents(ctx, ids)
	if err != nil {
		s.warn("waits", err)
		return out
	}
	for _, w := range open {
		if w.AgentID != nil {
			out[*w.AgentID] = true
		}
	}
	return out
}

// yieldBlocked: a RUNNING agent waiting for input yields to an agent that
// wants its slot (D14, D16). The yield writes the row only.
func (s *Service) yieldBlocked(ctx context.Context) {
	before := s.now().Add(-s.Settings.YieldAfter)
	queued, err := s.q.ListQueuedAgents(ctx)
	if err != nil {
		s.warn("yield", err)
		return
	}
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("yield", err)
		return
	}
	by, order := placedByWorkspace(placed)
	ids := make([]uuid.UUID, 0, len(placed))
	for _, a := range placed {
		ids = append(ids, a.ID)
	}
	onAWait := s.openWaitAgents(ctx, ids)
	var candidates []store.AgentWorktree
	for _, row := range order {
		live := by[row]
		for _, a := range live {
			if isStanding(a) || a.RunState != store.RunRunning || a.WaitingSince == nil || !quietLongEnough(a, before, onAWait[a.ID]) || a.PendingText != nil {
				continue
			}
			wanted := false
			for _, o := range live {
				if o.RunState == store.RunYielded && o.PendingText != nil {
					wanted = true
				}
			}
			for _, q := range queued {
				if !isStanding(q) && q.RepositoryID == a.RepositoryID {
					wanted = true
				}
			}
			if wanted {
				candidates = append(candidates, a)
			}
		}
	}
	for _, a := range candidates {
		if !s.writeYield(ctx, a.ID) {
			continue
		}
		s.log().Info("an agent yielded its workspace", "agent", a.ID, "workspace", deref(idOf(a.WorkspaceID)))
		s.announce(ctx, EventYielded, s.now(), a.RepositoryID, deref(a.WorkID), &Placed{AgentID: a.ID.String(), WorkID: deref(a.WorkID),
			WorkspaceID: idOf(a.WorkspaceID), RepositoryID: a.RepositoryID})
		s.resumeYielded(ctx)
		s.placeQueued(ctx)
	}
}

// quietLongEnough is Java's: the later of waitingSince and lastActivityAt is
// the clock; an agent on a declared wait yields at once unless something
// came since it stopped.
func quietLongEnough(a store.AgentWorktree, before time.Time, onAWait bool) bool {
	since := a.LastActivityAt != nil && a.LastActivityAt.After(*a.WaitingSince)
	if onAWait && !since {
		return true
	}
	quiet := *a.WaitingSince
	if since {
		quiet = *a.LastActivityAt
	}
	return !quiet.After(before)
}

// repairStaleIdle: an agent whose turn ended but whose row never heard it is
// treated as waiting since its last frame (qits-1511).
func (s *Service) repairStaleIdle(ctx context.Context) {
	after := s.Settings.StaleIdleAfter
	if after <= 0 {
		return
	}
	now := s.now()
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("stale idle", err)
		return
	}
	repaired := false
	for _, c := range placed {
		if !staleIdle(c, now, after) || !s.readsIdle(c.ID) {
			continue
		}
		var written *store.AgentWorktree
		err := s.tx(ctx, func(q *store.Queries) error {
			a, found, err := lockAgent(ctx, q, c.ID)
			if err != nil || !found || !staleIdle(a, now, after) || !s.readsIdle(a.ID) {
				return err
			}
			a.WaitingSince = a.LastActivityAt
			written = &a
			return update(ctx, q, a)
		})
		if err != nil || written == nil {
			s.warn("stale idle", err)
			continue
		}
		s.log().Info("an agent read idle with no frame and no turn-ended report: treated as waiting", "agent", c.ID,
			"since", *written.LastActivityAt)
		s.relayActivity(ctx, deref(written.WorkID), c.ID, true, causeStaleIdle, written.SessionID, *written.LastActivityAt)
		repaired = true
	}
	if repaired {
		s.Kick()
	}
}

func staleIdle(a store.AgentWorktree, now time.Time, after time.Duration) bool {
	return a.State == store.AgentActive && (a.RunState == store.RunRunning || a.RunState == store.RunYielded) &&
		a.WorkspaceID != nil && a.StartRefusal == nil && a.WaitingSince == nil && a.PendingText == nil &&
		a.LastActivityAt != nil && !a.LastActivityAt.Add(after).After(now)
}

func (s *Service) readsIdle(id uuid.UUID) bool {
	st, ok := s.activity.stateOf(id.String())
	return ok && (st == ActivityIdle || st == ActivityWaiting)
}

// NudgeText is the nudge (qits-1460).
func NudgeText(workID string) string {
	return "You ended your turn with no open wait and no block on " + workID + ". Carry on with the phase; or, if you are " +
		"waiting on something, declare it with `qits wait …` and end your turn; or, if you cannot go on, call " +
		"`work_block` with what is in the way."
}

// SelfBlockedNudgeText is the nudge for an agent that blocked its own item
// (qits-1511).
func SelfBlockedNudgeText(workID string) string {
	return "You blocked " + workID + " yourself and have no open wait. If what you wait on is a release request, a CI run " +
		"or a work item, declare it with `qits wait …` so the platform wakes you when it moves, and end your turn; if " +
		"only a person can move it, leave the block as it is and end your turn."
}

// nudgeIdle nudges a dispatched agent that ended its turn with nothing open.
func (s *Service) nudgeIdle(ctx context.Context) {
	after, limit := s.Settings.NudgeAfter, int32(s.Settings.NudgeLimit)
	if after <= 0 || limit <= 0 {
		return
	}
	now := s.now()
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("nudge", err)
		return
	}
	var quiet []uuid.UUID
	for _, a := range placed {
		if nudgeable(a, now, after, limit) {
			quiet = append(quiet, a.ID)
		}
	}
	onAWait := s.openWaitAgents(ctx, quiet)
	nudged := false
	for _, id := range quiet {
		if onAWait[id] {
			continue
		}
		var event *Nudged
		err := s.tx(ctx, func(q *store.Queries) error {
			a, found, err := lockAgent(ctx, q, id)
			if err != nil || !found || !nudgeable(a, now, after, limit) {
				return err
			}
			if n, err := q.CountOpenWaitsOfAgent(ctx, id); err != nil || n > 0 {
				return err
			}
			self := selfBlocked(a)
			reason := NudgedIdle
			if self {
				a.PendingText, reason = ptr(SelfBlockedNudgeText(deref(a.WorkID))), NudgedSelfBlocked
			} else {
				a.PendingText = ptr(NudgeText(deref(a.WorkID)))
			}
			a.NudgedAt = &now
			a.NudgeCount++
			event = &Nudged{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
				RepositoryID: a.RepositoryID, NudgeCount: a.NudgeCount, Reason: reason}
			return update(ctx, q, a)
		})
		if err != nil || event == nil {
			s.warn("nudge", err)
			continue
		}
		s.log().Info("an agent ended its turn with nothing open and was quiet: nudged", "agent", id, "work", event.WorkID,
			"nudge", event.NudgeCount, "limit", limit)
		s.announce(ctx, EventNudged, now, event.RepositoryID, event.WorkID, event)
		nudged = true
	}
	if nudged {
		s.Kick()
	}
}

func nudgeable(a store.AgentWorktree, now time.Time, after time.Duration, limit int32) bool {
	if isStanding(a) || a.State != store.AgentActive || (a.RunState != store.RunRunning && a.RunState != store.RunYielded) ||
		a.StartRefusal != nil || deref(a.WorkID) == "" || isClosed(a.EntityStatus) || isBetweenPhases(a.EntityStatus) ||
		a.PendingText != nil || (explicitlyBlocked(a) && !selfBlocked(a)) || a.WaitingSince == nil || a.NudgeCount >= limit {
		return false
	}
	quiet := *a.WaitingSince
	if a.LastActivityAt != nil && a.LastActivityAt.After(quiet) {
		quiet = *a.LastActivityAt
	}
	return !quiet.Add(quietNeeded(after, a.NudgeCount)).After(now)
}

// quietNeeded is after × 2^nudgesInARow, the exponent capped.
func quietNeeded(after time.Duration, nudgesInARow int32) time.Duration {
	return after * time.Duration(int64(1)<<min(max(nudgesInARow, 0), 20))
}

// selfBlocked: the agent blocked its own item (qits-1511).
func selfBlocked(a store.AgentWorktree) bool {
	return a.EntityBlocked != nil && *a.EntityBlocked && (deref(a.BlockSource) == "EXPLICIT" || deref(a.BlockSource) == "BOTH") &&
		a.CommissionedTokenSubject != nil && a.BlockAuthor != nil && *a.CommissionedTokenSubject == *a.BlockAuthor
}

// explicitlyBlocked is the scheduler's: a block with no source reads as
// explicit.
func explicitlyBlocked(a store.AgentWorktree) bool {
	if a.EntityBlocked == nil || !*a.EntityBlocked {
		return false
	}
	src := a.BlockSource
	return src == nil || *src == "EXPLICIT" || *src == "BOTH"
}

// --- the slot starter --------------------------------------------------------------------------

// submitSlotStart asks the lifecycle to start a slot, off the pass.
func (s *Service) submitSlotStart(rowID int64) {
	st := s.state()
	st.starts.Add(1)
	select {
	case s.slotStartQueue() <- rowID:
	default:
		st.starts.Add(-1)
		s.log().Warn("too many workspace starts are queued; this one is asked again on a later pass", "workspace", rowID)
	}
}

func (s *Service) slotStartQueue() chan int64 { return s.startQ }

func (s *Service) slotStarter(ctx context.Context) {
	q := s.slotStartQueue()
	st := s.state()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-q:
			s.startQuietly(ctx, id)
			st.starts.Add(-1)
		}
	}
}

func (s *Service) startQuietly(ctx context.Context, rowID int64) {
	if s.Lifecycle == nil {
		return
	}
	if _, err := s.Lifecycle.Start(ctx, rowID); err != nil {
		s.log().Debug("could not start a workspace", "workspace", rowID, "error", err)
	}
}

// activitySweep drops expired ENDED readings every ActivitySweepInterval.
func (s *Service) activitySweep(ctx context.Context) {
	interval := s.Settings.ActivitySweepInterval
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			for _, row := range s.activity.expire() {
				s.activityFlipped(row)
			}
		}
	}
}
