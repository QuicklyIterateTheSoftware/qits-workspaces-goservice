package agents

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// CleanupPrompt is said to a released item's agent whose worktree holds
// work that never reached the git host.
const CleanupPrompt = "Your work item is released, so this worktree is about to be removed, but the cleanup check" +
	" found work in it that never reached the git host. Either release these changes if" +
	" they were meant to be part of your work, or discard them. Only in special and rare" +
	" cases, if they are blocked somehow, create a new ticket and push them under that" +
	" workId. Say explicitly what you committed, why, and why it has not been released yet."

// DroppedCleanupPrompt is CleanupPrompt for a dropped item (qits-1276).
const DroppedCleanupPrompt = "Your work item was dropped, so this worktree is about to be removed, but the cleanup check" +
	" found work in it that never reached the git host. Release nothing for the dropped" +
	" item. If the work is still wanted, create a new ticket and push it under that" +
	" workId; otherwise discard it. Say explicitly which you did, and why."

const busyInBackground = "busy: its harness has background work running"

// removedNoAgentLeft is the result a slot with no agent left is discarded with.
const removedNoAgentLeft = "Removed: its last agent was removed (qits-1152, D2)."

// removedStandingAgent is the result a retired standing agent's slot is discarded with (qits-5680).
const removedStandingAgent = "Removed: its standing agent was removed."

// markObsolete makes the ACTIVE agent OBSOLETE when may, asked with its row locked, still says so and no item
// came to it since held was asked. nil: it did not.
func (s *Service) markObsolete(ctx context.Context, id uuid.UUID, held heldItems, now time.Time, may func(q *store.Queries, a store.AgentWorktree) bool) (*store.AgentWorktree, error) {
	var marked *store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || holdsNoItem(a) || a.State != apigen.AgentStateActive.String() || !may(q, a) {
			return err
		}
		if since, err := claimedSince(ctx, q, id, held); err != nil || since {
			return err
		}
		a.State, a.ObsoleteAt = apigen.AgentStateObsolete.String(), &now
		marked = &a
		return update(ctx, q, a)
	})
	if err != nil {
		return nil, err
	}
	return marked, nil
}

// obsoleteEvent is the AgentObsolete of a, without a release.
func obsoleteEvent(a store.AgentWorktree) *Obsolete {
	return &Obsolete{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
		RepositoryID: deref(a.RepositoryID), Branch: deref(a.WrapperBranch),
		repository: a.Repository().Key(), item: a.Item()}
}

// obsoleteDropped: an ACTIVE agent whose item is DROPPED is OBSOLETE (qits-1276), unless it holds another
// open one (qits-5577).
func (s *Service) obsoleteDropped(ctx context.Context) {
	rows, err := s.q.ListActiveAgentsByEntityStatus(ctx, dropped)
	if err != nil {
		s.warn("obsolete dropped", err)
		return
	}
	for _, r := range rows {
		if holdsNoItem(r) {
			continue
		}
		held := s.heldItemsOf(ctx, r)
		if !held.mayEnd() {
			continue
		}
		now := s.now()
		a, err := s.markObsolete(ctx, r.ID, held, now, func(_ *store.Queries, a store.AgentWorktree) bool { return isDropped(a.EntityStatus) })
		if err != nil || a == nil {
			s.warn("obsolete dropped", err)
			continue
		}
		e := obsoleteEvent(*a)
		s.log().Info("a work item is dropped: its agent is obsolete", "work", e.item, "agent", e.AgentID)
		s.announce(ctx, EventObsolete, now, e.repository, e.item, e)
	}
}

const (
	// stillWorksAtMost bounds stillWorks: a harness that hangs as BUSY, or a
	// message nothing ever takes, does not keep an agent ACTIVE for ever.
	stillWorksAtMost = 24 * time.Hour
	// daemonReplays is how long after it connected a daemon may take to say
	// again what its agents do.
	daemonReplays = time.Minute
)

// StillWorks: the agent is in a turn, or has a message it can still hear. It
// sets its item VERIFIED inside its own turn, so it is not OBSOLETE before
// that is over (qits-4820); a later pass marks it.
func (s *Service) StillWorks(ctx context.Context, a store.AgentWorktree) bool {
	return s.stillWorks(ctx, s.q, a)
}

