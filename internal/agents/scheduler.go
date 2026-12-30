package agents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The scheduler (Java AgentService's reconcile): one pass at a time, asked
// for by Kick and every Settings.SweepInterval. Passes coalesce: a kick while
// one is pending asks nothing more.

type passState struct {
	kicked   atomic.Bool
	running  atomic.Int32
	starts   atomic.Int32
	renewals atomic.Int32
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
	return !st.kicked.Load() && st.running.Load() == 0 && st.starts.Load() == 0 && st.renewals.Load() == 0 && queued == 0 && !s.sinkBusy()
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
	s.tendWorkers(ctx)
	s.placeQueued(ctx)
	s.repairStaleIdle(ctx)
	s.wakeFromQuota(ctx)
	s.nudgeIdle(ctx)
	s.renewProjects(ctx)
	s.endSessions(ctx)
	s.renewTokens(ctx)
	s.endGoals(ctx)
	s.sendGoals(ctx)
	s.driveRunning(ctx)
	s.noteAgyTurns(ctx)
	s.nameSessions(ctx)
	s.reportUnheard(ctx)
	s.pollEgressQuotas(ctx)
	s.sweepAdhoc(ctx)
	s.obsoleteDropped(ctx)
	s.obsoleteReleasedClosed(ctx)
	s.cleanUp(ctx)
	s.releaseStoppedSlots(ctx)
	s.removeEmptyWorkspaces(ctx)
	s.cleanUpRetiredStanding(ctx)
	s.ReevaluateAll(ctx)
}

func (s *Service) warn(step string, err error) {
	// A step cut short by the shutdown is no failure.
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log().Warn("an agent scheduler step failed", "step", step, "error", err)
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
		if isAdhoc(agent) {
			continue
		}
		s.mu.Lock()
		held, ok := s.requeued[agent.ID]
		s.mu.Unlock()
		if ok && held.notBefore.After(now) {
			continue
		}
		var slot *int64
		var waiting int64 = -1
		if isProject(agent) {
			slot = s.projectSlotFor(ctx, agent)
		} else if isWorker(agent) {
			slot = s.workerSlotFor(ctx, agent)
		} else if isStanding(agent) {
			slot = s.standingSlotFor(ctx, agent)
			if slot == nil {
				w, err := s.Lifecycle.CreateStandingSlot(ctx, agent.Repository().Key())
				if err != nil {
					s.log().Warn("could not create a dedicated standing workspace for an agent; it stays queued", "agent", agent.ID, "error", err)
				} else {
					slot = &w.ID
				}
			}
		} else {
			own, givenUp := s.ownFailedSlot(ctx, agent)
			switch {
			case own == nil:
			case givenUp == failedInPlace:
				s.requeueFromFailed(ctx, agent, *own) // counts it; a later pass places the agent
				continue
			case givenUp != "":
				s.giveUpSlot(ctx, agent, *own, givenUp)
			case own.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String():
				s.restartInPlace(agent, *own)
				continue
			case waitsOnItsNode(*own):
				continue // the lifecycle starts it by itself, or writes that it was refused
			default:
				s.mu.Lock()
				delete(s.slotStarts, own.ID)
				delete(s.inPlace, own.ID)
				s.mu.Unlock()
				slot = &own.ID
			}
			if slot == nil {
				slot = s.emptySlotFor(ctx, agent)
			}
			if slot == nil {
				slot = s.stoppedSlotFor(ctx, agent)
			}
			if slot == nil {
				// A workspace placed through nodes-control never waits QUEUED for a slot: it starts, or stays
				// STOPPED with "no space available" and is tried again on a later pass (qits-5341).
				if s.placesOnNodes(ctx) {
					waiting, err = 0, nil
				} else {
					waiting, err = s.q.CountWaitingForTarget(ctx)
				}
				if err == nil && waiting == 0 {
					w, err := s.Lifecycle.CreateSlot(ctx, agent.Repository().Key())
					if err != nil {
						s.log().Warn("could not create a workspace for an agent; it stays queued", "agent", agent.ID, "error", err)
					} else {
						slot = &w.ID
					}
				}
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
			if err != nil || !found || row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateQueued.String() {
				return err
			}
			live, err := q.ListLiveAgentsByWorkspace(ctx, chosen)
			if err != nil {
				return err
			}
			if isProject(row) {
				if !onlyProjectAgents(live) {
					return nil
				}
			} else if isStanding(row) {
				if isWorker(row) {
					for _, o := range live {
						if o.ID != row.ID && !isWorker(o) { // workerSlotFor names the workspace, shared or not
							return nil
						}
					}
				} else {
					all, err := q.ListAgentsByWorkspace(ctx, chosen)
					if err != nil {
						return err
					}
					for _, o := range all {
						if o.ID != row.ID {
							return nil
						}
					}
				}
			} else if !allStopped(live) || holdsBranchOf(live, row) {
				return nil
			}
			row.WorkspaceID = &chosen
			row.RunState = apigen.AgentRunStateRunning.String()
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
		delete(s.gaveUp, agent.ID)
		delete(s.firstStarts, agent.ID)
		s.mu.Unlock()
		s.log().Info("an agent was placed", "agent", agent.ID, "workspace", chosen)
		s.announce(ctx, EventPlaced, s.now(), agent.Repository().Key(), agent.Item(), &Placed{AgentID: agent.ID.String(),
			WorkID: deref(agent.WorkID), WorkspaceID: ptr(itoa(chosen)), RepositoryID: deref(agent.RepositoryID)})
		s.changed(agent.Repository().Key(), &chosen, TopicAgents)
	}
}

// ownFailedSlot is the workspace where the last provision failure of a QUEUED agent was counted, nil when
// there is none or when it was given up already. It is kept for the agent, to start over again in place
// (qits-3002), unless givenUp says why not.
func (s *Service) ownFailedSlot(ctx context.Context, a store.AgentWorktree) (own *store.Workspace, givenUp string) {
	if a.ProvisionFailures <= 0 || a.State != apigen.AgentStateActive.String() || a.RunState != apigen.AgentRunStateQueued.String() || alwaysPlaced(a) {
		return nil, ""
	}
	id, ok := lastSlot(a.ProvisionFailureSlots)
	if !ok {
		return nil, ""
	}
	s.mu.Lock()
	gone, ok := s.gaveUp[a.ID]
	s.mu.Unlock()
	if ok && gone == id {
		return nil, ""
	}
	w, err := s.workspace(ctx, id)
	if err != nil || w == nil {
		return nil, ""
	}
	return w, s.whyGivenUp(ctx, a, *w)
}

// failedInPlace: the start in place failed before the agent was placed there, so it is still to be counted.
const failedInPlace = "it did not come up when it was started again in place"

// whyGivenUp is why the workspace where the agent's last provision failure was counted is not kept for it to
// start over again in place, "" when it is kept. Every row names its repository, by its UUID or by its names
// (ck_workspace_repository).
func (s *Service) whyGivenUp(ctx context.Context, a store.AgentWorktree, slot store.Workspace) string {
	n := failuresIn(a.ProvisionFailureSlots, slot.ID)
	switch {
	case slot.Status != apigen.WorkspaceStatusActive.String():
		return "it is closed"
	case slot.Adhoc || !slot.Repository().Is(a.Repository()):
		return "it is not one of the agent's repository"
	case n >= failuresInOne:
		return "it failed " + itoa(int64(n)) + " times in a row, also when it was started again in place"
	case !s.free(ctx, slot.ID, a):
		return "another agent works there, or has the same branch checked out there"
	}
	if slot.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
		// Its volume is on one node. Refused there, full or away, the agent goes where there is room:
		// nothing of its work is in the volume (qits-5440).
		if slot.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || slot.Node == nil || waitsOnItsNode(slot) {
			return ""
		}
		why := "it does not start on its node " + *slot.Node
		if e := strings.TrimSpace(deref(slot.RuntimeError)); e != "" {
			why += " (" + e + ")"
		}
		return why
	}
	if discardsVolume(slot.RuntimeError) {
		return "its clone is damaged"
	}
	if s.startsNow(slot) || s.holdsForDaemon(slot) {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inPlace[slot.ID] == 0 || s.slotStarts[slot.ID].notBefore.After(s.now()) {
		return ""
	}
	return failedInPlace
}

// waitsOnItsNode: a start of the STOPPED workspace waits on the node it is bound to, and was not refused.
func waitsOnItsNode(w store.Workspace) bool {
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.Node != nil && w.QueuedAt != nil && !lifecycle.WaitIsRefused(w)
}

// noteGivenUp keeps and logs that the agent does not get the workspace again; false when it was said already.
func (s *Service) noteGivenUp(a store.AgentWorktree, w store.Workspace, why string) bool {
	s.mu.Lock()
	before, ok := s.gaveUp[a.ID]
	s.gaveUp[a.ID] = w.ID
	s.mu.Unlock()
	if ok && before == w.ID {
		return false
	}
	node := deref(w.Node)
	if node == "" && w.TargetID != nil {
		node = w.TargetID.String()
	}
	s.log().Info("an agent gives its failed workspace up and gets another one", "agent", a.ID, "work", a.Item(), "workspace", w.ID,
		"node", node, "reason", why)
	return true
}

// giveUpSlot says, on the agent and in an AgentRequeued, that the QUEUED agent does not get its failed
// workspace again: what was said before promised it.
func (s *Service) giveUpSlot(ctx context.Context, a store.AgentWorktree, w store.Workspace, why string) {
	if !s.noteGivenUp(a, w, why) {
		return
	}
	s.sayRequeued(ctx, a, w, "Workspace "+itoa(w.ID)+" is not started again in place: "+why+"; the agent is queued for another workspace.")
}

// sayRequeued writes on the agent why it is queued again, and then says it: who is woken by the AgentRequeued
// finds the reason on the agent (qits-5571).
func (s *Service) sayRequeued(ctx context.Context, a store.AgentWorktree, w store.Workspace, detail string) {
	ctx, cancel := outlast(ctx)
	defer cancel()
	s.recordRefusal(ctx, w.ID, a, detail)
	s.announce(ctx, EventRequeued, s.now(), a.Repository().Key(), a.Item(), &Requeued{AgentID: a.ID.String(), WorkID: deref(a.WorkID),
		WorkspaceID: ptr(itoa(w.ID)), RepositoryID: deref(a.RepositoryID), Reason: RequeuedWorkspaceFailed, Detail: detail})
}

// startsNow tells whether a start of the slot is under way, which leaves a FAILED row FAILED until its
// container is requested: filling its directory takes minutes.
func (s *Service) startsNow(slot store.Workspace) bool {
	l, ok := s.Lifecycle.(interface{ StartsNow(store.Workspace) bool })
	return ok && l.StartsNow(slot)
}

func (s *Service) restartInPlace(a store.AgentWorktree, slot store.Workspace) {
	if s.holdsForDaemon(slot) || s.startsNow(slot) {
		return
	}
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
	s.inPlace[slot.ID]++
	s.mu.Unlock()
	s.log().Info("an agent starts its failed workspace again in place, keeping its volume and the partial clone in it",
		"agent", a.ID, "workspace", slot.ID, "failures", a.ProvisionFailures, "asks", next.times)
	s.submitSlotStart(slot.ID)
}

// slotsOf are the ACTIVE, not FAILED slots of the agent's repository, without
// the standing and the project agents' and the ones on a person's own machine.
func (s *Service) slotsOf(ctx context.Context, a store.AgentWorktree) []store.Workspace {
	all, err := s.q.ListActiveWorkspacesByRepository(ctx, store.ListActiveWorkspacesByRepositoryParams(a.Repository()))
	if err != nil {
		s.warn("slots", err)
		return nil
	}
	var out []store.Workspace
	for _, w := range all {
		if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() && !w.Standing && !w.Adhoc && !w.ProjectAgents {
			out = append(out, w)
		}
	}
	return out
}

// failedThere: one of the agent's last provision failures was in slot. No way of choosing another workspace
// leads back there; whether the last one is started again, ownFailedSlot decides alone.
func failedThere(a store.AgentWorktree, slot int64) bool {
	return a.ProvisionFailures > 0 && slices.Contains(slotsIn(a.ProvisionFailureSlots), itoa(slot))
}

func (s *Service) emptySlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	for _, w := range s.slotsOf(ctx, a) {
		if failedThere(a, w.ID) {
			continue
		}
		live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err == nil && len(live) == 0 {
			return &w.ID
		}
	}
	return nil
}

// stoppedSlotFor is a slot of the agent's repository whose live agents are
// all STOPPED: they hold no slot, so the agent joins them there.
func (s *Service) stoppedSlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	for _, w := range s.slotsOf(ctx, a) {
		if failedThere(a, w.ID) {
			continue
		}
		live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
		if err == nil && len(live) > 0 && allStopped(live) && !holdsBranchOf(live, a) {
			return &w.ID
		}
	}
	return nil
}

