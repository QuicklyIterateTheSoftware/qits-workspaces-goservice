package agents

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// driveRunning starts the RUNNING agents and says what they have still to
// hear.
func (s *Service) driveRunning(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("drive", err)
		return
	}
	for _, a := range placed {
		if a.RunState == apigen.AgentRunStateRunning.String() {
			s.drive(ctx, a)
		}
	}
}

func (s *Service) drive(ctx context.Context, a store.AgentWorktree) {
	if s.renewingNow(a.ID) {
		return
	}
	w, err := s.workspace(ctx, *a.WorkspaceID)
	if err != nil {
		s.warn("drive", err)
		return
	}
	if isAdhoc(a) && !s.driveAdhoc(ctx, a, w) {
		return
	}
	if w == nil || w.Status != apigen.WorkspaceStatusActive.String() {
		s.requeueGone(ctx, a)
		return
	}
	if isProject(a) && s.heldForReplace(w) {
		// Nothing starts on the old container's daemon while its lease ends.
		if !s.daemonLive(w.ID) {
			s.startSlotForTurn(ctx, a, *w)
		}
		return
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
		if s.holdsForDaemon(*w) {
			return
		}
		if !mayHoldWorktree(a, w.ID) {
			s.requeueFromFailed(ctx, a, *w)
			return
		}
		if lifecycle.DaemonIsOver(*w) { // also while it is still connected, here or to the other process
			s.sayDown(ctx, a, *w)
			s.startSlotForTurn(ctx, a, *w)
			return
		}
	}
	if !s.daemonLive(w.ID) {
		s.sayDown(ctx, a, *w)
		s.startSlotForTurn(ctx, a, *w)
		return
	}
	if !s.isStarted(a.ID) {
		if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String() ||
			w.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String() {
			return // the daemon would refuse it; RUNNING brings the next pass (qits-5438, qits-5517)
		}
		if s.pausesAfterCrash(a.ID) {
			return
		}
		s.start(ctx, a, *w, true)
		return
	}
	fresh, found, err := s.getAgent(ctx, a.ID)
	if err != nil || !found {
		return
	}
	s.say(ctx, fresh, w.ID)
}

// byItself is what an agent's text says of a slot that is started again for it without anybody asking.
const byItself = "started again by itself"

// sayDown says on an agent that ran in the slot, which is down, whether that is started again for it. A slot that
// just stopped is told of only when the text from before is no longer true.
func (s *Service) sayDown(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	if isAdhoc(a) || !mayHoldWorktree(a, w.ID) {
		return
	}
	n := itoa(w.ID)
	failed := w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String()
	stopped := w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.LeaseID == nil && w.QueuedAt == nil
	goesOn := lifecycle.DownByFailure(w) && (alwaysPlaced(a) || retried(a, w))
	const waits = "; the agent's worktree is there, so it waits for that workspace, which is "
	pace := ", after pauses of up to 30 minutes."
	if !alwaysPlaced(a) {
		pace = ", after pauses of up to 30 minutes, unless somebody else holds its item."
	}
	switch {
	case goesOn && lifecycle.ImageNotPulled(w):
		s.recordRefusal(ctx, w.ID, a, "The image of workspace "+n+" could not be pulled"+waits+byItself+pace)
	case goesOn:
		s.recordRefusal(ctx, w.ID, a, "Workspace "+n+" did not start"+waits+byItself+pace)
	case failed:
		s.recordRefusal(ctx, w.ID, a, "Workspace "+n+" failed to start again"+waits+"started again while the agent has a turn to hear.")
	case stopped && !alwaysPlaced(a) && strings.Contains(deref(a.StartRefusal), byItself):
		// Said, not cleared: an agent without a text is nudged, and the nudge would start what somebody stopped.
		s.recordRefusal(ctx, w.ID, a, "Workspace "+n+" is stopped"+waits+"started again once the agent has a turn to hear.")
	}
}

// retried: the agent ran, and its slot is started again after a failure though it has nothing to hear, since nobody else
// would do it (qits-5949). Not once its item is closed: the clean-up starts the slot of a finished agent.
func retried(a store.AgentWorktree, w store.Workspace) bool {
	return a.State == apigen.AgentStateActive.String() && a.RunState == apigen.AgentRunStateRunning.String() &&
		sameInt(a.WorkspaceID, &w.ID) && !isClosed(a.EntityStatus) && lifecycle.DownByFailure(w)
}

// tellFacts tells the placed agent's daemon its item's facts, and whether that took them. A daemon types a new title as
// a /rename, so they wait while its terminal may show the menu of a usage limit: the next start tells them.
func (s *Service) tellFacts(ctx context.Context, a store.AgentWorktree, title, status *string, blocked bool, blockSource *string) bool {
	if s.untold(a) {
		if !waitsForQuota(a) { // else it is started again after the reset
			s.mu.Lock()
			delete(s.started, a.ID)
			s.mu.Unlock()
		}
		return false
	}
	s.noteFacts(a.ID) // before and after: the daemon may type the /rename during the call
	defer s.noteFacts(a.ID)
	return s.entity(ctx, *a.WorkspaceID, a.ID, title, status, blocked, blockSource) == outcomeOK
}