func (s *Service) stillWorks(ctx context.Context, q *store.Queries, a store.AgentWorktree) bool {
	if halted(a) {
		return false // it hears nothing until somebody starts it
	}
	// Times of the row, so a restart of this service does not begin anew.
	last := a.CreatedAt
	for _, at := range []*time.Time{a.LastActivityAt, a.SaidFirstAt, a.BranchConsumedAt} {
		if at != nil && at.After(last) {
			last = *at
		}
	}
	if !last.Add(stillWorksAtMost).After(s.now()) {
		return false
	}
	if a.PendingText != nil {
		return true
	}
	if a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil {
		return false
	}
	if st, known := s.activity.reportedOf(a); known {
		// Not waiting on its row: it took a message and its prompt's frame is
		// still to come. repairStaleIdle ends that when none comes.
		return st == apigen.AgentActivityStateBusy.String() || (st != apigen.AgentActivityStateEnded.String() && a.WaitingSince == nil)
	}
	// Its daemon has not said what it does, as after a restart of this
	// service. The row knows whether its turn ended.
	if a.WaitingSince != nil {
		return false
	}
	if at := s.daemonSeen(*a.WorkspaceID).connectedAt; !at.IsZero() && !at.Add(daemonReplays).After(s.now()) {
		return false // it is back, and knows of no turn
	}
	w, err := q.GetWorkspace(ctx, *a.WorkspaceID)
	if err != nil {
		return !isNoRows(err)
	}
	return w.Status == apigen.WorkspaceStatusActive.String() && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()
}

// obsoleteReleasedClosed: an ACTIVE agent whose item is VERIFIED or DONE is
// OBSOLETE once its branch's work was released (qits-1605), it no longer
// works and it holds no other open item (qits-5577).
func (s *Service) obsoleteReleasedClosed(ctx context.Context) {
	s.obsoleteConsumedClosed(ctx)
	s.obsoleteMergedClosed(ctx)
}

func (s *Service) obsoleteConsumedClosed(ctx context.Context) {
	rows, err := s.q.ListActiveConsumedAgentsByEntityStatuses(ctx, releasedClosingStatuses)
	if err != nil {
		s.warn("obsolete released", err)
		return
	}
	for _, r := range rows {
		if holdsNoItem(r) || s.stillWorks(ctx, s.q, r) {
			continue
		}
		held := s.heldItemsOf(ctx, r)
		if !held.mayEnd() {
			continue
		}
		now := s.now()
		// Asked again, locked: a message may have come since.
		a, err := s.markObsolete(ctx, r.ID, held, now, func(q *store.Queries, a store.AgentWorktree) bool {
			return a.BranchConsumedAt != nil && isReleasedClosing(a.EntityStatus) && !s.stillWorks(ctx, q, a)
		})
		if err != nil || a == nil {
			s.warn("obsolete released", err)
			continue
		}
		e := obsoleteEvent(*a)
		e.Version, e.CommitSha = a.ConsumedVersion, a.ConsumedCommit
		s.log().Info("a work item is closed and a release consumed its branch: its agent is obsolete",
			"work", e.item, "version", deref(e.Version), "branch", e.Branch, "agent", e.AgentID)
		s.announce(ctx, EventObsolete, now, e.repository, e.item, e)
	}
}

// obsoleteMergedClosed: the unconsumed half: a closed item's branch that
// holds nothing its main branch lacks. Fails closed.
func (s *Service) obsoleteMergedClosed(ctx context.Context) {
	if s.Branches == nil {
		return
	}
	candidates, err := s.q.ListActiveUnconsumedAgentsByEntityStatuses(ctx, releasedClosingStatuses)
	if err != nil {
		s.warn("obsolete merged", err)
		return
	}
	every := s.Settings.ClosedBranchCheckEvery
	s.mu.Lock()
	keep := map[uuid.UUID]bool{}
	for _, c := range candidates {
		keep[c.ID] = true
	}
	for id := range s.closedBranchCheckedAt {
		if !keep[id] {
			delete(s.closedBranchCheckedAt, id)
		}
	}
	s.mu.Unlock()
	for _, c := range candidates {
		if s.stillWorks(ctx, s.q, c) {
			continue // before the check is counted, so it comes as soon as the agent is done
		}
		now := s.now()
		s.mu.Lock()
		last, ok := s.closedBranchCheckedAt[c.ID]
		if ok && every > 0 && last.Add(every).After(now) {
			s.mu.Unlock()
			continue
		}
		s.closedBranchCheckedAt[c.ID] = now
		s.mu.Unlock()
		repo, found, err := s.Repositories.Find(ctx, c.Repository().Key())
		if err != nil || !found {
			continue
		}
		nothing, known := s.Branches.HoldsNothingBeyond(ctx, c.Repository().Key(), deref(c.WrapperBranch), defaultBranchOf(repo))
		if !known || !nothing {
			continue
		}
		// Last, so that the answer is fresh.
		held := s.heldItemsOf(ctx, c)
		if !held.mayEnd() {
			continue
		}
		now = s.now()
		a, err := s.markObsolete(ctx, c.ID, held, now, func(q *store.Queries, a store.AgentWorktree) bool {
			return a.BranchConsumedAt == nil && isReleasedClosing(a.EntityStatus) && deref(a.WrapperBranch) == deref(c.WrapperBranch) &&
				!s.stillWorks(ctx, q, a)
		})
		if err != nil || a == nil {
			s.warn("obsolete merged", err)
			continue
		}
		s.mu.Lock()
		delete(s.closedBranchCheckedAt, c.ID)
		s.mu.Unlock()
		event := obsoleteEvent(*a)
		s.log().Info("a work item is closed and its wrapper branch holds nothing main lacks: its agent is obsolete",
			"work", event.item, "branch", event.Branch, "agent", event.AgentID)
		s.announce(ctx, EventObsolete, now, event.repository, event.item, event)
	}
}