func (s *Service) free(ctx context.Context, rowID int64, a store.AgentWorktree) bool {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	return err == nil && allStopped(live) && !holdsBranchOf(live, a)
}

// allStopped: a STOPPED agent holds no slot; any other live agent keeps it,
// so a queued agent never shares a busy agent's workspace (qits-4237).
func allStopped(live []store.AgentWorktree) bool {
	for _, a := range live {
		if a.RunState != apigen.AgentRunStateStopped.String() {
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
		if o.ID != a.ID && o.State != apigen.AgentStateRemoved.String() && o.Repository().Is(a.Repository()) && deref(o.WrapperBranch) == deref(a.WrapperBranch) {
			return true
		}
	}
	return false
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
		if !staleIdle(c, now, after) || !s.readsIdle(c) {
			continue
		}
		var written *store.AgentWorktree
		err := s.tx(ctx, func(q *store.Queries) error {
			a, found, err := lockAgent(ctx, q, c.ID)
			if err != nil || !found || !staleIdle(a, now, after) || !s.readsIdle(a) {
				return err
			}
			a.WaitingSince = a.LastActivityAt
			if err := setTurnOpen(ctx, q, &a, false); err != nil {
				return err
			}
			written = &a
			return update(ctx, q, a)
		})
		if err != nil || written == nil {
			s.warn("stale idle", err)
			continue
		}
		s.log().Info("an agent read idle with no frame and no turn-ended report: treated as waiting", "agent", c.ID,
			"since", *written.LastActivityAt)
		s.relayActivity(ctx, *written, true, causeStaleIdle, written.SessionID, *written.LastActivityAt)
		repaired = true
	}
	if repaired {
		s.Kick()
	}
}