// noteFacts: the agent's daemon gets its entity facts.
func (s *Service) noteFacts(id uuid.UUID) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.factsAt[id] = now
}

// unsettledFor is how long the agent's daemon may still be typing a /rename, which it does when the
// agent gets idle and when an idle agent gets new facts. A daemon older than qits-4749 types a turn
// into the same line, and the harness takes both as one command. The times are in memory only: after
// a restart of this service the agent is attached to again, which counts as new facts.
func (s *Service) unsettledFor(a store.AgentWorktree, now time.Time) time.Duration {
	if s.Settings.SettleBeforeTurn <= 0 {
		return 0
	}
	last := s.activity.idleAt(a)
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := s.factsAt[a.ID]; at.After(last) {
		last = at
	}
	if last.IsZero() {
		return 0
	}
	return last.Add(s.Settings.SettleBeforeTurn).Sub(now)
}

// requeueGone: the agent's slot is gone, and its worktree with it.
func (s *Service) requeueGone(ctx context.Context, a store.AgentWorktree) {
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found {
			return err
		}
		row.WorkspaceID = nil
		row.RunState = apigen.AgentRunStateQueued.String()
		unplaced(&row)
		row.QueuedAt = ptr(s.now())
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("requeue", err)
		return
	}
	s.mu.Lock()
	delete(s.started, a.ID)
	s.mu.Unlock()
	s.announce(ctx, EventRequeued, s.now(), a.Repository().Key(), a.Item(), &Requeued{AgentID: a.ID.String(), WorkID: deref(a.WorkID),
		WorkspaceID: idOf(a.WorkspaceID), RepositoryID: deref(a.RepositoryID), Reason: RequeuedWorkspaceGone,
		Detail: "Workspace " + itoa(*a.WorkspaceID) + " is gone; the agent is queued for another workspace."})
}

// requeueFromFailed: the agent's slot never came up and holds none of its
// work (qits-1233); it is queued to start it again in place or for another, or,
// at the limit of failures of one cause in a row, STOPPED with its item blocked
// (qits-3007). It counts the failure of an agent that is placed there, and of one
// that is QUEUED to start over there (qits-5440).
func (s *Service) requeueFromFailed(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	why := "it failed to start"
	if w.RuntimeError != nil && strings.TrimSpace(*w.RuntimeError) != "" {
		why = *w.RuntimeError
	}
	cause := failureCause(w.RuntimeError)
	limit := int32(s.Settings.ProvisionFailureLimit)
	var times int32
	var slots string
	taken := false
	var written store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found {
			return err
		}
		id, ok := lastSlot(row.ProvisionFailureSlots)
		queued := ok && id == w.ID && row.State == apigen.AgentStateActive.String() && row.RunState == apigen.AgentRunStateQueued.String()
		if !queued && !sameInt(row.WorkspaceID, &w.ID) {
			return nil
		}
		times = nextFailure(row.ProvisionFailures, row.ProvisionFailureCause, cause)
		slots = failureSlots(row.ProvisionFailureSlots, times > 1, w.ID)
		row.WorkspaceID = nil
		unplaced(&row)
		if !alwaysPlaced(row) && limit > 0 && times >= limit {
			row.RunState = apigen.AgentRunStateStopped.String()
			row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = 0, nil, nil
		} else {
			row.RunState = apigen.AgentRunStateQueued.String()
			if !queued {
				row.QueuedAt = ptr(s.now())
			}
			if alwaysPlaced(row) && limit > 0 && times >= limit {
				row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = 0, nil, nil
			} else {
				row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = times, &cause, &slots
			}
		}
		written, taken = row, true
		return update(ctx, q, row)
	})
	s.mu.Lock()
	delete(s.started, a.ID)
	s.mu.Unlock()
	if err != nil || !taken {
		s.warn("requeue", err)
		return
	}
	now := s.now()
	s.noteProvisionFailure(a.Repository().Key(), cause, now)
	if !alwaysPlaced(a) && limit > 0 && times >= limit {
		s.stopForFailures(ctx, a, w.ID, "Its workspace did not come up "+itoa(int64(times))+" times in a row with the same cause ("+why+
			"); slots tried: "+describeSlots(slots, times)+". The agent is stopped rather than queued for another workspace", times, now)
		return
	}
	s.mu.Lock()
	next := backoff{times: 1, notBefore: now}
	if before, ok := s.requeued[a.ID]; ok {
		next = again(before, now)
	}
	s.requeued[a.ID] = next
	if !alwaysPlaced(a) { // the failure has a backoff of its own, s.requeued
		delete(s.slotStarts, w.ID)
		delete(s.inPlace, w.ID)
	}
	s.mu.Unlock()
	detail := "Workspace " + itoa(w.ID) + " did not come up (" + why
	givenUp := ""
	if !alwaysPlaced(a) {
		givenUp = s.whyGivenUp(ctx, written, w)
	}
	switch {
	case isStanding(a):
		detail += "); the agent is queued for another workspace"
	case givenUp != "":
		s.noteGivenUp(a, w, givenUp)
		detail += "); the agent is queued for another workspace, since " + givenUp
	default:
		detail += "); the agent is queued to start it again in place, keeping its partial clone"
	}
	if next.times > 1 {
		detail += ", not before " + instant(next.notBefore) + " (failure " + itoa(int64(next.times)) + " in a row)"
	}
	detail += "."
	s.sayRequeued(ctx, a, w, detail)
}

