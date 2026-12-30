package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A message counts as said only when the agent's session took it (qits-4749).
//
// pending_text is everything not known to be heard. The front of it that is being said has an id
// (said_id, said_text), committed before the daemon hears of it. A daemon that knows ids is asked
// with the same id on every pass until it answers TAKEN; it never types a message again that the
// session took. An older daemon types whatever it is sent, so there the agent's frames tell
// whether the message was taken (heardByFrame), and it is typed again only when they do not
// (mayRepeat). Taken, the text is cut from the front of pending_text; what came meanwhile stays
// and goes out next, under an id of its own.

// What a daemon answers of a message with an id.
const (
	messageHeld        = "HELD"
	messageHeldWorking = "WORKING"
	messageTyped       = "TYPED"
	messageTaken       = "TAKEN"
)

const (
	// messageIDsSince is the first daemon release that knows message ids.
	messageIDsSince = "2026.1222.221838"
	// An older daemon: its frames may be this much off the time a message was sent, ...
	frameSlack = 2 * time.Second
	// ... an idle agent that did not take a message is told it again after this long, ...
	repeatAfter = time.Minute
	// ... and never more often than this in all.
	maxTries = 3
	// workingUnheardAfter bounds how long a daemon's HELD WORKING suppresses MESSAGE_UNHEARD (qits-5876).
	workingUnheardAfter = 30 * time.Minute

	hookPrompt        = "UserPromptSubmit"
	hookPreInvocation = "PreInvocation"
	hookStop          = "Stop"

	hookNotification = "Notification"
)

func isPromptHook(hook string) bool {
	return hook == hookPrompt || hook == hookPreInvocation
}

// daemonSeen is what the current connection of a workspace's daemon showed.
type daemonSeen struct {
	connectedAt time.Time
	// takesIDs: it knows message ids, by its release or, better, by an answer.
	takesIDs bool
	// version is the daemon's release as its hello said, "" when it said none.
	version string
	// noProjects: it answered that it makes no worktrees in other projects (held_items.go).
	noProjects bool
	// noProject: slugs this daemon connection cannot make worktrees for, mapped to the daemon's code (held_items.go).
	noProject map[string]string
	// shares: several workers can be in its workspace (shared_workers.go).
	shares bool
}

func (s *Service) daemonConnected(i daemonhost.Info) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.daemons[i.WorkspaceID] = daemonSeen{connectedAt: now, takesIDs: daemonhost.ReleasedSince(i.DaemonVersion, messageIDsSince),
		version: strings.TrimSpace(i.DaemonVersion), shares: i.CapabilityVersion >= daemonproto.SharedWorkersCapabilityVersion}
	s.cameUp[i.WorkspaceID] = true
}

func (s *Service) daemonGone(rowID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.daemons, rowID)
}

func (s *Service) daemonSeen(rowID int64) daemonSeen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.daemons[rowID]
}

// learnDaemon keeps what an answer to a message with an id showed: a state, or none.
func (s *Service) learnDaemon(rowID int64, takesIDs bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.daemons[rowID]
	d.takesIDs = takesIDs
	s.daemons[rowID] = d
}

// afterSaid is what is left of pending once said was heard; ok = false when pending does not
// begin with said.
func afterSaid(pending, said string) (rest string, ok bool) {
	if pending == said {
		return "", true
	}
	return strings.CutPrefix(pending, said+"\n\n")
}

// saidStands: the row's message is still the front of what the agent has to hear. It is not when
// a service from before the ids said and cleared it.
func saidStands(a store.AgentWorktree) bool {
	if a.SaidID == nil || a.SaidText == nil || a.PendingText == nil {
		return false
	}
	_, ok := afterSaid(*a.PendingText, *a.SaidText)
	return ok
}

func clearSaid(a *store.AgentWorktree) {
	a.SaidID, a.SaidText, a.SaidAt, a.SaidFirstAt, a.SaidTries, a.SaidHeldReason = nil, nil, nil, nil, 0, nil
}