// keepsWorking: the OBSOLETE agent holds an open item, or it is not known whether it does, so the sweep
// neither stops nor removes it (qits-5577). With an open item it is ACTIVE again, but for another ACTIVE
// agent on its own one.
func (s *Service) keepsWorking(ctx context.Context, a store.AgentWorktree) bool {
	held := s.heldItemsOf(ctx, a)
	if held.mayEnd() {
		return false
	}
	if !held.known {
		s.skip(ctx, a, DeferredCheckUnanswered, held.String(), true)
		return true
	}
	var again *store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State != apigen.AgentStateObsolete.String() {
			return err
		}
		row.State, row.ObsoleteAt, row.CleanupPromptedAt = apigen.AgentStateActive.String(), nil, nil
		again = &row
		return update(ctx, q, row)
	})
	switch {
	case uniqueViolation(err):
		s.skip(ctx, a, DeferredItemNotClosed, held.String()+", and another agent is active on its own item", false)
	case err != nil:
		s.warn("cleanup", err)
	case again != nil:
		s.log().Info("an agent is ACTIVE again: "+held.String(), "agent", a.ID, "work", a.Item())
		s.settled(ctx, *again)
	}
	return true
}

// cleanUp: OBSOLETE agents of closed items, idle long enough, are removed or
// prompted (D4-D7). One that holds an open item is neither (keepsWorking).
func (s *Service) cleanUp(ctx context.Context) {
	obsolete, err := s.q.ListObsoleteAgents(ctx)
	if err != nil {
		s.warn("cleanup", err)
		return
	}
	current := map[workids.Ref]*string{}
	for _, a := range obsolete {
		if holdsNoItem(a) {
			continue
		}
		wid := workOf(a)
		if _, ok := current[wid]; ok || wid.IsZero() {
			continue
		}
		live, err := s.q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(wid))
		if err == nil && len(live) > 0 {
			current[wid] = live[0].EntityStatus
		} else {
			current[wid] = nil
		}
	}
	s.mu.Lock()
	keep := map[uuid.UUID]bool{}
	for _, a := range obsolete {
		if holdsNoItem(a) {
			continue
		}
		keep[a.ID] = true
	}
	for id := range s.lastSkip {
		if !keep[id] {
			delete(s.lastSkip, id)
		}
	}
	s.mu.Unlock()
	idleBefore := s.now().Add(-s.Settings.CleanupIdle)
	for _, a := range obsolete {
		if holdsNoItem(a) {
			continue
		}
		status := current[workOf(a)]
		if status == nil {
			status = a.EntityStatus
		}
		if !s.keepsWorking(ctx, a) {
			s.cleanUpOne(ctx, a, idleBefore, status)
		}
	}
}

