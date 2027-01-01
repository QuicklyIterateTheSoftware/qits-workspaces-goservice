package agents

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The removal of an ad-hoc agent that resolves its leftover work first (qits-5852): the cleanup of the agents that
// hold an item (cleanup.go), but asked for by the leader, so there is no wait for idleness and one prompt only. It
// is on the agent's row (V0056) and goes on in the scheduler's passes, whoever's terminal is closed.

// CodeAdhocCannotResolve: the agent has leftover work, and cannot be told to resolve it.
const CodeAdhocCannotResolve = "ADHOC_CANNOT_RESOLVE"

// removalPatience is how long a removal waits for a daemon that does not answer, or for what still runs in the
// background after the agent's turn.
const removalPatience = 10 * time.Minute

// removalClaimed is how long an instance of this service that removes an agent may take. Later another one looks what
// became of it.
const removalClaimed = 3 * time.Minute

// removalAgain is the pause before a daemon that did not answer a removal is asked again. Events for the agent, which
// wait while one is under way, go on in it.
const removalAgain = 30 * time.Second

// beingRemovedText answers who wants something of an agent that is removed right now.
const beingRemovedText = "The agent is being removed: nothing of it was left, and its checkout goes now."

// stillRuns is why an agent stays that has ended its turn, and left something that does not end.
const stillRuns = "something of it still runs in the background"

// errBeingRemoved: a notice waits until the agent is removed, or stays after all.
var errBeingRemoved = errors.New("the agent is being removed")

// mostFound bounds the list of what is left in the prompt, and mostKept that in the reason of an agent that stayed.
const (
	mostFound, mostKept         = 20, 4
	foundLength, keptLength int = 4000, 600
)

// adhocRemovalPrompt tells the agent what the check found. branch is its own.
func adhocRemovalPrompt(branch, found, harness string) string {
	text := "Your person asked to remove you, with your checkout and your conversation, but the check before the removal found " +
		"what would be lost: " + found + ". Resolve that now, and start nothing new. Look at each thing first. What you " +
		"made and is wanted, commit and push to a branch of its own scope: that of its work item, or " + branch + "-<topic>. " +
		"What you made and nobody needs, discard. What you did not make, neither delete nor push: leave it, and say what and " +
		"where it is. The same for what you are not sure of. Never commit or push a secret, such as a key, a token, a password " +
		"or a login file: leave it, and say where it is. End what you still run in the background. Say in short what you did " +
		"with each, then end your turn. Once you are idle and nothing is left, you are removed without another question. If " +
		"something is left, you stay, and your person is told what it is."
	if harness == apigen.AgentHarnessAgy.String() {
		text += agyCancelGoalHint
	}
	return text
}

// removalCalledOff is said to an agent that may have heard adhocRemovalPrompt.
const removalCalledOff = "The removal is called off: you stay. Discard nothing more for it, and go on as before."

// removalGoesOn: the leader asked for the removal, and it is neither done nor over.
func removalGoesOn(a store.AgentWorktree) bool {
	return a.RemovalAskedAt != nil && a.RemovalKeptBecause == nil && a.State == apigen.AgentStateActive.String()
}

func removalView(a store.AgentWorktree) *apigen.AgentRemoval {
	if a.RemovalAskedAt == nil || a.State != apigen.AgentStateActive.String() {
		return nil
	}
	return &apigen.AgentRemoval{AskedAt: *a.RemovalAskedAt, KeptBecause: deref(a.RemovalKeptBecause)}
}

// foundBy is what a check found, for the agent.
func foundBy(c cleanupCheck) string {
	const works = "you are in a turn, or something of you still runs in the background"
	switch {
	case !c.busy:
		return listed(c, mostFound, foundLength)
	case c.clean:
		return works
	}
	return listed(c, mostFound, foundLength) + "; and " + works
}