// beginMessage gives the locked row's pending text an id, unless its message still stands.
func beginMessage(a *store.AgentWorktree, now time.Time) {
	if saidStands(*a) {
		return
	}
	clearSaid(a)
	a.SaidID, a.SaidText, a.SaidFirstAt = ptr(uuid.New()), a.PendingText, &now
}

// heard cuts the locked row's message from what the agent has to hear: its session took it at at.
func heard(a *store.AgentWorktree, at time.Time) {
	cutSaid(a)
	if a.LastActivityAt == nil || at.After(*a.LastActivityAt) {
		a.LastActivityAt = &at
	}
}

// cutSaid cuts the locked row's message from what the agent has to hear.
func cutSaid(a *store.AgentWorktree) {
	if a.PendingText != nil && a.SaidText != nil {
		if rest, ok := afterSaid(*a.PendingText, *a.SaidText); ok {
			a.PendingText = nil
			if strings.TrimSpace(rest) != "" {
				a.PendingText = &rest
			}
		}
	}
	clearSaid(a)
}

// confirms: an older daemon's frames tell what this agent took. An ad-hoc agent's do not, because
// its person prompts too, and what another harness reports is not known: as before the ids, there
// a message counts as heard once the daemon accepted it.
func confirms(a store.AgentWorktree) bool {
	return !isAdhoc(a) && a.Harness == apigen.AgentHarnessClaude.String()
}

// dialogOpen: the agent's harness shows a dialog that only a person can answer.
func (s *Service) dialogOpen(a store.AgentWorktree) bool {
	return s.activity.dialog(a)
}

// say says the agent what it has to hear, or asks what became of what was said.
func (s *Service) say(ctx context.Context, a store.AgentWorktree, rowID int64) {
	if a.PendingText == nil {
		s.mu.Lock()
		delete(s.pendingSince, a.ID)
		s.mu.Unlock()
		if a.SaidID != nil {
			s.dropSaid(ctx, a.ID)
		}
		return
	}
	goal := false
	if saidStands(a) {
		var err error
		if goal, err = s.q.IsAgentGoal(ctx, store.IsAgentGoalParams{AgentID: a.ID, SaidID: a.SaidID}); err != nil {
			s.warn("say", err)
			return
		}
	}
	now := s.now()
	given := saidStands(a) && a.SaidAt != nil
	asks := given && s.daemonSeen(rowID).takesIDs
	if waitsForQuota(a) && !(asks && a.UsageLimitCommand != nil) {
		return // a daemon that knows of the limit types nothing when it is asked what became of a message
	}
	if s.restsAfterError(a) {
		return // a later pass says it
	}
	if !given && s.heldWhileBusy(a, now) {
		return
	}
	if !given && s.heldForRenewal(a, now) {
		return
	}
	var claim messageClaim
	if !asks {
		if given && !s.mayRepeat(a, rowID, now) {
			return
		}
		if !isAdhoc(a) && s.dialogOpen(a) && !s.daemonSeen(rowID).takesIDs {
			return // an older daemon types a work agent's message into the dialog
		}
		if wait := s.unsettledFor(a, now); wait > 0 {
			time.AfterFunc(wait, s.Kick)
			return
		}
		var ok bool
		if claim, ok = s.claimMessage(ctx, a); !ok {
			return
		}
		a = claim.row
		if claim.compact {
			s.turn(ctx, rowID, a.ID, "/compact")
		}
	}
	id := *a.SaidID
	t := s.tell(ctx, rowID, a.ID, id, *a.SaidText, goal)
	if t.restarted {
		s.warn("goals", s.goalAnew(ctx, s.q, a))
	}
	if t.outcome == outcomeUnknownAgent {
		// A daemon restart the socket did not show: it is started again, with the text as its turn.
		s.mu.Lock()
		delete(s.started, a.ID)
		s.mu.Unlock()
	}
	switch {
	case t.outcome != outcomeOK:
		if t.untyped && !asks {
			s.unclaimMessage(ctx, claim)
		}
	case t.state != "":
		s.learnDaemon(rowID, true)
		s.noteTold(a, t.state, t.reason)
		switch {
		case t.state == messageTaken:
			s.taken(ctx, a.ID, id, t.takenAt)
		case t.dropped && goal:
			s.goalDropped(ctx, a.ID, id)
		default:
			s.noteHeld(ctx, a, t)
		}
	case !t.read:
		// Only the status came. A daemon that knows ids is asked again.
		if !confirms(a) && !s.daemonSeen(rowID).takesIDs {
			s.accepted(ctx, a.ID, id)
		}
	default:
		s.learnDaemon(rowID, false)
		if !confirms(a) {
			s.accepted(ctx, a.ID, id)
		}
	}
}