func (s *Service) cleanUpOne(ctx context.Context, a store.AgentWorktree, idleBefore time.Time, status *string) {
	if !isClosed(status) {
		detail := "its item has no status"
		if status != nil {
			detail = "its item is " + *status + ", not closed"
		}
		s.skip(ctx, a, DeferredItemNotClosed, detail, false)
		return
	}
	if a.WorkspaceID == nil {
		s.markRemoved(ctx, a.ID, RemovedObsoleteNeverPlaced, false, "obsolete, and never placed", "")
		return
	}
	w, err := s.workspace(ctx, *a.WorkspaceID)
	if err != nil {
		s.warn("cleanup", err)
		return
	}
	if w == nil || w.Status != apigen.WorkspaceStatusActive.String() {
		s.markRemoved(ctx, a.ID, RemovedObsoleteWorkspaceGone, false, "obsolete, and its workspace is gone", "")
		return
	}
	if !mayHoldWorktree(a, w.ID) {
		stopped := false
		if s.daemonLive(w.ID) {
			stopped = s.removeOn(ctx, w.ID, a.ID, false, nil) == outcomeOK
		}
		s.markRemoved(ctx, a.ID, RemovedObsoleteNeverStarted, stopped,
			"obsolete, and never started on workspace "+itoa(w.ID)+" ("+w.RuntimeStatus+")", "")
		return
	}
	if a.LastActivityAt != nil && a.LastActivityAt.After(idleBefore) {
		s.skip(ctx, a, DeferredRecentlyActive, "it was active within "+javaDuration(s.Settings.CleanupIdle), false)
		return
	}
	if a.PendingText != nil && a.RunState != apigen.AgentRunStateStopped.String() {
		s.skip(ctx, a, DeferredTurnPending, "a turn is still to be said to it", false)
		return
	}
	if st, ok := s.activity.stateOf(a); ok && st == apigen.AgentActivityStateBusy.String() {
		s.skip(ctx, a, DeferredHarnessBusy, "its harness is busy with a turn", false)
		return
	}
	if !s.daemonLive(w.ID) {
		if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
			s.cleanUpOnFailedSlot(ctx, a, *w)
			return
		}
		// A STOPPED slot is not started for the check: it would queue for a
		// lease and take the next free one with nobody to work in it
		// (qits-3965). The check runs once the slot is up for another reason.
		s.deferIdle(ctx, a, idleBefore, DeferredDaemonNotConnected, "workspace "+itoa(w.ID)+"'s daemon is not connected ("+w.RuntimeStatus+")", false)
		return
	}
	whole := s.endsWith(ctx, a)
	answer := s.checkCleanup(ctx, w.ID, a.ID, whole)
	if answer.unknownAgent {
		s.markRemoved(ctx, a.ID, RemovedUnknownToDaemon, false, "its daemon no longer knows it", "")
		return
	}
	if !answer.found {
		s.deferIdle(ctx, a, idleBefore, DeferredCheckUnanswered, "its cleanup check went unanswered: "+answer.detail, true)
		return
	}
	check := answer.check
	if check.busy {
		s.skip(ctx, a, DeferredBusyInBackground, busyInBackground, false)
		return
	}
	if check.clean && !check.delivered && !isDropped(status) {
		s.deferIdle(ctx, a, idleBefore, DeferredInRelease, "its work is in a release that has not reached the default branch: "+
			describeInRelease(check), false)
		return
	}
	if check.clean {
		// Asked again: its daemon took its time, and nothing brings the worktrees back.
		if s.keepsWorking(ctx, a) {
			return
		}
		removed := s.removeOn(ctx, w.ID, a.ID, false, whole)
		switch removed {
		case outcomeOK, outcomeUnknownAgent:
			reason, detail := RemovedReleasedIdleClean, "released, idle and clean"
			if isDropped(status) {
				reason, detail = RemovedDroppedIdleClean, "dropped, idle and clean"
			}
			s.markRemoved(ctx, a.ID, reason, removed == outcomeOK, detail, "")
			return
		case outcomeBusy:
			s.skip(ctx, a, DeferredBusyInBackground, busyInBackground, false)
			return
		case outcomeRefused:
		default:
			s.deferIdle(ctx, a, idleBefore, DeferredRemovalUnanswered, "its removal was answered "+string(removed), removed == outcomeUnreachable)
			return
		}
	}
	if a.RunState == apigen.AgentRunStateStopped.String() {
		s.skip(ctx, a, DeferredLeftoverWorkStopped, "it holds leftover work and is stopped, so it cannot be prompted: "+
			describe(check)+" ("+whereItsWorkIs(a, w.ID)+")", false)
		return
	}
	promptAgain := a.CleanupPromptedAt == nil || (a.LastActivityAt != nil && a.LastActivityAt.After(*a.CleanupPromptedAt))
	if !promptAgain {
		s.deferIdle(ctx, a, idleBefore, DeferredLeftoverWorkPrompted, "it holds leftover work, was prompted to clean up and has not worked since", false)
		return
	}
	prompt := CleanupPrompt
	if isDropped(status) {
		prompt = DroppedCleanupPrompt
	}
	prompt += "\n\nWhat the check found: " + describe(check) + "."
	prompted := false
	s.warn("cleanup", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.PendingText != nil {
			return err // a message stored since goes first, and a later pass checks again
		}
		row.PendingText, row.CleanupPromptedAt = &prompt, ptr(s.now())
		prompted = true
		return update(ctx, q, row)
	}))
	if !prompted {
		return
	}
	s.log().Info("an agent has leftover work; it is prompted to clean up", "agent", a.ID)
}