func staleIdle(a store.AgentWorktree, now time.Time, after time.Duration) bool {
	return a.State == apigen.AgentStateActive.String() && a.RunState == apigen.AgentRunStateRunning.String() &&
		a.WorkspaceID != nil && a.StartRefusal == nil && a.WaitingSince == nil && a.PendingText == nil &&
		a.LastActivityAt != nil && !a.LastActivityAt.Add(after).After(now)
}

func (s *Service) readsIdle(a store.AgentWorktree) bool {
	st, ok := s.activity.stateOf(a)
	return ok && (st == apigen.AgentActivityStateIdle.String() || st == apigen.AgentActivityStateWaiting.String())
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
		taken := s.heldByAnother(ctx, id)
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
			if taken && !self {
				return nil
			}
			reason := NudgedIdle
			if self {
				a.PendingText, reason = ptr(SelfBlockedNudgeText(a.Item())), NudgedSelfBlocked
			} else {
				a.PendingText = ptr(NudgeText(a.Item()))
			}
			a.NudgedAt = &now
			a.NudgeCount++
			event = &Nudged{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
				RepositoryID: deref(a.RepositoryID), NudgeCount: a.NudgeCount, Reason: reason,
				repository: a.Repository().Key(), item: a.Item()}
			return update(ctx, q, a)
		})
		if err != nil || event == nil {
			s.warn("nudge", err)
			continue
		}
		s.log().Info("an agent ended its turn with nothing open and was quiet: nudged", "agent", id, "work", event.item,
			"nudge", event.NudgeCount, "limit", limit)
		s.announce(ctx, EventNudged, now, event.repository, event.item, event)
		nudged = true
	}
	if nudged {
		s.Kick()
	}
}