// stopForFailures tells that the agent was written STOPPED after times failures in a row, and blocks its item
// with the reason: what happened, and what to do. The block comes last: who is woken by it finds the reason on
// the agent (qits-5571).
func (s *Service) stopForFailures(ctx context.Context, a store.AgentWorktree, rowID int64, what string, times int32, now time.Time) {
	ctx, cancel := outlast(ctx)
	defer cancel()
	s.mu.Lock()
	delete(s.requeued, a.ID)
	delete(s.gaveUp, a.ID)
	delete(s.pendingSince, a.ID)
	delete(s.firstStarts, a.ID)
	s.mu.Unlock()
	reason := what + ": fix the cause, lift the block of the item, then restart the agent."
	s.log().Warn("an agent is STOPPED after provision failures in a row", "agent", a.ID, "work", a.Item(), "failures", times, "reason", reason)
	s.audit(a, "stopped", provisionFailedBy, a.RunState, apigen.AgentRunStateStopped.String())
	s.recordRefusal(ctx, rowID, a, reason)
	if s.Projects != nil && a.Item() != "" {
		outcome, err := s.Projects.Block(ctx, a.Item(), reason)
		if err != nil {
			s.log().Warn("an agent is STOPPED after provision failures, but its work item could not be blocked",
				"agent", a.ID, "work", a.Item(), "error", err)
		} else {
			s.log().Info("a stopped agent's work item", "work", a.Item(), "agent", a.ID, "outcome", outcome)
		}
	}
	s.Feed.AgentsChanged(a.ID.String())
	if row, found, err := s.getAgent(ctx, a.ID); err == nil && found {
		s.settled(ctx, row)
	}
}

// finishWithin is how long what an event speaks of may still be written once the service ends.
const finishWithin = 5 * time.Second

// outlast is ctx, but ended finishWithin after it: for the rest of a change whose first part is committed, which
// no later pass does again.
func outlast(ctx context.Context) (context.Context, context.CancelFunc) {
	longer, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(finishWithin, cancel) })
	return longer, func() { stop(); cancel() }
}

// noteProvisionFailure logs one ERROR when a repository's workspaces failed
// the same way ProvisionAlarmCount times within ProvisionAlarmWindow.
func (s *Service) noteProvisionFailure(repositoryID, cause string, now time.Time) bool {
	count := s.Settings.ProvisionAlarmCount
	if count <= 0 {
		return false
	}
	key := repositoryID + " | " + cause
	since := now.Add(-s.Settings.ProvisionAlarmWindow)
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := append(s.provisionFailures[key], now)
	for len(seen) > 0 && seen[0].Before(since) {
		seen = seen[1:]
	}
	if len(seen) > 1000 {
		seen = seen[len(seen)-1000:]
	}
	s.provisionFailures[key] = seen
	if len(seen) < count {
		return false
	}
	if last, ok := s.provisionAlarmedAt[key]; ok && last.After(since) {
		return false
	}
	s.provisionAlarmedAt[key] = now
	s.log().Error("workspaces of a repository failed to provision again and again, each time the same way",
		"repository", repositoryID, "count", len(seen), "window", s.Settings.ProvisionAlarmWindow, "cause", cause)
	return true
}