// cleanupStoppedBy names the cleanup sweep as who stopped an agent.
const cleanupStoppedBy = "the cleanup sweep"

// deferIdle is skip for an idle OBSOLETE agent the sweep leaves in place with
// nothing more to do: its harness is stopped too, so its slot can give its
// lease back through releaseStoppedSlots (qits-4223). An agent whose harness
// is busy, that has a turn to hear or that was active within CleanupIdle
// keeps running.
func (s *Service) deferIdle(ctx context.Context, a store.AgentWorktree, idleBefore time.Time, reason, detail string, warn bool) {
	s.skip(ctx, a, reason, detail, warn)
	if a.RunState != apigen.AgentRunStateRunning.String() {
		return
	}
	stopped, err := s.stopWhen(ctx, a.ID, cleanupStoppedBy, func(row store.AgentWorktree) bool {
		return s.idleObsolete(row, idleBefore)
	})
	if err != nil {
		s.warn("cleanup stop", err)
		return
	}
	if stopped {
		s.log().Info("cleanup stopped an idle obsolete agent it leaves in place ("+reason+"): "+detail, "agent", a.ID)
	}
}

// idleObsolete: an OBSOLETE, RUNNING agent with no turn to hear, no busy
// harness (background work counts as busy) and no activity since idleBefore.
func (s *Service) idleObsolete(a store.AgentWorktree, idleBefore time.Time) bool {
	if a.State != apigen.AgentStateObsolete.String() || holdsNoItem(a) || a.RunState != apigen.AgentRunStateRunning.String() || a.PendingText != nil {
		return false
	}
	if a.LastActivityAt != nil && a.LastActivityAt.After(idleBefore) {
		return false
	}
	st, ok := s.activity.reportedOf(a)
	return !ok || st != apigen.AgentActivityStateBusy.String()
}

// skip says why the sweep left an OBSOLETE agent alone, once per agent and
// reason word (qits-1233, qits-1236).
func (s *Service) skip(ctx context.Context, a store.AgentWorktree, reason, detail string, warn bool) {
	s.mu.Lock()
	last, seen := s.lastSkip[a.ID]
	s.lastSkip[a.ID] = reason
	s.mu.Unlock()
	if seen && last == reason {
		return
	}
	if warn {
		s.log().Warn("cleanup leaves an agent for now: "+detail, "agent", a.ID)
	} else {
		s.log().Info("cleanup leaves an agent for now: "+detail, "agent", a.ID)
	}
	s.announce(ctx, EventCleanupDeferred, s.now(), a.Repository().Key(), a.Item(), &CleanupDeferred{AgentID: a.ID.String(),
		WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID), RepositoryID: deref(a.RepositoryID), Reason: reason, Detail: detail})
}

// cleanUpOnFailedSlot: the agent started on a slot that is FAILED with no
// daemon; the slot is started for the check, and after
// FailedSlotCleanupAfter the agent is removed unchecked (qits-2735).
func (s *Service) cleanUpOnFailedSlot(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	if s.awaitsLateDaemon(w) {
		return
	}
	since := a.CreatedAt
	if a.ObsoleteAt != nil {
		since = *a.ObsoleteAt
	}
	giveUpAt := since.Add(s.Settings.FailedSlotCleanupAfter)
	where := whereItsWorkIs(a, w.ID)
	if !s.now().Before(giveUpAt) {
		detail := "obsolete, and workspace " + itoa(w.ID) + " stayed FAILED (" + nullText(w.RuntimeError) + ") for " +
			javaDuration(s.Settings.FailedSlotCleanupAfter) + ": removed without its cleanup check, so anything it never " +
			"pushed is lost with the slot's volume (" + where + ")"
		s.log().Warn("an agent was removed unchecked: "+detail, "agent", a.ID)
		s.markRemoved(ctx, a.ID, RemovedFailedSlotUnchecked, false, detail, "")
		return
	}
	if s.askSlotStart(w.ID) {
		s.submitSlotStart(w.ID)
	}
	s.skip(ctx, a, DeferredSlotFailed, "workspace "+itoa(w.ID)+" is FAILED ("+nullText(w.RuntimeError)+"): it is started "+
		"for the cleanup check, and the agent is removed unchecked at "+instant(giveUpAt)+" if it is still FAILED ("+where+")", true)
}

