package agents

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The removal of an ad-hoc agent that resolves its leftover work first (qits-5852): the cleanup of the agents that
// hold an item (cleanup.go), but asked for by the leader, so there is no wait for idleness and one prompt only. It
// is on the agent's row (V0054) and goes on in the scheduler's passes, whoever's terminal is closed.

// CodeAdhocCannotResolve: the agent has leftover work, and cannot be told to resolve it.
const CodeAdhocCannotResolve = "ADHOC_CANNOT_RESOLVE"

// removalPatience is how long a removal waits for a daemon that does not answer, or for what still runs in the
// background after the agent's turn.
const removalPatience = 10 * time.Minute

// adhocRemovalPrompt tells the agent what the check found. branch is its own.
func adhocRemovalPrompt(branch, found string) string {
	return "Your person asked to remove you, with your checkout and your conversation, but the check before the removal found " +
		"what would be lost: " + found + ". Resolve that now, and start nothing new. Look at each thing first. What is " +
		"wanted, commit and push to a branch of its own scope: that of its work item, or " + branch + "-<topic>. What you " +
		"made and nobody needs, discard. Delete nothing that you did not make without looking at what it is; when in doubt, " +
		"push it. End what you still run in the background. Say in short what you did with each, then end your turn. Once you " +
		"are idle and nothing is left, you are removed without another question. If something is left, you stay, and your " +
		"person is told what it is."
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
	switch {
	case !c.busy:
		return describe(c)
	case c.clean:
		return "you are in a turn, or something of you still runs in the background"
	}
	return describe(c) + "; and you are in a turn, or something of you still runs in the background"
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
	removed, answer, err := s.removeAdhoc(ctx, a, w, false, by)
	if err == nil {
		return apigen.AskedAdhocRemoval{Removed: &removed}, nil
	}
	if r, ok := lifecycle.AsRefusal(err); !ok || (r.Code != CodeLeftoverWork && r.Code != CodeBusy) {
		return none, err
	}
	if why := cannotResolve(a); why != "" {
		return none, conflict(CodeAdhocCannotResolve, "The agent has "+foundBy(answer.check)+", and cannot resolve that: "+why+".")
	}
	prompt := adhocRemovalPrompt(deref(a.WrapperBranch), foundBy(answer.check))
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
		return q.SetAdhocRemoval(ctx, store.SetAdhocRemovalParams{ID: row.ID, AskedAt: ptr(s.now()), AskedBy: &by, Prompt: &prompt})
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
// or they wrote to it. Without one it does nothing.
func (s *Service) CallOffRemoval(ctx context.Context, id uuid.UUID) error {
	if a, found, err := s.getAgent(ctx, id); err != nil || !found || a.RemovalAskedAt == nil {
		return err
	}
	s.adhocLock.Lock() // not while a pass removes it
	defer s.adhocLock.Unlock()
	return s.endRemoval(ctx, id, nil)
}

// endRemoval ends the agent's removal, which it stays after: because, or nil when it was called off.
func (s *Service) endRemoval(ctx context.Context, id uuid.UUID, because *string) error {
	var a store.AgentWorktree
	ended := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.RemovalAskedAt == nil || row.State != apigen.AgentStateActive.String() ||
			(because != nil && !removalGoesOn(row)) {
			return err
		}
		if removalGoesOn(row) {
			unheard := strings.Contains(deref(row.PendingText), deref(row.RemovalPrompt))
			if withdrawn := unheard && withdraw(&row); !withdrawn && (unheard || because == nil) && !halted(row) {
				s.appendTurn(&row, removalCalledOff, false)
			}
			if err := update(ctx, q, row); err != nil {
				return err
			}
		}
		set := store.SetAdhocRemovalParams{ID: id}
		if because != nil {
			set.AskedAt, set.AskedBy, set.KeptBecause = row.RemovalAskedAt, row.RemovalAskedBy, because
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
			err = s.endRemoval(ctx, a.ID, &because)
		}
		s.warn("ad-hoc removal", err)
	}
}

// resolveRemoval removes the agent when it ended its turn and nothing is left. because is why it stays for good, ""
// while the removal goes on or is done.
func (s *Service) resolveRemoval(ctx context.Context, a store.AgentWorktree) (because string, _ error) {
	now := s.now()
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
	if a.PendingText != nil {
		s.answers(a.ID)
		return s.notHearing(a, now), nil
	}
	if !idleAfter(a, *a.RemovalAskedAt, now) {
		s.answers(a.ID)
		return "", nil
	}
	answer, err := s.mayDiscard(ctx, a, false)
	if err != nil {
		r, ok := lifecycle.AsRefusal(err)
		switch {
		case !ok || r.Status != http.StatusConflict:
			return "", err
		case r.Code == CodeLeftoverWork:
			return "it ended its turn, and still has work that is not pushed: " + describe(answer.check), nil
		case r.Code == CodeBusy:
			return s.awayTooLong(a.ID, now, "something of it still runs in the background"), nil
		}
		return s.awayTooLong(a.ID, now, "its workspace's daemon does not answer"), nil
	}
	stopped := false
	if !answer.unknownAgent {
		// Without force: the daemon looks once more, should the agent have begun something since.
		switch o := s.removeOn(ctx, w.ID, a.ID, false, s.endsWith(ctx, a)); o {
		case outcomeOK:
			stopped = true
		case outcomeUnknownAgent:
		default:
			return s.awayTooLong(a.ID, now, "its workspace's daemon does not remove it ("+string(o)+")"), nil
		}
	}
	by := deref(a.RemovalAskedBy)
	s.markRemoved(ctx, a.ID, RemovedDiscarded, stopped, "removed by a person, once it had resolved its leftover work", by)
	s.answers(a.ID)
	_, err = s.afterAdhoc(ctx, a, *w, by)
	return "", err
}

type removalWait struct {
	why   string
	since time.Time
}

// awayTooLong is why once it held for removalPatience, "" before.
func (s *Service) awayTooLong(id uuid.UUID, now time.Time, why string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.removalAway[id]
	if !ok || last.why != why {
		s.removalAway[id] = removalWait{why, now}
		return ""
	}
	if last.since.Add(removalPatience).After(now) {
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
	times := []time.Time{s.daemonSeen(*a.WorkspaceID).connectedAt}
	if open, _ := s.activity.dialogSince(a); !open.IsZero() {
		times = append(times, open)
	} else if state, known := s.activity.stateOf(a); a.WaitingSince == nil || (known && state == apigen.AgentActivityStateBusy.String()) {
		return ""
	} else {
		times = append(times, *a.WaitingSince, s.activity.freeAt(a))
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
		return unheard + "its person has blocked notifications"
	case held == "DRAFT" || held == "LINE_BUSY":
		return unheard + "its input line has text that is not sent"
	case held == "MENU":
		return unheard + "a menu is open in its terminal"
	case background:
		return unheard + "something of it still runs in the background"
	}
	return unheard + "it did not take the message"
}