// heldWhileBusy holds a new message while the agent works, for LaunchWindow at most.
func (s *Service) heldWhileBusy(a store.AgentWorktree, now time.Time) bool {
	s.mu.Lock()
	since, ok := s.pendingSince[a.ID]
	if !ok {
		since = now
		s.pendingSince[a.ID] = since
	}
	s.mu.Unlock()
	st, ok := s.activity.stateOf(a)
	return ok && st == apigen.AgentActivityStateBusy.String() && since.Add(s.Settings.LaunchWindow).After(now)
}

// mayRepeat: an older daemon was given the message, and the idle agent shows no sign of it.
func (s *Service) mayRepeat(a store.AgentWorktree, rowID int64, now time.Time) bool {
	return a.SaidTries < maxTries && !a.SaidAt.Add(repeatAfter).After(now) &&
		!s.daemonSeen(rowID).connectedAt.Add(repeatAfter).After(now) && s.readsIdle(a)
}

// messageClaim is a message about to be typed, and what its row said before.
type messageClaim struct {
	row       store.AgentWorktree
	compact   bool
	saidAt    *time.Time
	saidTries int32
}

// claimMessage commits that the agent's message is handed over now, before the daemon hears of it.
// ok = false when the row moved since a was read.
func (s *Service) claimMessage(ctx context.Context, a store.AgentWorktree) (c messageClaim, ok bool) {
	now := s.now().Truncate(time.Microsecond)
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || halted(row) || !sameInt(row.WorkspaceID, a.WorkspaceID) || row.PendingText == nil ||
			!sameUUID(row.SaidID, a.SaidID) || !sameTime(row.SaidAt, a.SaidAt) {
			return err
		}
		beginMessage(&row, now)
		c = messageClaim{compact: row.PendingCompact, saidAt: row.SaidAt, saidTries: row.SaidTries}
		row.PendingCompact = false
		row.SaidAt = &now
		row.SaidTries++
		c.row, ok = row, true
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("say", err)
		return c, false
	}
	return c, ok
}

// unclaimMessage takes a claim back: the daemon said that it typed nothing.
func (s *Service) unclaimMessage(ctx context.Context, c messageClaim) {
	s.warn("say", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, c.row.ID)
		if err != nil || !found || !sameUUID(row.SaidID, c.row.SaidID) || !sameTime(row.SaidAt, c.row.SaidAt) {
			return err
		}
		row.SaidAt, row.SaidTries = c.saidAt, c.saidTries
		row.PendingCompact = row.PendingCompact || c.compact
		return update(ctx, q, row)
	}))
}

// dropSaid: a service from before the ids said and cleared the message.
func (s *Service) dropSaid(ctx context.Context, id uuid.UUID) {
	s.warn("say", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.PendingText != nil {
			return err
		}
		if row.SaidID != nil && row.SaidAt != nil {
			if _, err := goalTaken(ctx, q, id, *row.SaidID); err != nil {
				return err
			}
		}
		clearSaid(&row)
		return update(ctx, q, row)
	}))
}