func nullText(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

func whereItsWorkIs(a store.AgentWorktree, slot int64) string {
	item := a.Item()
	if a.EntityID != nil && strings.TrimSpace(*a.EntityID) != "" {
		item = *a.EntityID
	}
	return "slot " + itoa(slot) + ", agent " + a.ID.String() + ", item " + item + ", branch " + deref(a.WrapperBranch)
}

// releaseStoppedSlots: a live slot whose every agent is STOPPED or finished
// gives its lease back after StoppedSlotReleaseAfter (qits-3174, qits-3965).
func (s *Service) releaseStoppedSlots(ctx context.Context) {
	after := s.Settings.StoppedSlotReleaseAfter
	if after < 0 {
		s.mu.Lock()
		clear(s.stoppedSlotSince)
		s.mu.Unlock()
		return
	}
	now := s.now()
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.warn("release stopped", err)
		return
	}
	var candidates []store.Workspace
	for _, w := range slots {
		if w.Standing || w.Adhoc || w.ProjectAgents {
			continue
		}
		if s.onlyStoppedOrFinishedAgents(ctx, w) {
			candidates = append(candidates, w)
		}
	}
	s.mu.Lock()
	keep := map[int64]bool{}
	for _, w := range candidates {
		keep[w.ID] = true
	}
	for id := range s.stoppedSlotSince {
		if !keep[id] {
			delete(s.stoppedSlotSince, id)
		}
	}
	s.mu.Unlock()
	for _, w := range candidates {
		s.mu.Lock()
		since, ok := s.stoppedSlotSince[w.ID]
		if !ok {
			since = now
			s.stoppedSlotSince[w.ID] = now
		}
		s.mu.Unlock()
		if since.Add(after).After(now) {
			continue
		}
		again, err := s.activeWorkspace(ctx, w.ID)
		if err != nil || again == nil || !s.onlyStoppedOrFinishedAgents(ctx, *again) {
			s.mu.Lock()
			delete(s.stoppedSlotSince, w.ID)
			s.mu.Unlock()
			continue
		}
		if err := s.Lifecycle.Stop(ctx, w.ID, provisionFailedBy); err != nil {
			s.mu.Lock()
			s.stoppedSlotSince[w.ID] = now
			s.mu.Unlock()
			s.log().Warn("could not give back the lease of a workspace whose agents are all STOPPED or finished; tried again later",
				"workspace", w.ID, "error", err)
			continue
		}
		s.mu.Lock()
		delete(s.stoppedSlotSince, w.ID)
		s.mu.Unlock()
		s.log().Info("a workspace was stopped and its lease given back: every agent in it is STOPPED or finished", "workspace", w.ID)
	}
}

func (s *Service) onlyStoppedOrFinishedAgents(ctx context.Context, w store.Workspace) bool {
	if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return false
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
	if err != nil || len(live) == 0 {
		return false
	}
	for _, a := range live {
		if !(a.State == apigen.AgentStateActive.String() && a.RunState == apigen.AgentRunStateStopped.String()) && !s.finishedAndIdle(a) {
			return false
		}
	}
	return true
}

// finishedAndIdle: an OBSOLETE agent, or one whose item is closed, with no
// turn to hear and nothing running, needs no container (qits-3965).
func (s *Service) finishedAndIdle(a store.AgentWorktree) bool {
	if a.State != apigen.AgentStateObsolete.String() && !(a.State == apigen.AgentStateActive.String() && isClosed(a.EntityStatus)) {
		return false
	}
	if a.RunState != apigen.AgentRunStateStopped.String() {
		return false
	}
	st, ok := s.activity.stateOf(a)
	return !ok || st != apigen.AgentActivityStateBusy.String()
}