// listed is describe with at most most things in at most length characters, each with its folder where the daemon says it.
func listed(c cleanupCheck, most, length int) string {
	var parts []string
	for _, d := range c.dirty {
		parts = append(parts, "uncommitted changes in "+cut(d, 200))
	}
	for _, u := range c.unpushed {
		text := itoa(int64(u.commits)) + " unpushed commit(s) in " + cut(u.repository, 200) + cut(onBranch(u.branch), 200)
		if u.worktree != "" {
			text += " (folder " + cut(u.worktree, 200) + ")"
		}
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return "nothing it could name"
	}
	out := ""
	for i, part := range parts {
		if i == most || utf8.RuneCountInString(out+part) > length {
			out += "; and " + itoa(int64(len(parts)-i)) + " more"
			break
		}
		if i > 0 {
			out += "; "
		}
		out += part
	}
	if c.whole {
		out += " (this is of the whole workspace, which ends with the agent: also of base clones and of folders that other agents made)"
	}
	return out
}

// ResolveAdhoc removes an agent as RemoveAdhoc does without force. One that would lose work, or is busy, is told to
// resolve that instead, and the scheduler removes it afterwards (resolveRemoval).
func (s *Service) ResolveAdhoc(ctx context.Context, caller AdhocCaller, ref, by string) (none apigen.AskedAdhocRemoval, _ error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return none, err
	}
	if err := notItself(caller, a, "remove"); err != nil {
		return none, err
	}
	askedBy := by
	if caller.isAgent() {
		askedBy = caller.startedBy()
	}
	var answer cleanupAnswer
	found := ""
	if a.RunState != apigen.AgentRunStateRunning.String() || !mayHoldWorktree(a, w.ID) {
		var removed AdhocRemoval
		if removed, answer, err = s.removeAdhoc(ctx, caller, a, w, false, by); err == nil {
			return apigen.AskedAdhocRemoval{Removed: &removed}, nil
		}
	} else if answer, err = s.mayDiscard(ctx, a, false); err == nil {
		done, err := s.removeClean(ctx, a, w, answer, askedBy)
		switch {
		case err != nil:
			return none, err
		case done.gone:
			return apigen.AskedAdhocRemoval{Removed: &done.out}, nil
		case done.unsure: // it goes on, and there is nothing to tell the agent
			v, err := s.adhocByID(ctx, a.ID)
			return apigen.AskedAdhocRemoval{Agent: &v}, err
		}
		found = "nothing that is not pushed, but you have begun something, or a question or a message waits for you or your person"
	}
	if r, ok := lifecycle.AsRefusal(err); err != nil && (!ok || (r.Code != CodeLeftoverWork && r.Code != CodeBusy)) {
		return none, err
	}
	if why := cannotResolve(a); why != "" {
		return none, conflict(CodeAdhocCannotResolve, "The agent has "+listed(answer.check, mostKept, keptLength)+", and cannot resolve that: "+why+".")
	}
	if found == "" {
		found = foundBy(answer.check)
	}
	prompt := notify.WrapNotification(adhocRemovalPrompt(deref(a.WrapperBranch), found, a.Harness))
	begun := false
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, a.ID)
		if err != nil || removalGoesOn(row) { // asked twice
			return err
		}
		s.appendTurn(&row, prompt, false)
		if err := update(ctx, q, row); err != nil {
			return err
		}
		begun = true
		return q.SetAdhocRemoval(ctx, store.SetAdhocRemovalParams{ID: row.ID, AskedAt: ptr(s.now()), AskedBy: &askedBy, Prompt: &prompt, SeenAt: s.lastFrameAt(row)})
	}); err != nil {
		return none, err
	}
	if begun {
		s.audit(a, "asked to resolve its leftover work before its removal", by, a.RunState, a.RunState)
		s.settled(ctx, a)
		s.Kick()
	}
	v, err := s.adhocByID(ctx, a.ID)
	return apigen.AskedAdhocRemoval{Agent: &v}, err
}

// lastFrameAt is when the agent's last frame was sent, by its daemon's clock: a daemon that connects again repeats it.
func (s *Service) lastFrameAt(a store.AgentWorktree) *time.Time {
	at := a.LastActivityAt
	if e, known := s.activity.entryOf(a); known && e.saidAt > 0 {
		at = ptr(time.UnixMilli(e.saidAt))
	}
	return at
}

// cannotResolve is why the agent hears nothing for now, "" when it does.
func cannotResolve(a store.AgentWorktree) string {
	switch {
	case a.RunState != apigen.AgentRunStateRunning.String():
		return "it is stopped"
	case waitsForQuota(a):
		return "it waits for " + quotaLabel(a)
	}
	return ""
}