// start starts the agent on the slot's daemon and records it as started.
// withTurn: a RUNNING agent's pending text is its instruction. A stop wins
// over a start (qits-1970).
func (s *Service) start(ctx context.Context, a store.AgentWorktree, w store.Workspace, withTurn bool) {
	fresh, found, err := s.getAgent(ctx, a.ID)
	if err != nil || !found || halted(fresh) || s.restsAfterError(fresh) { // its harness may still run, and would be told
		return
	}
	if !holdsToken(fresh) {
		if isStanding(fresh) && !isWorker(fresh) {
			refs, _ := s.standingRefs(ctx, fresh.ID)
			s.mintStandingToken(ctx, a.ID, refs)
		} else if isProject(fresh) {
			s.mintProjectToken(ctx, a.ID)
		} else {
			s.mintToken(ctx, a.ID)
		}
		if fresh, found, err = s.getAgent(ctx, a.ID); err != nil || !found {
			return
		}
		if isWorker(fresh) && !holdsToken(fresh) && edgeConfigured(s.Domain) {
			return // without its token it could not even see its items; a later pass starts it
		}
	}
	anew := startsAnew(fresh)
	if anew {
		if fresh.SessionID = nil; !s.endedSessionGone(ctx, fresh, w.ID) {
			return
		}
	}
	withTurn = withTurn && !waitsForQuota(fresh) // it hears it after the reset (wakeFromQuota)
	var instruction *string
	if withTurn {
		instruction = fresh.PendingText
	}
	surface := startSurface
	if isProject(fresh) {
		surface = deref(fresh.Surface)
	}
	if isStanding(fresh) {
		surface = surfaceOrDefault(fresh.Surface)
		if withTurn && instruction == nil && (fresh.SessionID == nil || strings.TrimSpace(*fresh.SessionID) == "") {
			prompt, ok := s.standingInitialPrompt(ctx, surface)
			if !ok {
				return // nothing is claimed or said yet; a later pass starts it
			}
			instruction = &prompt
		}
	}
	if withTurn && agyWithoutPerson(fresh) { // a harness that runs already gets neither
		switch resumes := nonBlank(fresh.SessionID) != nil; {
		case resumes && instruction == nil:
			instruction = ptr(notify.WrapNotification(ResumeText))
		case !resumes && isProject(fresh):
			instruction = ptr(agyFirstTurn(fresh)) // a text that waits stays pending and is said next
		}
	} else if withTurn && instruction == nil && cutShort(fresh) {
		instruction = ptr(notify.WrapNotification(ResumeText))
	}
	workID, entityID := fresh.Item(), fresh.EntityID
	if isAdhoc(fresh) {
		var qualified string
		surface = ""
		workID, qualified = s.adhocWork(ctx, fresh)
		entityID = trimmed(&qualified)
		if withTurn && deref(nonBlank(fresh.SessionID)) == "" {
			// The guide comes first; a text that waits stays pending and is said next.
			instruction = ptr(adhocFirstTurn(qualified))
		}
	}
	facts, blockSource := FactsOf(fresh.EntityTitle, fresh.EntityStatus, fresh.EntityBlocked), fresh.BlockSource
	if isProject(fresh) {
		entityID, facts, blockSource = s.roomFacts(ctx, fresh)
	}
	var name *string
	project := roomProject(fresh, entityID)
	connected := s.daemonSeen(w.ID).connectedAt
	switch {
	case s.untold(fresh): // nothing new, which would be typed
		name, facts = fresh.SessionName, nil
	case namedForWork(fresh):
		name = s.workOutSessionName(ctx, fresh)
	}
	// The text that waits goes along as a message with an id; the platform's own first turns have none.
	begun := s.now().Truncate(time.Microsecond)
	var message *store.AgentWorktree
	var messageID *string
	earlier := false
	if instruction != nil && instruction == fresh.PendingText {
		var ok bool
		if message, earlier, ok = s.claimStart(ctx, a.ID, begun); !ok {
			return
		}
		instruction = nil
		if message != nil {
			instruction, messageID = message.SaidText, ptr(message.SaidID.String())
		}
	}
	if withTurn && agyWithoutPerson(fresh) && nonBlank(fresh.SessionID) == nil && isStanding(fresh) && instruction != nil {
		instruction = ptr(*instruction + "\n\n" + agyNotesHint(fresh))
	}
	req := StartRequest{AgentID: fresh.ID.String(), Standing: isStanding(fresh) || isProject(fresh), Adhoc: isAdhoc(fresh), WorkID: workID, EntityID: entityID,
		WrapperBranch: deref(fresh.WrapperBranch), Harness: fresh.Harness, Model: deref(fresh.Model), Effort: deref(fresh.Effort), Env: s.agentEnv(fresh), Surface: surface,
		Mode: startMode, SessionID: fresh.SessionID, NewSession: anew, Instruction: instruction, InstructionID: messageID, SessionName: name,
		EntityFacts: facts, BlockSource: blockSource, Projects: s.projectsToStart(ctx, fresh, w.ID), Project: project}
	isAgy := fresh.Harness == apigen.AgentHarnessAgy.String()
	req.AgyTermsAccepted = isAgy && s.AgyTermsAccepted != nil && s.AgyTermsAccepted(ctx)
	answer := s.startOnDaemon(ctx, w.ID, req)
	if answer.unread {
		s.startUnread(ctx, a, w, answer.detail)
		return
	}
	if answer.outcome != outcomeOK {
		if answer.outcome == outcomeRefused {
			if why := messageOf([]byte(answer.detail)); isAgy && why != "" && w.Node != nil {
				answer.detail = "On the node " + *w.Node + ": " + why // its sign-in and its terms are of one node
			}
			s.recordRefusal(ctx, w.ID, a, answer.detail)
		}
		return
	}
	if !answer.launched {
		s.noteFacts(a.ID)
	}
	s.mu.Lock()
	if name != nil {
		s.nameTold[a.ID] = toldName{*name, connected}
	}
	delete(s.lastRefusal, a.ID)
	delete(s.requeued, a.ID)
	delete(s.firstStarts, a.ID)
	delete(s.slotStarts, w.ID)
	s.mu.Unlock()
	live, given := false, false // given: a harness was given the instruction
	ended := false              // it answered with the session that was ended
	var lostSession, newSession string
	var written store.AgentWorktree
	err = s.tx(ctx, func(q *store.Queries) error {
		lostSession, newSession = "", ""
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || halted(row) {
			return err
		}
		if isEnded(row, answer.sessionID) {
			// Another process resumed it before the end was written. What it was told now is said again to the new one.
			ended = true
			if message != nil && sameUUID(row.SaidID, message.SaidID) {
				clearSaid(&row)
				return update(ctx, q, row)
			}
			return nil
		}
		s.mu.Lock()
		s.started[a.ID] = w.ID
		delete(s.worktreesIn, a.ID)
		s.mu.Unlock()
		// A start that is not recorded, and a harness the row does not name: an earlier start launched it, and
		// its answer was lost.
		if answer.launched || (row.StartedAt == nil && answer.commandID != nil && !sameString(answer.commandID, row.CommandID)) {
			if err := s.goalAnew(ctx, q, row); err != nil {
				return err
			}
		}
		if answer.launched {
			if err := s.launchedAnew(ctx, q, &row, anew); err != nil {
				return err
			}
			// Its first hook may have come before this answer.
			if err := setTurnOpen(ctx, q, &row, answer.commandID != nil && s.activity.worksAs(w.ID, a.ID.String(), *answer.commandID)); err != nil {
				return err
			}
		}
		row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = 0, nil, nil
		given = withTurn && answer.launched
		if message != nil && sameUUID(row.SaidID, message.SaidID) {
			given = settleStart(&row, answer, earlier, begun)
			if given {
				row.SaidHeldReason = nil
			}
		}
		if answer.commandID != nil {
			row.CommandID = answer.commandID
		}
		if !anew && !isAdhoc(row) && nonBlank(row.SessionID) != nil && answer.launched {
			prev := *nonBlank(row.SessionID)
			if answer.sessionID != nil && *answer.sessionID != prev {
				lostSession, newSession = prev, *answer.sessionID
			} else if answer.resumedKnown && !answer.resumed && answer.sessionID == nil {
				lostSession, newSession = prev, ""
			}
		}
		if answer.sessionID != nil || (answer.launched && answer.resumedKnown && !answer.resumed) {
			row.SessionID = answer.sessionID
		}
		row.StartedWorkspaceID = &w.ID
		if row.StartedAt == nil || answer.launched {
			row.StartedAt = ptr(s.now())
		}
		row.StartRefusal, row.StartRefusedAt = nil, nil
		if given {
			row.LastActivityAt = ptr(s.now())
		}
		written = row
		live = true
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("start", err)
		return
	}
	if ended {
		s.log().Warn("an agent's ended session runs again; it is stopped, and a later pass begins the new one", "agent", a.ID, "workspace", w.ID)
		return
	}
	if !live {
		s.yieldLaunched(ctx, a, w)
		return
	}
	if lostSession != "" {
		s.log().Error("an agent lost its conversation",
			"agent", written.ID,
			"name", deref(written.AgentName),
			"workspace", w.ID,
			"harness", written.Harness,
			"command", deref(written.CommandID),
			"previousSession", lostSession,
			"session", newSession,
			"cause", "unresumed_launch")
		what := "lost its conversation: started unresumed (was " + lostSession + ")"
		if newSession != "" {
			what = "lost its conversation: started unresumed (" + lostSession + " -> " + newSession + ")"
		}
		s.audit(written, what, "the platform", written.RunState, written.RunState)
	}
	if len(answer.missing) > 0 {
		s.noteMissingProjects(w.ID, a.ID, req.Projects, answer.missing)
	}
	s.bringWorktrees(ctx, a.ID, req.Projects) // for an item that was assigned meanwhile
	if message != nil {
		s.learnDaemon(w.ID, answer.instructionState != "")
		switch {
		case answer.instructionState == messageTaken:
			s.taken(ctx, a.ID, *message.SaidID, time.Time{})
		case answer.instructionState == "" && given && !confirms(*message):
			s.accepted(ctx, a.ID, *message.SaidID)
		}
	}
	if isAdhoc(a) && s.exitedAlready(a.ID, answer.commandID) {
		if row, found, err := s.getAgent(ctx, a.ID); err == nil && found {
			s.adhocStopped(ctx, row, "its harness ended at once")
		}
		return
	}
	verb := "started"
	if !answer.launched {
		verb = "attached"
	} else if answer.resumed {
		verb = "resumed"
	}
	s.log().Info("an agent "+verb, "agent", a.ID, "workspace", w.ID, "withTurn", withTurn)
	commandID := answer.commandID
	if commandID == nil {
		commandID = fresh.CommandID
	}
	s.announce(ctx, EventStarted, s.now(), fresh.Repository().Key(), fresh.Item(), &Started{AgentID: fresh.ID.String(),
		WorkID: deref(fresh.WorkID), WorkspaceID: ptr(itoa(w.ID)), RepositoryID: deref(fresh.RepositoryID), CommandID: commandID,
		Launched: answer.launched, Resumed: answer.resumed})
	s.changed(a.Repository().Key(), &w.ID, TopicAgents)
}

// startUnread: the daemon took the agent's start and its answer could not be
// read, so the harness may run. The agent is not counted as started, so the
// next pass asks the same daemon again, which attaches to a harness that runs
// and never launches a second one. The row says that the slot may hold the
// agent's worktree, so it is neither queued for another slot nor removed
// unchecked.
func (s *Service) startUnread(ctx context.Context, a store.AgentWorktree, w store.Workspace, detail string) {
	live := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || halted(row) {
			return err
		}
		live = true
		row.StartedWorkspaceID = &w.ID
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("start", err)
		return
	}
	if !live {
		s.yieldLaunched(ctx, a, w)
		return
	}
	s.recordRefusal(ctx, w.ID, a, "The agent may be running, but it is not known: "+detail+". Its daemon is asked again.")
}