// removeEmptyWorkspaces: a slot with no live agent goes (D2), unless a queued
// agent is to start over again in it (qits-3002).
func (s *Service) removeEmptyWorkspaces(ctx context.Context) {
	orphanBefore := s.now().Add(-orphanSlotGrace)
	queued, err := s.q.ListQueuedAgents(ctx)
	if err != nil {
		s.warn("remove empty", err)
		return
	}
	kept := map[int64]bool{}
	for _, a := range queued {
		if own, givenUp := s.ownFailedSlot(ctx, a); own != nil && givenUp == "" {
			kept[own.ID] = true
		}
	}
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.warn("remove empty", err)
		return
	}
	for _, w := range slots {
		if w.Standing || w.Adhoc || w.ProjectAgents || kept[w.ID] {
			continue
		}
		all, err := s.q.ListAgentsByWorkspace(ctx, w.ID)
		if err != nil {
			continue
		}
		live := false
		for _, a := range all {
			if a.State != apigen.AgentStateRemoved.String() {
				live = true
			}
		}
		if live || (len(all) == 0 && w.CreatedAt.After(orphanBefore)) {
			continue
		}
		if err := s.Lifecycle.Discard(ctx, w.ID, removedNoAgentLeft); err != nil {
			why := err.Error()
			s.mu.Lock()
			last, seen := s.lastSlotRemovalFailure[w.ID]
			s.lastSlotRemovalFailure[w.ID] = why
			s.mu.Unlock()
			if !seen || last != why {
				s.log().Warn("could not remove an empty workspace", "workspace", w.ID, "error", err)
			}
			continue
		}
		s.mu.Lock()
		delete(s.lastSlotRemovalFailure, w.ID)
		delete(s.inPlace, w.ID)
		s.mu.Unlock()
		s.log().Info("a workspace was removed: no agent left in it", "workspace", w.ID)
		s.Lifecycle.AnnounceRemoved(ctx, w.ID, w.Repository().Key(), lifecycle.RemovedNoAgentLeft)
	}
}

// cleanUpRetiredStanding discards dedicated standing slots whose standing agents are all REMOVED,
// checking the whole workspace for unpushed/uncommitted work first and failing closed when work
// remains or cannot be checked (qits-5680). Worker workspaces are handled by closeWorker.
func (s *Service) cleanUpRetiredStanding(ctx context.Context) {
	orphanBefore := s.now().Add(-orphanSlotGrace)
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.warn("clean up retired standing", err)
		return
	}
	keep := map[int64]bool{}
	for _, w := range slots {
		if !w.Standing || w.Adhoc || w.ProjectAgents {
			continue
		}
		if worker, err := s.q.IsWorkerWorkspace(ctx, w.ID); err != nil || worker {
			continue
		}
		all, err := s.q.ListAgentsByWorkspace(ctx, w.ID)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(all, func(a store.AgentWorktree) bool { return a.State != apigen.AgentStateRemoved.String() }) {
			continue
		}
		keep[w.ID] = true
		s.cleanUpRetiredStandingSlot(ctx, w, all, orphanBefore)
	}
	s.mu.Lock()
	for id := range s.lastStandingSkip {
		if !keep[id] {
			delete(s.lastStandingSkip, id)
		}
	}
	s.mu.Unlock()
}