// KeepAdhoc calls the removal of an agent off.
func (s *Service) KeepAdhoc(ctx context.Context, caller AdhocCaller, ref string) (AdhocAgent, error) {
	a, _, err := s.ownAdhoc(ctx, caller, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if err := notItself(caller, a, "keep"); err != nil {
		return AdhocAgent{}, err
	}
	if err := s.CallOffRemoval(ctx, a.ID); err != nil {
		return AdhocAgent{}, err
	}
	s.Kick()
	return s.adhocByID(ctx, a.ID)
}

// CallOffRemoval ends the agent's removal and forgets why an earlier one ended, for its leader wants it: they said so,
// or they wrote to it. Without one it does nothing. It is refused once the agent is being removed.
func (s *Service) CallOffRemoval(ctx context.Context, id uuid.UUID) error {
	if a, found, err := s.getAgent(ctx, id); err != nil || !found || a.RemovalAskedAt == nil {
		return err
	}
	return s.endRemoval(ctx, id, nil, true, nil)
}

// claimedForRemoval: the agent's daemon was told to remove it, or is about to be, and it is not known that it did not.
// Nobody but the removal itself takes that back.
func claimedForRemoval(a store.AgentWorktree) bool {
	return removalGoesOn(a) && a.RemovalClaimedAt != nil
}

// beingRemoved: an instance of this service removes the agent just now.
func (s *Service) beingRemoved(a store.AgentWorktree) bool {
	return claimedForRemoval(a) && a.RemovalClaimedAt.Add(removalClaimed).After(s.now())
}

// stopRemoving takes back on the locked row what the agent was told of a removal that goes on. tell: it hears that it
// stays when it may have heard of the removal.
func (s *Service) stopRemoving(a *store.AgentWorktree, tell bool) {
	if !removalGoesOn(*a) || a.RemovalPrompt == nil { // it was told nothing
		return
	}
	unheard := strings.Contains(deref(a.PendingText), deref(a.RemovalPrompt))
	if withdrawn := unheard && withdraw(a); !withdrawn && (unheard || tell) {
		s.appendTurn(a, notify.WrapNotification(removalCalledOff), false)
	}
}

// endRemoval ends the agent's removal, which it stays after: because, or nil when it was called off. tell: the agent
// hears that it goes on. claimed is the claim that it ends, nil for none: another one stands.
func (s *Service) endRemoval(ctx context.Context, id uuid.UUID, because *string, tell bool, claimed *time.Time) error {
	var a store.AgentWorktree
	ended := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.RemovalAskedAt == nil || row.State != apigen.AgentStateActive.String() ||
			(because != nil && !removalGoesOn(row)) {
			return err
		}
		if claimedForRemoval(row) && !sameTime(row.RemovalClaimedAt, claimed) {
			return conflict(CodeRemoved, beingRemovedText)
		}
		if removalGoesOn(row) {
			s.stopRemoving(&row, tell && !halted(row))
			if err := update(ctx, q, row); err != nil {
				return err
			}
		}
		set := store.SetAdhocRemovalParams{ID: id}
		if because != nil {
			set.AskedAt, set.AskedBy, set.KeptBecause = row.RemovalAskedAt, row.RemovalAskedBy, ptr(bounded(*because, keptLength+200))
		}
		a, ended = row, true
		return q.SetAdhocRemoval(ctx, set)
	})
	if err != nil || !ended {
		return err
	}
	why := "it was called off"
	if because != nil {
		why = *because
	}
	s.log().Info("an ad-hoc agent stays, whose removal was asked for: "+why, "agent", id)
	s.settled(ctx, a)
	return nil
}

// assignedDuringRemoval calls the removal off when the agent got the work item at at, after it was asked for.
func (s *Service) assignedDuringRemoval(ctx context.Context, a store.AgentWorktree, item string, at time.Time) error {
	if !isAdhoc(a) {
		return nil
	}
	is, found, err := s.getAgent(ctx, a.ID) // the list of the agents may be older
	if err != nil || !found || !removalGoesOn(is) || at.Before(*is.RemovalAskedAt) {
		return err
	}
	if claimedForRemoval(is) && !s.beingRemoved(is) {
		return nil // the event does not wait until its daemon answers; if that refuses, assignedSince ends the removal
	}
	return s.endRemoval(ctx, a.ID, ptr(newItemText(item)), true, nil)
}