func nudgeable(a store.AgentWorktree, now time.Time, after time.Duration, limit int32) bool {
	if holdsNoItem(a) || a.State != apigen.AgentStateActive.String() || a.RunState != apigen.AgentRunStateRunning.String() ||
		waitsForQuota(a) || a.StartRefusal != nil || a.Item() == "" || isClosed(a.EntityStatus) || isBetweenPhases(a.EntityStatus) ||
		a.PendingText != nil || blockedByAnother(a) || a.WaitingSince == nil || a.NudgeCount >= limit {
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

// blockedByAnother: somebody other than the agent blocked its item. Nothing nudges the agent then, nor starts
// its workspace for its first start.
func blockedByAnother(a store.AgentWorktree) bool { return explicitlyBlocked(a) && !selfBlocked(a) }

// --- the slot starter --------------------------------------------------------------------------

// slotStart is a slot to start. retryFor is the agent that has nothing to hear, for which a failed start is tried again: that
// ends when somebody stops the slot or the agent while the start waits for its turn (qits-5949).
type slotStart struct {
	rowID    int64
	retryFor *uuid.UUID
}

// submitSlotStart asks the lifecycle to start a slot, off the pass.
func (s *Service) submitSlotStart(rowID int64) { s.submitStart(slotStart{rowID: rowID}) }

func (s *Service) submitStart(start slotStart) {
	st := s.state()
	st.starts.Add(1)
	select {
	case s.slotStartQueue() <- start:
	default:
		st.starts.Add(-1)
		s.log().Warn("too many workspace starts are queued; this one is asked again on a later pass", "workspace", start.rowID)
	}
}

func (s *Service) slotStartQueue() chan slotStart { return s.startQ }

func (s *Service) slotStarter(ctx context.Context) {
	q := s.slotStartQueue()
	st := s.state()
	for {
		select {
		case <-ctx.Done():
			return
		case start := <-q:
			if start.retryFor == nil || s.stillRetried(ctx, *start.retryFor, start.rowID) {
				s.startQuietly(ctx, start.rowID)
			}
			st.starts.Add(-1)
		}
	}
}

// stillRetried: the slot is still to be started again for the agent, as when that was asked for.
func (s *Service) stillRetried(ctx context.Context, id uuid.UUID, rowID int64) bool {
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found {
		return false
	}
	w, err := s.workspace(ctx, rowID)
	return err == nil && w != nil && (a.PendingText != nil && !halted(a) || retried(a, *w))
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

// placesOnNodes tells whether a new workspace is placed through nodes-control now (qits-5341).
func (s *Service) placesOnNodes(ctx context.Context) bool {
	n, ok := s.Lifecycle.(interface{ PlacesOnNodes(context.Context) bool })
	return ok && n.PlacesOnNodes(ctx)
}