// yieldLaunched stops the harness of an agent that was stopped while its
// workspace launched it.
func (s *Service) yieldLaunched(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	s.log().Info("an agent was stopped while its workspace launched it; its harness is stopped again", "agent", a.ID, "workspace", w.ID)
	if s.yieldOn(ctx, w.ID, a.ID) == outcomeUnreachable {
		s.log().Warn("an agent is stopped, but its daemon did not stop the harness it just launched", "agent", a.ID, "workspace", w.ID)
	}
}

// recordRefusal stores why a start was refused, once per distinct text.
func (s *Service) recordRefusal(ctx context.Context, rowID int64, a store.AgentWorktree, detail string) {
	said := detail
	if strings.TrimSpace(said) == "" {
		said = "The workspace daemon refused to start the agent and gave no reason."
	}
	said = cut(said, 4000)
	s.mu.Lock()
	last, seen := s.lastRefusal[a.ID]
	s.lastRefusal[a.ID] = said
	s.mu.Unlock()
	if seen && last == said {
		return
	}
	s.log().Info("a workspace refused to start an agent", "workspace", rowID, "agent", a.ID, "detail", said)
	s.warn("refusal", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || sameString(row.StartRefusal, &said) {
			return err
		}
		row.StartRefusal, row.StartRefusedAt = &said, ptr(s.now())
		return update(ctx, q, row)
	}))
	s.announce(ctx, EventStartRefused, s.now(), a.Repository().Key(), a.Item(), &StartRefused{AgentID: a.ID.String(),
		WorkID: deref(a.WorkID), WorkspaceID: ptr(itoa(rowID)), RepositoryID: deref(a.RepositoryID), Detail: said})
	s.changed(a.Repository().Key(), &rowID, TopicAgents)
}