func newItemText(item string) string {
	return "the work item " + cut(item, 100) + " was assigned to it since"
}

// assignedSince is why the agent stays that got a work item after its removal was asked for, "" when it got none.
func (s *Service) assignedSince(ctx context.Context, a store.AgentWorktree) (because string, _ error) {
	held, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
	for _, c := range held {
		if !c.ClaimedAt.Before(*a.RemovalAskedAt) {
			return newItemText(c.QualifiedID), err
		}
	}
	return "", err
}

// noteRemovalTurn keeps on the locked row whether the turn in which the agent resolves its work has ended, by when this
// service received the frame: the daemon's clock is that of another machine. A question that waits ends no turn.
func (s *Service) noteRemovalTurn(ctx context.Context, q *store.Queries, a *store.AgentWorktree, awaiting *bool, when time.Time) error {
	if !removalGoesOn(*a) {
		return nil
	}
	if a.RemovalHeardAt == nil && !strings.Contains(deref(a.PendingText), deref(a.RemovalPrompt)) {
		a.RemovalHeardAt = ptr(s.now())
	}
	switch repeated := a.RemovalSeenAt != nil && !when.After(*a.RemovalSeenAt); {
	case awaiting == nil:
	case !*awaiting || s.dialogOpen(*a):
		s.answers(a.ID)
		a.RemovalIdleAt = nil
	case !repeated: // else the daemon connected again, and says once more what it said last
		a.RemovalIdleAt, a.RemovalSeenAt = ptr(s.now()), &when
	}
	return q.SetAdhocRemovalTurn(ctx, store.SetAdhocRemovalTurnParams{ID: a.ID, HeardAt: a.RemovalHeardAt, IdleAt: a.RemovalIdleAt, SeenAt: a.RemovalSeenAt})
}

// noteRemovalHeard: the locked row's agent has taken a message. ended: the turn that it began has ended by now. Else
// the end of the turn before counts no more.
func (s *Service) noteRemovalHeard(ctx context.Context, q *store.Queries, a *store.AgentWorktree, ended bool) error {
	if !removalGoesOn(*a) {
		return nil
	}
	if a.RemovalHeardAt == nil && !strings.Contains(deref(a.PendingText), deref(a.RemovalPrompt)) {
		a.RemovalHeardAt = ptr(s.now())
	}
	s.answers(a.ID)
	if !ended {
		a.RemovalIdleAt = nil
	}
	return q.SetAdhocRemovalTurn(ctx, store.SetAdhocRemovalTurnParams{ID: a.ID, HeardAt: a.RemovalHeardAt, IdleAt: a.RemovalIdleAt, SeenAt: a.RemovalSeenAt})
}

// withdraw takes the removal's prompt out of what the agent has still to hear. Its daemon types what it was once
// given, so then it cannot be taken back, unless the agent is stopped.
func withdraw(a *store.AgentWorktree) bool {
	prompt := deref(a.RemovalPrompt)
	if saidStands(*a) && a.SaidAt != nil && !halted(*a) && strings.Contains(*a.SaidText, prompt) {
		return false
	}
	text := deref(a.PendingText)
	for _, with := range []string{"\n\n" + prompt, prompt + "\n\n", prompt} {
		if before, after, ok := strings.Cut(text, with); ok {
			text = before + after
			break
		}
	}
	if a.PendingText = nil; text != "" {
		a.PendingText = &text
	}
	if !saidStands(*a) {
		clearSaid(a)
	}
	return true
}