func (s *Service) cleanUpRetiredStandingSlot(ctx context.Context, w store.Workspace, all []store.AgentWorktree, orphanBefore time.Time) {
	if len(all) == 0 {
		if w.CreatedAt.After(orphanBefore) {
			return
		}
		s.discardRetiredStandingSlot(ctx, w, removedNoAgentLeft)
		return
	}
	var holder *store.AgentWorktree
	for i := range all {
		if mayHoldWorktree(all[i], w.ID) {
			holder = &all[i]
		}
	}
	if holder == nil {
		s.discardRetiredStandingSlot(ctx, w, removedStandingAgent)
		return
	}
	a := *holder
	if s.daemonLive(w.ID) {
		answer := s.checkCleanup(ctx, w.ID, a.ID, ptr(true))
		switch {
		case answer.found && answer.check.busy:
			if o := s.yieldOn(ctx, w.ID, a.ID); o != outcomeOK && o != outcomeUnknownAgent {
				s.log().Warn("could not yield busy retired standing agent's harness", "workspace", w.ID, "agent", a.ID, "outcome", o)
			}
			s.skipStanding(ctx, w, a, DeferredBusyInBackground, busyInBackground, false)
		case answer.found && answer.check.clean && answer.check.whole:
			s.discardRetiredStandingSlot(ctx, w, removedStandingAgent)
		case answer.found && !answer.check.clean:
			detail := "Workspace " + itoa(w.ID) + " was not removed after standing agent " + a.ID.String() +
				" was retired: it holds work that never reached the git host (" + describe(answer.check) +
				"). Discard anyway with: qits agents discard --force " + a.ID.String()
			s.skipStanding(ctx, w, a, DeferredLeftoverWorkStopped, detail, true)
			if s.Lifecycle != nil {
				if err := s.Lifecycle.Stop(ctx, w.ID, standingReconcileBy); err != nil {
					s.log().Warn("could not stop retired standing workspace with leftover work", "workspace", w.ID, "agent", a.ID, "error", err)
				}
			}
			s.setStandingRuntimeError(ctx, w, detail)
		default:
			why := answer.detail
			if answer.unknownAgent || answer.found {
				why = notWholeOf(answer, "agent")
			}
			detail := "Workspace " + itoa(w.ID) + " was not removed after standing agent " + a.ID.String() +
				" was retired: its whole workspace could not be checked (" + why +
				"). Discard anyway with: qits agents discard --force " + a.ID.String()
			s.skipStanding(ctx, w, a, DeferredCheckUnanswered, detail, true)
		}
		return
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String() || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String() {
		return
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() {
		s.mu.Lock()
		alreadyLeftover := s.lastStandingSkip[w.ID] == DeferredLeftoverWorkStopped
		s.mu.Unlock()
		if alreadyLeftover {
			return
		}
	}
	detail := "Workspace " + itoa(w.ID) + " was not removed after standing agent " + a.ID.String() +
		" was retired: its daemon is not connected (" + w.RuntimeStatus +
		"), so unpushed work cannot be checked. Start the workspace to check it automatically, or run: qits agents discard --force " + a.ID.String()
	s.skipStanding(ctx, w, a, DeferredDaemonNotConnected, detail, true)
	if strings.TrimSpace(deref(w.RuntimeError)) == "" {
		s.setStandingRuntimeError(ctx, w, detail)
	}
}

func (s *Service) discardRetiredStandingSlot(ctx context.Context, w store.Workspace, result string) {
	if s.Lifecycle == nil {
		return
	}
	if err := s.Lifecycle.Discard(ctx, w.ID, result); err != nil {
		why := err.Error()
		s.mu.Lock()
		last, seen := s.lastSlotRemovalFailure[w.ID]
		s.lastSlotRemovalFailure[w.ID] = why
		s.mu.Unlock()
		if !seen || last != why {
			s.log().Warn("could not remove a retired standing workspace", "workspace", w.ID, "error", err)
		}
		return
	}
	s.mu.Lock()
	delete(s.lastStandingSkip, w.ID)
	delete(s.lastSlotRemovalFailure, w.ID)
	delete(s.inPlace, w.ID)
	s.mu.Unlock()
	s.log().Info("a retired standing workspace was removed", "workspace", w.ID)
	s.Lifecycle.AnnounceRemoved(ctx, w.ID, w.Repository().Key(), lifecycle.RemovedNoAgentLeft)
}

func (s *Service) skipStanding(ctx context.Context, w store.Workspace, a store.AgentWorktree, reason, detail string, warn bool) {
	s.mu.Lock()
	last, seen := s.lastStandingSkip[w.ID]
	s.lastStandingSkip[w.ID] = reason
	s.mu.Unlock()
	if seen && last == reason {
		return
	}
	if warn {
		s.log().Warn("retired standing workspace cleanup deferred: "+detail, "workspace", w.ID, "agent", a.ID)
	} else {
		s.log().Info("retired standing workspace cleanup deferred: "+detail, "workspace", w.ID, "agent", a.ID)
	}
	s.announce(ctx, EventCleanupDeferred, s.now(), a.Repository().Key(), a.Item(), &CleanupDeferred{
		AgentID:      a.ID.String(),
		WorkID:       deref(a.WorkID),
		WorkspaceID:  ptr(itoa(w.ID)),
		RepositoryID: deref(a.RepositoryID),
		Reason:       reason,
		Detail:       detail,
	})
}

func (s *Service) setStandingRuntimeError(ctx context.Context, w store.Workspace, detail string) {
	n, err := s.q.SetWorkspaceRuntimeError(ctx, store.SetWorkspaceRuntimeErrorParams{
		ID:           w.ID,
		RuntimeError: bounded(detail, 2000),
	})
	if err != nil {
		s.warn("clean up retired standing", err)
		return
	}
	if n > 0 {
		s.changed(w.Repository().Key(), &w.ID, TopicRuntime)
	}
}