// claimStart is claimMessage for the agent's start, which may launch a harness with the message or
// find one that runs. SaidTries stays 0 until the answer tells which. earlier: a start before this
// one was left without an answer. ok = false when the agent was stopped meanwhile.
func (s *Service) claimStart(ctx context.Context, id uuid.UUID, at time.Time) (m *store.AgentWorktree, earlier, ok bool) {
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || halted(row) {
			return err
		}
		ok = true
		if row.PendingText == nil {
			return nil
		}
		beginMessage(&row, at)
		earlier = row.SaidAt != nil && row.SaidTries == 0
		if row.SaidAt == nil {
			row.SaidAt = &at
		}
		m = &row
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("start", err)
		return nil, false, false
	}
	return m, earlier, ok
}

// settleStart writes on the locked row what a start's answer says of the message it carried, and
// tells whether a harness was given it. The row still names the command from before.
func settleStart(row *store.AgentWorktree, answer started, earlier bool, at time.Time) (given bool) {
	switch {
	case answer.launched && answer.instructionState != messageTaken:
		row.SaidAt, row.SaidTries = &at, 1
		return true
	case row.SaidTries > 0 || answer.instructionState == messageTaken:
		return false
	case answer.instructionState == messageTyped:
		row.SaidTries = 1
		return true
	case answer.instructionState == "" && earlier && answer.commandID != nil && !sameString(answer.commandID, row.CommandID):
		// Attached to a harness the row does not name: the earlier start launched it, with the message.
		row.SaidTries = 1
		return true
	}
	row.SaidAt = nil // it ran before, and has heard nothing
	return false
}

// heardByFrame: a frame of an older daemon shows that the agent took the message it was given.
// A daemon replays its last frame with its first time when it connects again, so this also holds
// for the service that comes next.
func heardByFrame(a store.AgentWorktree, hook, commandID string, at time.Time) bool {
	if a.SaidAt == nil || !saidStands(a) {
		return false
	}
	switch hook {
	case hookPrompt, hookPreInvocation:
		// Until its start is answered, only the prompt of a harness the row does not name is the message.
		return !at.Before(a.SaidAt.Add(-frameSlack)) && (a.SaidTries > 0 || deref(a.CommandID) != commandID)
	case hookStop:
		return a.SaidTries > 0 && at.After(a.SaidAt.Add(frameSlack))
	}
	return false
}

// taken: the session has the message said as id since at; zero is now.
func (s *Service) taken(ctx context.Context, agentID, id uuid.UUID, at time.Time) {
	s.messageHeard(ctx, agentID, id, at, true)
}

// accepted: the daemon accepted the message, and nothing will tell more (confirms).
func (s *Service) accepted(ctx context.Context, agentID, id uuid.UUID) {
	s.messageHeard(ctx, agentID, id, time.Time{}, false)
}

func (s *Service) messageHeard(ctx context.Context, agentID, id uuid.UUID, at time.Time, taken bool) {
	now := s.now()
	if at.IsZero() || at.After(now) {
		at = now
	}
	at = at.Truncate(time.Microsecond)
	s.mu.Lock()
	label := s.labelled[agentID]
	s.mu.Unlock()
	var row store.AgentWorktree
	found, works, more := false, false, false
	goal := false
	err := s.tx(ctx, func(q *store.Queries) error {
		a, ok, err := lockAgent(ctx, q, agentID)
		if err != nil || !ok || !sameUUID(a.SaidID, &id) {
			return err
		}
		if taken && label == "" {
			label = s.UnheardLabel(a) // the service before this one may have reported it
		}
		if taken && a.WaitingSince != nil && a.RunState == apigen.AgentRunStateRunning.String() &&
			!(s.readsIdle(a) && a.LastActivityAt != nil && a.LastActivityAt.After(at)) {
			// It works on the message, also when no frame says so, so its next Stop is news again.
			a.WaitingSince, works = nil, true
		}
		ended := taken && s.readsIdle(a) && a.LastActivityAt != nil && a.LastActivityAt.After(at)
		heard(&a, at)
		if err := s.noteRemovalHeard(ctx, q, &a, ended); err != nil {
			return err
		}
		if err := s.noteTransitionHeard(ctx, q, &a, ended); err != nil {
			return err
		}
		if goal, err = goalTaken(ctx, q, agentID, id); err != nil {
			return err
		}
		row, found, more = a, true, a.PendingText != nil
		return update(ctx, q, a)
	})
	if err != nil || !found {
		s.warn("taken", err)
		return
	}
	s.messageGone(ctx, row, id, goal)
	switch {
	case works:
		s.waitingMoved(ctx, row, false, hookPrompt, row.SessionID, now)
	case label != "":
		s.relayAnew(ctx, row, now) // its turn has ended already
	}
	if more {
		s.Kick()
	}
}