// resolveRemovals takes each asked removal one step on. The caller holds adhocLock.
func (s *Service) resolveRemovals(ctx context.Context) {
	rows, err := s.q.ListAdhocRemovals(ctx)
	if err != nil {
		s.warn("ad-hoc removals", err)
		return
	}
	s.mu.Lock()
	for id := range s.removalAway {
		if !slices.ContainsFunc(rows, func(a store.AgentWorktree) bool { return a.ID == id }) {
			delete(s.removalAway, id)
		}
	}
	s.mu.Unlock()
	for _, a := range rows {
		because, err := s.resolveRemoval(ctx, a)
		if err == nil && because != "" {
			err = s.endRemoval(ctx, a.ID, &because, false, nil)
		}
		s.warn("ad-hoc removal", err)
	}
}

// resolveRemoval removes the agent when it ended its turn and nothing is left. because is why it stays for good, ""
// while the removal goes on or is done. In doubt it stays, and no wait but that for a turn that goes on is without end.
func (s *Service) resolveRemoval(ctx context.Context, a store.AgentWorktree) (because string, _ error) {
	now := s.now()
	if claimedForRemoval(a) {
		return "", s.resolveClaimed(ctx, a)
	}
	if because, err := s.assignedSince(ctx, a); err != nil {
		return "", err
	} else if because != "" {
		return "", s.endRemoval(ctx, a.ID, &because, true, nil)
	}
	if a.RunState != apigen.AgentRunStateRunning.String() {
		return "it was stopped before it was done", nil
	}
	if why := cannotResolve(a); why != "" {
		return why, nil
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || s.heldForReplace(w) { // it goes on in the new container
		return "", err
	}
	if w == nil || !s.daemonLive(w.ID) || !s.isStarted(a.ID) {
		return s.awayTooLong(a.ID, now, "its workspace's daemon does not answer"), nil
	}
	state, known := s.activity.stateOf(a)
	works := known && state == apigen.AgentActivityStateBusy.String()
	switch {
	case s.dialogOpen(a):
		return s.awayTooLong(a.ID, now, "a dialog in its terminal waits for an answer"), nil
	case works:
		s.answers(a.ID)
		return "", nil
	case a.PendingText != nil:
		if because := s.notHearing(a, now); because != "" {
			return because, nil
		}
		return s.awayTooLong(a.ID, now, "it did not take what it was told in time"), nil
	case !known:
		return s.awayTooLong(a.ID, now, "nothing is heard of what its harness does"), nil
	case a.RemovalIdleAt == nil && s.activity.workOf(a) == lifecycle.WorkBackground:
		return s.awayTooLong(a.ID, now, stillRuns), nil
	case a.RemovalIdleAt == nil:
		return s.awayTooLong(a.ID, now, "it was told of its leftover work, but no end of a turn on it was reported"), nil
	}
	answer, err := s.mayDiscard(ctx, a, false)
	if err != nil {
		r, ok := lifecycle.AsRefusal(err)
		switch {
		case !ok || r.Status != http.StatusConflict:
			return "", err
		case r.Code == CodeLeftoverWork:
			if is, found, err := s.getAgent(ctx, a.ID); err != nil || !found || !sameTime(is.RemovalIdleAt, a.RemovalIdleAt) || is.PendingText != nil {
				return "", err // it has begun something since
			}
			return "it ended its turn, and still has work that is not pushed: " + listed(answer.check, mostKept, keptLength), nil
		case r.Code == CodeBusy:
			return s.awayTooLong(a.ID, now, stillRuns), nil
		}
		return s.awayTooLong(a.ID, now, "its workspace's daemon does not answer"), nil
	}
	claimed, err := s.claimRemoval(ctx, a, nil)
	if err != nil || claimed == nil {
		return "", err // it goes on, or this removal is over
	}
	s.answers(a.ID) // the wait for its daemon's answer is another one
	done, err := s.removeClaimed(ctx, a, *w, !answer.unknownAgent, *claimed, deref(a.RemovalAskedBy))
	if err != nil || done.why == "" {
		return "", err
	}
	return s.awayTooLong(a.ID, now, done.why), nil
}

// claimRemoval takes the agent for its removal, if it is as it was read: nothing was said to it since, it has begun no
// turn, and the removal goes on. asked begins the removal with the claim. nil: it is not so any more. A keep, a message,
// a start and an assignment are refused from then on, and whichever of them came first ends the claim here.
func (s *Service) claimRemoval(ctx context.Context, a store.AgentWorktree, asked *store.SetAdhocRemovalParams) (claimed *time.Time, _ error) {
	at := s.now().Truncate(time.Microsecond)
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || row.RunState != a.RunState || row.PendingText != nil ||
			!sameTime(row.WaitingSince, a.WaitingSince) || !sameTime(row.RemovalIdleAt, a.RemovalIdleAt) || claimedForRemoval(row) || s.dialogOpen(row) {
			return err
		}
		if state, known := s.activity.stateOf(row); known && state == apigen.AgentActivityStateBusy.String() {
			return nil
		}
		if asked != nil {
			if removalGoesOn(row) {
				return nil
			}
			asked.ClaimedAt, claimed = &at, &at
			return q.SetAdhocRemoval(ctx, *asked)
		}
		if !removalGoesOn(row) || !sameTime(row.RemovalAskedAt, a.RemovalAskedAt) {
			return nil
		}
		claimed = &at
		return q.SetAdhocRemovalClaim(ctx, store.SetAdhocRemovalClaimParams{ID: a.ID, ClaimedAt: &at})
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// removing is what became of a removal by its daemon.
type removing struct {
	out  AdhocRemoval
	gone bool
	// unsure: no answer came, so the daemon may have deleted the checkout, or do it yet. The claim stays, and the
	// next pass after removalAgain asks once more.
	unsure bool
	why    string // the daemon did not do it: it says so, and the claim is given back
}

// removeClaimed removes the agent that this instance has claimed. known: its daemon knows the agent, as far as is known.
func (s *Service) removeClaimed(ctx context.Context, a store.AgentWorktree, w store.Workspace, known bool, claimed time.Time, by string) (removing, error) {
	mine := func(row store.AgentWorktree) bool { return sameTime(row.RemovalClaimedAt, &claimed) }
	leave := func(claim *time.Time) error {
		return s.tx(ctx, func(q *store.Queries) error {
			row, found, err := lockAgent(ctx, q, a.ID)
			if err != nil || !found || !mine(row) {
				return err
			}
			return q.SetAdhocRemovalClaim(ctx, store.SetAdhocRemovalClaimParams{ID: a.ID, ClaimedAt: claim})
		})
	}
	stopped := false
	if known {
		// Without force: the daemon looks once more, should the agent have begun something since.
		switch o := s.removeOn(ctx, w.ID, a.ID, false, s.endsWith(ctx, a)); o {
		case outcomeOK:
			stopped = true
		case outcomeUnknownAgent:
		case outcomeBusy, outcomeRefused:
			return removing{why: "its workspace's daemon does not remove it (" + string(o) + ")"}, leave(nil)
		default:
			return removing{unsure: true}, leave(ptr(s.now().Add(-removalClaimed).Truncate(time.Microsecond)))
		}
	}
	detail := "removed by a person, once it had resolved its leftover work"
	if strings.HasPrefix(by, adhocAgentByPrefix) {
		detail = "removed by an admin agent, once it had resolved its leftover work"
	}
	if s.markRemovedWhen(ctx, a.ID, RemovedDiscarded, stopped, detail, by,
		func(_ context.Context, _ *store.Queries, row store.AgentWorktree) (bool, error) {
			return mine(row), nil
		}) {
		return removing{}, nil
	}
	s.answers(a.ID)
	out, err := s.afterAdhoc(ctx, a, w, by)
	return removing{out: out, gone: true}, err
}

// resolveClaimed goes on with a removal that was claimed before, and whose end is not known: no answer came, or the
// instance that did it died. Whether the agent runs says nothing, for its harness ends with the removal.
func (s *Service) resolveClaimed(ctx context.Context, a store.AgentWorktree) error {
	now := s.now()
	if a.RemovalClaimedAt.Add(removalClaimed + removalAgain).After(now) {
		return nil // another instance is at it, or it was asked just now
	}
	const unknown = "it is not known whether it is gone: its workspace's daemon was told to remove it, and does not answer since"
	giveUp := func() error {
		if because := s.awayTooLong(a.ID, now, unknown); because != "" {
			return s.endRemoval(ctx, a.ID, &because, false, a.RemovalClaimedAt)
		}
		return nil
	}
	if a.WorkspaceID == nil {
		return giveUp()
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil {
		return err
	}
	if w == nil || !s.daemonLive(w.ID) {
		return giveUp()
	}
	claimed := now.Truncate(time.Microsecond)
	taken := false
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || !claimedForRemoval(row) || !sameTime(row.RemovalClaimedAt, a.RemovalClaimedAt) {
			return err
		}
		a, taken = row, true
		return q.SetAdhocRemovalClaim(ctx, store.SetAdhocRemovalClaimParams{ID: a.ID, ClaimedAt: &claimed})
	}); err != nil || !taken {
		return err
	}
	done, err := s.removeClaimed(ctx, a, *w, true, claimed, deref(a.RemovalAskedBy))
	switch {
	case err != nil || done.gone:
		return err
	case done.unsure:
		is, found, err := s.getAgent(ctx, a.ID)
		if err != nil || !found || !claimedForRemoval(is) {
			return err
		}
		a = is
		return giveUp()
	case done.why != "" && a.RemovalPrompt == nil: // nobody told the agent to resolve anything
		return s.endRemoval(ctx, a.ID, &done.why, false, nil)
	}
	return nil // it goes on as one that was not claimed
}

// removeClean removes at once an agent that runs and has nothing left. Neither gone nor unsure: it has something to do or
// to hear, and so is not idle for good.
func (s *Service) removeClean(ctx context.Context, a store.AgentWorktree, w store.Workspace, answer cleanupAnswer, by string) (removing, error) {
	claimed, err := s.claimRemoval(ctx, a, &store.SetAdhocRemovalParams{ID: a.ID, AskedAt: ptr(s.now()), AskedBy: &by})
	if err != nil || claimed == nil {
		return removing{}, err
	}
	done, err := s.removeClaimed(ctx, a, w, !answer.unknownAgent, *claimed, by)
	if err != nil || done.gone || done.unsure {
		s.Kick()
		return done, err
	}
	return done, s.tx(ctx, func(q *store.Queries) error { // it is told, and so asked for anew
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || !removalGoesOn(row) || row.RemovalClaimedAt != nil {
			return err
		}
		return q.SetAdhocRemoval(ctx, store.SetAdhocRemovalParams{ID: a.ID})
	})
}

// awayTooLong is why once the removal has waited for removalPatience, for this or another reason, "" before.
func (s *Service) awayTooLong(id uuid.UUID, now time.Time, why string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.removalAway[id]
	if !ok { // also when the reasons take turns
		s.removalAway[id] = now
		return ""
	}
	if since.Add(removalPatience).After(now) {
		return ""
	}
	return why
}

func (s *Service) answers(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.removalAway, id)
}