// bringUp: a delivery wants the agent's slot up; a stopped or
// failed one is started.
func (s *Service) bringUp(ctx context.Context, a store.AgentWorktree) {
	if a.WorkspaceID == nil || isAdhoc(a) {
		return
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || s.daemonLive(w.ID) || s.holdsForDaemon(*w) {
		return
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
		// At once, as Java does: the answer shows the slot asked for.
		s.startQuietly(ctx, w.ID)
	}
}

// parked: a RUNNING agent whose slot stopped or failed under it, with no
// daemon there, waits for a turn or a restart to bring that slot up.
func (s *Service) parked(ctx context.Context, a store.AgentWorktree) bool {
	if a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil || isAdhoc(a) {
		return false
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || s.daemonLive(w.ID) {
		return false
	}
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String()
}

// startSlotForTurn: a slot with no daemon, whose RUNNING agent has a turn to
// hear there, is started under the per-slot backoff (qits-2265). A stopped
// slot's agent with nothing to hear stays RUNNING and lease-less until a turn
// arrives (qits-4237), unless it never ran (startForFirst); a standing agent
// (qits-4213) and a project agent restart their slot regardless. So does a
// dispatched agent whose slot is down by a failure (retried), unless somebody
// else holds its item by now.
func (s *Service) startSlotForTurn(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	stopped := w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.LeaseID == nil
	if isAdhoc(a) || (!stopped && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String()) || s.holdsForDaemon(w) {
		return
	}
	fresh, found, err := s.getAgent(ctx, a.ID)
	if err != nil || !found || halted(fresh) || !sameInt(fresh.WorkspaceID, &w.ID) ||
		fresh.RunState != apigen.AgentRunStateRunning.String() {
		return
	}
	retry := fresh.PendingText == nil && !alwaysPlaced(fresh)
	if retry {
		// FAILED, only one whose start could not be read comes here: the others were queued again.
		if awaitsFirstStart(fresh) {
			s.startForFirst(ctx, fresh, w)
			return
		}
		if !retried(fresh, w) {
			return
		}
	}
	if fresh.ProvisionFailures > 0 && firstStartOpen(fresh) && s.firstStartPauses(fresh.ID) {
		return // countStopBeforeStart
	}
	if !s.askSlotStart(w.ID) {
		return
	}
	if retry && s.heldByAnother(ctx, a.ID) { // asked at the pace of the starts
		s.log().Info("an agent's workspace is down by a failure and is not started again: somebody else holds its item", "agent", a.ID,
			"work", a.Item(), "workspace", w.ID)
		return
	}
	s.log().Info("an agent has a turn to hear, a start to make or a failed start to try again in a workspace with no daemon: starting it",
		"agent", a.ID, "workspace", w.ID, "runtime", w.RuntimeStatus, "reason", deref(w.RuntimeError))
	if retry {
		s.submitStart(slotStart{rowID: w.ID, retryFor: &fresh.ID})
		return
	}
	s.submitSlotStart(w.ID)
}

// firstStartPauses tells whether the pause before the next start for an agent that never ran holds.
func (s *Service) firstStartPauses(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstStarts[id].notBefore.After(s.now())
}

// startForFirst starts the stopped slot of an agent that never ran, though it has nothing to hear: its work is
// still to be done, and nobody else brings the slot up (qits-5463). It asks as startSlotForTurn does, with a
// pause that also holds when the slot came up and stopped before the agent started. Not while the lifecycle
// starts the slot by itself, nor while somebody else holds or blocked the agent's item.
func (s *Service) startForFirst(ctx context.Context, a store.AgentWorktree, w store.Workspace) {
	if w.QueuedAt != nil || s.startsNow(w) || blockedByAnother(a) || s.firstStartPauses(a.ID) {
		return
	}
	now := s.now()
	s.mu.Lock()
	asked, ok := s.firstStarts[a.ID]
	s.mu.Unlock()
	held := s.heldByAnother(ctx, a.ID)
	if !held && !s.askSlotStart(w.ID) {
		return
	}
	next := backoff{times: 1, notBefore: now.Add(requeueBackoff)}
	if ok {
		next = again(asked, now)
	}
	s.mu.Lock()
	s.firstStarts[a.ID] = next
	s.mu.Unlock()
	if held {
		s.log().Info("an agent never ran, and its workspace is not started: somebody else holds its item", "agent", a.ID,
			"work", a.Item(), "workspace", w.ID)
		return
	}
	s.log().Info("an agent never ran and its workspace is stopped: starting it for the agent's first start",
		"agent", a.ID, "work", a.Item(), "workspace", w.ID, "asks", next.times)
	s.submitSlotStart(w.ID)
}

// stopNeverRun writes an agent STOPPED whose workspace by stopped before it ever ran, with nothing to hear:
// else the scheduler would start the workspace again for it (qits-5463). A restart or a
// person's turn starts both.
func (s *Service) stopNeverRun(ctx context.Context, a store.AgentWorktree, rowID int64, by string) {
	stopped, err := s.stopWhen(ctx, a.ID, by, func(row store.AgentWorktree) bool {
		return awaitsFirstStart(row) && sameInt(row.WorkspaceID, &rowID)
	})
	if err != nil || !stopped {
		s.warn("stop never run", err)
		return
	}
	s.recordRefusal(ctx, rowID, a, "Workspace "+itoa(rowID)+" was stopped by "+by+" before the agent ran, so the agent is stopped too. "+
		"Restart the agent to start both.")
}

// stopAsked: by stopped a slot that was STOPPED already. Its agents that never ran would have it started again, so
// they are stopped as in containerStopped; every other agent stays as it is.
func (s *Service) stopAsked(ctx context.Context, rowID int64, by string) {
	if by == "" || by == provisionFailedBy {
		return
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		s.warn("stop never run", err)
		return
	}
	for _, a := range live {
		if awaitsFirstStart(a) {
			s.stopNeverRun(ctx, a, rowID, by)
		}
	}
}

// countStopBeforeStart counts, as a failure to provision, that the agent's workspace came up and stopped by itself
// before the agent ran: the next start waits for the pause of such failures, and at their limit the agent is
// STOPPED and its item blocked (qits-5463). The agents of one workspace count the same stop, so that they pause
// together. A stop with an error on the row, such as no room, or with a start that waits is not counted.
func (s *Service) countStopBeforeStart(ctx context.Context, a store.AgentWorktree, rowID int64, why string) {
	w, err := s.workspace(ctx, rowID)
	if err != nil || w == nil || w.QueuedAt != nil || w.RuntimeError != nil {
		s.warn("count a stop", err)
		return
	}
	const cause = "it stopped before the agent ran"
	limit := int32(s.Settings.ProvisionFailureLimit)
	var times int32
	counted, stopped := false, false
	err = s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || !firstStartOpen(row) || !sameInt(row.WorkspaceID, &rowID) {
			return err
		}
		times = nextFailure(row.ProvisionFailures, row.ProvisionFailureCause, cause)
		slots := failureSlots(row.ProvisionFailureSlots, times > 1, rowID)
		row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = times, ptr(cause), &slots
		if stopped = limit > 0 && times >= limit; stopped {
			row.RunState = apigen.AgentRunStateStopped.String()
			unplaced(&row)
			row.ProvisionFailures, row.ProvisionFailureCause, row.ProvisionFailureSlots = 0, nil, nil
		}
		counted = true
		return update(ctx, q, row)
	})
	if err != nil || !counted {
		s.warn("count a stop", err)
		return
	}
	now := s.now()
	if stopped {
		s.stopForFailures(ctx, a, rowID, "Workspace "+itoa(rowID)+" came up and stopped again "+itoa(int64(times))+
			" times in a row before the agent ran ("+why+"). The agent is stopped rather than its workspace started again", times, now)
		return
	}
	next := again(backoff{times: int(times)}, now)
	s.mu.Lock()
	s.firstStarts[a.ID] = next
	s.mu.Unlock()
	s.log().Info("a workspace came up and stopped before its agent ran: it is started again after a pause", "agent", a.ID, "work", a.Item(),
		"workspace", rowID, "failures", times, "notBefore", instant(next.notBefore), "reason", why)
}