// messageGone drops what is held in memory of the message id that the agent has heard. goal: it was one.
func (s *Service) messageGone(ctx context.Context, a store.AgentWorktree, id uuid.UUID, goal bool) {
	if goal {
		s.log().Info("an agent got a goal", "agent", a.ID, "name", deref(a.AgentName), "message", id)
	}
	s.log().Info("an agent has heard its message", "agent", a.ID, "message", id)
	s.mu.Lock()
	delete(s.pendingSince, a.ID)
	delete(s.told, a.ID)
	delete(s.workingEnded, a.ID)
	delete(s.labelled, a.ID)
	s.mu.Unlock()
	if a.AttentionCode != nil {
		s.reevaluate(ctx, a.ID)
	}
}

// workingEnd is when a daemon stopped answering HELD WORKING for message.
type workingEnd struct {
	message uuid.UUID
	at      time.Time
}

// noteTold logs what a daemon says of a message, once per change.
func (s *Service) noteTold(a store.AgentWorktree, state, reason string) {
	now := strings.TrimSpace(state + " " + reason)
	at := s.now()
	s.mu.Lock()
	before := s.told[a.ID]
	s.told[a.ID] = now
	if before == messageHeld+" "+messageHeldWorking && now != before && a.SaidID != nil {
		s.workingEnded[a.ID] = workingEnd{message: *a.SaidID, at: at}
	}
	s.mu.Unlock()
	if before != now && state != messageTaken {
		s.log().Info("an agent's message is not taken yet", "agent", a.ID, "message", *a.SaidID, "state", state, "reason", reason)
	}
}

// noteHeld keeps on the row why the daemon holds the message, for every replica to show.
func (s *Service) noteHeld(ctx context.Context, a store.AgentWorktree, t told) {
	var reason *string
	if t.state == messageHeld && t.reason != "" {
		reason = &t.reason
	}
	if sameString(a.SaidHeldReason, reason) {
		return
	}
	s.warn("say", s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || !sameUUID(row.SaidID, a.SaidID) {
			return err
		}
		if isAdhoc(row) && t.state == messageTyped && sameTime(row.SaidAt, row.SaidFirstAt) {
			// Held until now. Only once: the daemon also holds it for a moment to type it again.
			row.SaidAt = ptr(s.now().Truncate(time.Microsecond))
		}
		row.SaidHeldReason = reason
		return update(ctx, q, row)
	}))
}

// told is a daemon's answer to a message with an id.
type told struct {
	outcome outcome
	// read: the answer's body came. A 2xx without a state is then an older daemon's.
	read bool
	// untyped: the daemon certainly typed nothing.
	untyped       bool
	state, reason string
	takenAt       time.Time
	// dropped: a goal is HELD, and the daemon did not keep it. One that does not say so may type it later.
	dropped bool
	// restarted: the daemon launched the harness anew for it.
	restarted bool
}