// notHearing is why the agent, which could, has not taken what it has to hear for as long as a message may take
// (Settings.UnheardAfter): a person has to do something in its terminal first. "" while it works or may still take it.
func (s *Service) notHearing(a store.AgentWorktree, now time.Time) string {
	after := s.Settings.UnheardAfter
	if after <= 0 {
		after = removalPatience
	}
	held := deref(a.SaidHeldReason)
	since := *a.RemovalAskedAt
	// By this service's clock alone: that of the daemon may be hours ahead.
	times := []time.Time{s.daemonSeen(*a.WorkspaceID).connectedAt, s.activity.freeAt(a)}
	if a.RemovalIdleAt != nil {
		times = append(times, *a.RemovalIdleAt)
	}
	for _, at := range times {
		if at.After(since) {
			since = at
		}
	}
	background := held == "BACKGROUND_WORK"
	if background {
		after = max(after, removalPatience)
	}
	if since.Add(after).After(now) {
		return ""
	}
	const unheard = "it could not be told of its leftover work: "
	switch {
	case s.dialogOpen(a) || held == "DIALOG":
		return unheard + "a dialog in its terminal waits for an answer"
	case held == "NOTIFICATIONS_BLOCKED":
		return unheard + "notifications are blocked in its terminal"
	case held == "DRAFT" || held == "LINE_BUSY":
		return unheard + "its input line has text that is not sent"
	case held == "MENU":
		return unheard + "a menu is open in its terminal"
	case background:
		return unheard + "something of it still runs in the background"
	}
	return unheard + "it did not take the message"
}