// askSlotStart counts an ask to start a slot under its backoff; false while
// the backoff holds.
func (s *Service) askSlotStart(rowID int64) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	asked, ok := s.slotStarts[rowID]
	if ok && asked.notBefore.After(now) {
		return false
	}
	next := backoff{times: 1, notBefore: now.Add(requeueBackoff)}
	if ok {
		next = again(asked, now)
	}
	s.slotStarts[rowID] = next
	delete(s.cameUp, rowID) // a daemon that was there before this start says nothing of it
	return true
}

// containerStopped: a live slot's container stopped; its RUNNING agents stay
// RUNNING and are forgotten as started (qits-2265). A work agent waits there,
// lease-less, until a turn restarts its slot, or its first start; one that never
// ran is STOPPED when somebody stopped the slot, and a stop by itself counts as a
// failed start of it (qits-5463). A standing or a
// project agent's slot is restarted by the scheduler, which resumes its session
// (qits-4213, qits-4237). The pause before the next start ends when somebody
// stopped it, and when it had come up. One that ended before its daemon connected, or
// whose row says that its start failed, keeps the pause (qits-5440, qits-5949).
func (s *Service) containerStopped(ctx context.Context, rowID int64, repositoryID, by, reason string) {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		s.log().Warn("could not forget the agents of a stopped workspace", "workspace", rowID, "error", err)
		return
	}
	s.mu.Lock()
	cameUp := s.cameUp[rowID]
	delete(s.cameUp, rowID)
	s.mu.Unlock()
	forgot := false
	for _, a := range live {
		if a.RunState != apigen.AgentRunStateRunning.String() {
			continue
		}
		forgot = true
		s.forget(a.ID)
		if isAdhoc(a) {
			continue // the next pass writes it STOPPED
		}
		// provisionFailedBy gives back slots with STOPPED agents alone: an agent placed there meanwhile stays.
		if by != "" && by != provisionFailedBy && awaitsFirstStart(a) {
			s.stopNeverRun(ctx, a, rowID, by)
			continue
		}
		if by == "" && cameUp && firstStartOpen(a) {
			s.countStopBeforeStart(ctx, a, rowID, reason)
			continue
		}
		s.log().Info("an agent stays RUNNING in its stopped workspace until a turn or its first start restarts it", "agent", a.ID, "workspace", rowID,
			"standing", alwaysPlaced(a), "reason", reason)
	}
	if by != "" || cameUp && !s.downByFailure(ctx, rowID) {
		s.mu.Lock()
		delete(s.slotStarts, rowID)
		s.mu.Unlock()
	}
	if forgot {
		s.changed(repositoryID, &rowID, TopicAgents)
	}
	s.Kick()
}

func (s *Service) downByFailure(ctx context.Context, rowID int64) bool {
	w, err := s.workspace(ctx, rowID)
	return err == nil && w != nil && lifecycle.DownByFailure(*w)
}

var _ = uuid.Nil