// tell says text to the agent's harness as the message id, or asks what became of it. A goal is typed as
// the harness's /goal; a daemon that does not know the field types the text alone.
func (s *Service) tell(ctx context.Context, rowID int64, agentID, id uuid.UUID, text string, goal bool) told {
	if strings.TrimSpace(text) == "" {
		return told{outcome: outcomeRefused, untyped: true}
	}
	body := map[string]any{"text": text, "messageId": id.String()}
	if goal {
		body["goal"] = true
	}
	a, err := s.agentCall(ctx, rowID, http.MethodPost, agentID, daemonhost.VerbTurn, body)
	t := told{outcome: daemonhost.OutcomeOf(a, err), read: a != nil}
	status := 0
	var unread *daemonhost.Unread
	switch {
	case a != nil:
		status = a.Status
	case errors.As(err, &unread):
		status = unread.Status
	}
	t.untyped = errors.Is(err, daemonhost.ErrNoTunnel) || (status >= 400 && status < 500) || status == http.StatusServiceUnavailable
	if t.outcome != outcomeOK || a == nil {
		return t
	}
	var out struct {
		State     string `json:"state"`
		Reason    string `json:"reason"`
		TakenAt   string `json:"takenAt"`
		Dropped   bool   `json:"dropped"`
		Restarted bool   `json:"restarted"`
	}
	_ = json.Unmarshal(a.Body, &out)
	t.state, t.reason = messageState(out.State), cut(out.Reason, 40)
	t.dropped, t.restarted = out.Dropped && t.state == messageHeld, out.Restarted
	if at, err := time.Parse(time.RFC3339Nano, out.TakenAt); err == nil {
		t.takenAt = at
	}
	return t
}

// messageState is a state this service knows, else "".
func messageState(state string) string {
	switch state {
	case messageHeld, messageTyped, messageTaken:
		return state
	}
	return ""
}

// --- what the ticket and the operator see ------------------------------------------------------

// UnheardLabel is what an agent waits on that ended its turn and has not heard the platform's
// message: that, and not a person. "" when it does not apply: such as with a dialog open, which
// only a person can answer, or for an ad-hoc agent, whose person is there (adhocUnheardLabel).
//
// An agent that waits for the reset of a usage limit waits on that, whatever it has to hear.
func (s *Service) UnheardLabel(a store.AgentWorktree) string {
	if waitsForQuota(a) && !isAdhoc(a) {
		return quotaLabel(a)
	}
	if a.PendingText == nil || a.WaitingSince == nil || a.RunState != apigen.AgentRunStateRunning.String() || isAdhoc(a) || s.dialogOpen(a) {
		return ""
	}
	if !saidStands(a) || a.SaidFirstAt == nil {
		return "the platform's message, not said yet"
	}
	return notHeardYet(*a.SaidFirstAt)
}

func notHeardYet(since time.Time) string {
	return "the platform's message of " + hhmm(since) + ", not heard yet"
}

// adhocUnheardLabel is what the views of an ad-hoc agent show of a message that was typed UnheardAfter
// ago and that its session has not taken, also while it works: "" for none, or with a dialog open. It is
// for the person who looks. Nothing acts on it, and qits-projects is not told (qits-5649).
func (s *Service) adhocUnheardLabel(a store.AgentWorktree) string {
	after := s.Settings.UnheardAfter
	if after <= 0 || !isAdhoc(a) || a.RunState != apigen.AgentRunStateRunning.String() || !saidStands(a) || a.SaidFirstAt == nil ||
		a.SaidAt == nil || a.SaidTries == 0 || a.SaidHeldReason != nil || a.SaidAt.Add(after).After(s.now()) || s.dialogOpen(a) {
		return ""
	}
	return notHeardYet(*a.SaidFirstAt)
}

// reportUnheard says to qits-projects that a waiting agent waits on a message and not on a person,
// when the message came after the agent's report, and the other way round once a dialog is open. It
// also raises the alarm of the messages unheard for too long.
func (s *Service) reportUnheard(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("unheard", err)
		return
	}
	now := s.now()
	for _, a := range placed {
		s.unheard(a, now)
		if a.Item() == "" {
			continue
		}
		label := s.UnheardLabel(a)
		s.mu.Lock()
		before := s.labelled[a.ID]
		s.mu.Unlock()
		switch {
		case label == before:
		case label != "":
			s.relayActivity(ctx, a, true, causeWait, a.SessionID, now)
		case a.WaitingSince != nil && a.RunState == apigen.AgentRunStateRunning.String():
			s.relayAnew(ctx, a, now)
		default:
			s.setLabelled(a.ID, "")
		}
	}
}

func (s *Service) setLabelled(id uuid.UUID, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if label == "" {
		delete(s.labelled, id)
		return
	}
	s.labelled[id] = label
}

// relayAnew reports a waiting agent that no longer waits on a message. qits-projects takes the label
// away only with a report that it does not wait, so that one goes first.
func (s *Service) relayAnew(ctx context.Context, a store.AgentWorktree, now time.Time) {
	s.relayActivity(ctx, a, false, hookPrompt, a.SessionID, now)
	s.relayActivity(ctx, a, true, hookStop, a.SessionID, now)
}

// unheard is the finding that a message was not taken for UnheardAfter while the agent could have,
// and logs one ERROR per message, which raises an issue. An agent that works, shows a dialog or is
// led by a person is left out. A finding on the row stays while nothing speaks against it, so a new
// service does not raise it again.
func (s *Service) unheard(a store.AgentWorktree, now time.Time) *attention {
	after := s.Settings.UnheardAfter
	if after <= 0 || a.State == apigen.AgentStateRemoved.String() || a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil || isAdhoc(a) ||
		a.SaidFirstAt == nil || !saidStands(a) || s.dialogOpen(a) {
		return nil
	}
	if st, ok := s.activity.stateOf(a); ok && st == apigen.AgentActivityStateBusy.String() {
		return nil
	}
	known := deref(a.AttentionCode) == apigen.AttentionCodeMessageUnheard.String() && sameTime(micros(a.SaidFirstAt), a.AttentionSince)
	if !known {
		baseSince := *a.SaidFirstAt
		if a.WaitingSince != nil && a.WaitingSince.After(baseSince) {
			baseSince = *a.WaitingSince
		}
		// The time it worked never counts, also when the row does not show the end of its turn yet (qits-5071).
		if f := s.activity.freeAt(a); f.After(baseSince) {
			baseSince = f
		}
		if c := s.daemonSeen(*a.WorkspaceID).connectedAt; c.After(baseSince) {
			baseSince = c
		}
		if !s.isStarted(a.ID) || !s.daemonLive(*a.WorkspaceID) {
			return nil
		}
		workingCap := max(after, workingUnheardAfter)
		if deref(a.SaidHeldReason) == messageHeldWorking {
			if baseSince.Add(workingCap).After(now) {
				return nil
			}
		} else {
			since := baseSince
			s.mu.Lock()
			w := s.workingEnded[a.ID]
			s.mu.Unlock()
			if w.message == *a.SaidID && w.at.After(since) {
				if limit := baseSince.Add(workingCap); w.at.After(limit) {
					since = limit
				} else {
					since = w.at
				}
			}
			if since.Add(after).After(now) {
				return nil
			}
		}
	}
	reason := "The platform's message of " + hhmm(*a.SaidFirstAt) + " was "
	if a.SaidTries > 1 {
		reason += "typed " + itoa(int64(a.SaidTries)) + " times and "
	}
	reason += "not taken"
	s.mu.Lock()
	raised := s.unheardRaised[a.ID] == *a.SaidID
	s.unheardRaised[a.ID] = *a.SaidID
	last := s.told[a.ID]
	s.mu.Unlock()
	if !raised && !known {
		s.log().Error("an agent's session does not take the platform's message", "agent", a.ID, "work", deref(a.EntityID),
			"workspace", *a.WorkspaceID, "message", *a.SaidID, "since", *a.SaidFirstAt, "tries", a.SaidTries, "daemon", last)
	}
	return &attention{code: apigen.AttentionCodeMessageUnheard.String(), reason: reason, since: a.SaidFirstAt}
}
