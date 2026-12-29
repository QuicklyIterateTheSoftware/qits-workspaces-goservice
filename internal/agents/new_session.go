package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A new, empty conversation of a project's agent (qits-5513). Its project states which session shall end
// (ProjectAgent.EndSession, on the row as end_session_id). The scheduler waits for a moment in which nothing is
// lost, has the daemon stop the harness, and writes the agent without a session. The same pass starts it again
// with an empty one. The row, its token, its waits, its memory and what it still has to hear stay.
//
// The daemon looks last, since it alone sees a half-typed prompt, and stops the harness in the same step. When
// this service ends between that and its own write, the next one resumes the session, and the request still stands.
//
// The ended session never comes back: ended_session_id is refused wherever a session id reaches the row (onActivity,
// start, insertProjectAgent), and a start without a session tells the daemon to begin a new one (newSession).

const (
	// endSessionQuiet is how long the agent has sat idle before its session is ended, ...
	endSessionQuiet = 5 * time.Minute
	// ... and endSessionPatience how long after it was asked for any idle moment will do.
	endSessionPatience = 3 * time.Hour
)

// EndSession asks to end a session of a project agent, asked for first at AskedAt. With Force it ends at once, and
// SessionID may be left out (forcedEndWaitsFor).
type EndSession struct {
	SessionID string
	AskedAt   time.Time
	Force     bool
}

// askedAt is AskedAt as the database keeps it.
func (e *EndSession) askedAt() time.Time { return e.AskedAt.Truncate(time.Microsecond) }

// ends: the request is about this session, which an agent that is new here would resume.
func (e *EndSession) ends(session string) bool {
	if e == nil {
		return false
	}
	named := strings.TrimSpace(e.SessionID)
	return named == session || (e.Force && named == "")
}

// noWait is the zero EndSessionWait: nothing stands in the way.
var noWait apigen.EndSessionWait

// heldSessionEnd is why a session was not ended when it was tried last.
type heldSessionEnd struct {
	session string
	why     apigen.EndSessionWait
	daemon  bool // its daemon said so
}

// isEnded: the session was ended for a new one, and must not come back.
func isEnded(a store.AgentWorktree, session *string) bool {
	return session != nil && a.EndedSessionID != nil && *session == *a.EndedSessionID
}

// startsAnew: the agent's session was ended, and it has no new one yet.
func startsAnew(a store.AgentWorktree) bool {
	return nonBlank(a.EndedSessionID) != nil && (nonBlank(a.SessionID) == nil || isEnded(a, a.SessionID))
}

// asksToEnd: the row's request is about the session it has. A forced one that names none is about any (AskEndSession).
func asksToEnd(a store.AgentWorktree) bool {
	if a.EndSessionID == nil {
		return a.EndSessionAskedAt != nil && a.EndSessionForce
	}
	return sameString(a.EndSessionID, a.SessionID)
}

// endSessions ends the sessions that shall end and can.
func (s *Service) endSessions(ctx context.Context) {
	asked, err := s.q.ListEndSessions(ctx)
	if err != nil {
		s.warn("end sessions", err)
		return
	}
	for _, a := range asked {
		if !asksToEnd(a) {
			// It has another session by now, such as after a /clear.
			_, err := s.q.WithdrawEndSession(ctx, store.WithdrawEndSessionParams{ID: a.ID, AskedAt: *a.EndSessionAskedAt})
			s.warn("end sessions", err)
			continue
		}
		w, err := s.forcedIn(ctx, a)
		if err != nil {
			s.warn("end sessions", err)
			continue
		}
		if why := s.sessionEndWaitsFor(a, w); why != noWait {
			s.noteSessionEnd(a, why, false)
			continue
		}
		s.warn("end sessions", s.endSession(ctx, a, w))
	}
}

// forcedIn is the ACTIVE workspace of an agent whose session is ended by force, nil when there is none.
func (s *Service) forcedIn(ctx context.Context, a store.AgentWorktree) (*store.Workspace, error) {
	if !a.EndSessionForce || a.WorkspaceID == nil {
		return nil, nil
	}
	return s.activeWorkspace(ctx, *a.WorkspaceID)
}

// forcedEndWaitsFor is what a forced end waits for (qits-5859): only that the daemon can stop the harness. Where none
// can run, since the agent or its container is stopped, there is nothing to stop. No start of this process is under
// way, as a pass does both; one of another process is found by endedSessionGone.
func (s *Service) forcedEndWaitsFor(a store.AgentWorktree, w *store.Workspace) apigen.EndSessionWait {
	switch {
	case a.RunState != apigen.AgentRunStateRunning.String() || w == nil:
		return noWait
	case s.replaceBegun(w.ID):
		return apigen.EndSessionWaitStarting
	case !s.daemonLive(w.ID) && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String():
		return apigen.EndSessionWaitDaemonUnreachable
	}
	return noWait
}

// restWaitsFor is what this service knows of an agent that is not at rest, noWait when it is. More than for a
// replace (busyForReplace) counts: background work however long it runs, and a message it has not taken, as far as
// the caller says so with message.
func (s *Service) restWaitsFor(a store.AgentWorktree, message bool) apigen.EndSessionWait {
	switch {
	case a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil:
		return apigen.EndSessionWaitNotRunning
	case !s.daemonLive(*a.WorkspaceID): // also when another process holds its connection
		return apigen.EndSessionWaitDaemonUnreachable
	case a.StartedAt == nil || !s.isStarted(a.ID) || s.replaceBegun(*a.WorkspaceID):
		return apigen.EndSessionWaitStarting
	case message:
		return apigen.EndSessionWaitUnheardMessage
	}
	e, known := s.activity.entryOf(a)
	switch {
	case !known && a.WaitingSince == nil:
		return apigen.EndSessionWaitStarting // the harness has not said anything yet
	case !known:
		// It rested when it was last heard, and its harness may have ended long ago (activity.expired). The daemon knows.
	case e.dialog:
		return apigen.EndSessionWaitDialog
	case e.state == apigen.AgentActivityStateBusy.String():
		return apigen.EndSessionWaitWorking
	case e.backgroundWork && e.state != apigen.AgentActivityStateEnded.String():
		return apigen.EndSessionWaitBackgroundWork
	}
	return noWait
}

// quietSince is since when the agent sits idle, nil when that is not known.
func quietSince(a store.AgentWorktree) *time.Time { return cmp.Or(a.WaitingSince, a.LastActivityAt) }

// sessionEndWaitsFor is what this service knows that stands in the way of ending the agent's session. ENDED is no
// reason to wait: no harness runs, and the daemon makes sure of it. w is forcedIn.
func (s *Service) sessionEndWaitsFor(a store.AgentWorktree, w *store.Workspace) apigen.EndSessionWait {
	if a.EndSessionForce {
		return s.forcedEndWaitsFor(a, w)
	}
	if why := s.restWaitsFor(a, a.PendingText != nil); why != noWait {
		return why
	}
	now := s.now()
	if a.EndSessionAskedAt != nil && !a.EndSessionAskedAt.Add(endSessionPatience).After(now) {
		return noWait
	}
	since := quietSince(a)
	if since == nil || since.Add(endSessionQuiet).After(now) {
		return apigen.EndSessionWaitNotQuietYet
	}
	return noWait
}

// endSession ends the session of the agent, read as before, if it still can be when its row is locked. w is forcedIn.
func (s *Service) endSession(ctx context.Context, before store.AgentWorktree, w *store.Workspace) error {
	var a store.AgentWorktree
	id, ready := before.ID, false
	defer s.sessionChanges(id, false)
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || !asksToEnd(row) ||
			!sameString(row.SessionID, before.SessionID) || row.EndSessionForce != before.EndSessionForce || !sameInt(row.WorkspaceID, before.WorkspaceID) {
			return err // a later pass sees what it is now
		}
		if why := s.sessionEndWaitsFor(row, w); why != noWait {
			s.noteSessionEnd(row, why, false)
			return nil
		}
		// From here on the agent reads as one without a harness. What it is told now is kept for the new session:
		// only a pass says it, and this is the pass.
		s.sessionChanges(id, true)
		a, ready = row, true
		return nil
	}); err != nil || !ready {
		return err
	}
	session := deref(a.SessionID)
	if a.EndSessionForce {
		if a.RunState == apigen.AgentRunStateRunning.String() && w != nil && s.daemonLive(w.ID) {
			if o := s.yieldOn(ctx, w.ID, id); o != outcomeOK && o != outcomeUnknownAgent {
				s.noteSessionEnd(a, apigen.EndSessionWaitDaemonUnreachable, true)
				return nil
			}
		}
		return s.sessionEnded(context.WithoutCancel(ctx), a)
	}
	switch why, unknown := s.yieldIdleOn(ctx, *a.WorkspaceID, id, session); {
	case unknown:
		// The daemon has not started it, so it is started again on its session, and ended later.
		s.forget(id)
		s.noteSessionEnd(a, apigen.EndSessionWaitStarting, true)
		return nil
	case why != noWait:
		s.noteSessionEnd(a, why, true)
		return nil
	}
	return s.sessionEnded(context.WithoutCancel(ctx), a)
}

// sessionEnded writes that the harness of a's session was stopped. A request that was withdrawn meanwhile leaves the
// agent its session. A row that names another start than a does was started again by another process: nothing is
// written, and the request stands.
func (s *Service) sessionEnded(ctx context.Context, a store.AgentWorktree) error {
	session, harness := deref(a.SessionID), a.Harness
	ended, stopped, nameless := false, false, a.EndSessionForce && nonBlank(a.SessionID) == nil
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || (deref(row.SessionID) != session && !nameless) ||
			(row.StartedAt != nil && (!sameTime(row.StartedAt, a.StartedAt) || !sameString(row.CommandID, a.CommandID))) {
			return err
		}
		stopped = true
		if !asksToEnd(row) {
			row.StartedAt = nil
			return update(ctx, q, row)
		}
		ended = true
		session, harness = deref(row.SessionID), deref(cmp.Or(row.NextHarness, &row.Harness)) // it may have named one meanwhile
		if nameless && a.CommandID != nil {
			s.mu.Lock()
			s.endedCommands[a.ID] = *a.CommandID // before the row is free: a late frame waits for it
			s.mu.Unlock()
		}
		_, err = q.EndSession(ctx, store.EndSessionParams{ID: a.ID, SessionID: session})
		return err
	})
	if err != nil || !stopped {
		return err
	}
	s.forget(a.ID)
	s.activity.forgetAgent(a)
	s.mu.Lock()
	delete(s.sessionEndHeld, a.ID)
	if ended {
		s.endedSessions[a.ID] = session
		delete(s.lastRefusal, a.ID) // the row's is gone, and the new harness may be refused for the same
		delete(s.agyAlarms, a.ID)
	}
	s.mu.Unlock()
	if ended {
		how := ""
		if a.EndSessionForce {
			how = " at once, whatever it did"
		}
		if harness != a.Harness {
			how += ", on " + harness + " in place of " + a.Harness
		}
		s.audit(a, "gets a new conversation"+how+", and its session "+cmp.Or(session, "without a name")+" is ended", projectWantedBy, a.RunState, a.RunState)
	}
	s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
	return nil
}

// yieldIdleOn has the daemon stop the agent's harness if it is at rest in this session, in one step. noWait: it was
// stopped, or none runs. unknown: the daemon has not started the agent. In every other case nothing was changed, or
// it is not known, and asking again is right.
func (s *Service) yieldIdleOn(ctx context.Context, rowID int64, id uuid.UUID, session string) (why apigen.EndSessionWait, unknown bool) {
	a, err := s.call(ctx, rowID, http.MethodPost, daemonhost.AgentPath(id, daemonhost.VerbYieldIdle), nil, map[string]string{"sessionId": session})
	var unread *daemonhost.Unread
	switch {
	case errors.As(err, &unread) && unread.Done():
		return noWait, false
	case err != nil || a == nil:
		return apigen.EndSessionWaitDaemonUnreachable, false
	case a.Status >= 200 && a.Status < 300:
		return noWait, false
	case daemonhost.UnknownAgent(a):
		return noWait, true
	case a.Status == http.StatusNotFound || a.Status == http.StatusMethodNotAllowed:
		return apigen.EndSessionWaitDaemonTooOld, false
	case a.Status != http.StatusConflict:
		return apigen.EndSessionWaitDaemonUnreachable, false
	}
	var out struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(a.Body, &out)
	if why, err = apigen.ParseEndSessionWait(out.Reason); err != nil {
		return apigen.EndSessionWaitLineBusy, false // a reason this service does not know: it refused
	}
	return why, false
}

// endedSessionGone makes sure, before an agent begins a new session, that no harness runs in the one that was ended:
// a start another process had sent may have resumed it. false: it still runs, and nothing may be said to it.
func (s *Service) endedSessionGone(ctx context.Context, a store.AgentWorktree, rowID int64) bool {
	why, unknown := s.yieldIdleOn(ctx, rowID, a.ID, *a.EndedSessionID)
	switch {
	case why == apigen.EndSessionWaitStarting && a.Harness == apigen.AgentHarnessAgy.String():
		// The new one, which names its session only with its first turn. If it is the ended one after all, the start
		// answers with that session.
		return true
	case unknown || why == noWait || why == apigen.EndSessionWaitOtherSession: // the new one may run: the start attaches to it
		return true
	case why == apigen.EndSessionWaitDaemonTooOld && a.StartedWorkspaceID == nil:
		return true // a new agent, of which no daemon remembers a session
	case why == apigen.EndSessionWaitWorking || why == apigen.EndSessionWaitBackgroundWork || why == apigen.EndSessionWaitDialog ||
		why == apigen.EndSessionWaitDraft || why == apigen.EndSessionWaitDaemonTooOld:
		if a.EndSessionForce && a.EndSessionAskedAt == nil { // it was cut off, and so it is here
			return s.yieldOn(ctx, rowID, a.ID) == outcomeOK
		}
		s.recordRefusal(ctx, rowID, a, "The agent begins a new conversation once its ended one, which runs again, can be stopped: "+why.String()+".")
	}
	return false
}

// noteSessionEnd keeps why the session was not ended, and logs it once for each new reason.
func (s *Service) noteSessionEnd(a store.AgentWorktree, why apigen.EndSessionWait, daemon bool) {
	held := heldSessionEnd{session: deref(a.EndSessionID), why: why, daemon: daemon}
	s.mu.Lock()
	before := s.sessionEndHeld[a.ID]
	s.sessionEndHeld[a.ID] = held
	s.mu.Unlock()
	if before != held {
		s.log().Info("the end of an agent's session waits", "agent", a.ID, "name", deref(a.AgentName), "session", held.session, "why", why.String())
	}
}

// endSessionWaitsFor is what the view says: nil when nothing is asked for, or it is done.
func (s *Service) endSessionWaitsFor(ctx context.Context, a store.AgentWorktree) *apigen.EndSessionWait {
	if !asksToEnd(a) {
		return nil
	}
	w, err := s.forcedIn(ctx, a)
	s.warn("end sessions", err)
	why := s.sessionEndWaitsFor(a, w)
	if why == noWait {
		// What only the daemon sees, as it said last. Without that the change is about to begin, or under way.
		s.mu.Lock()
		held := s.sessionEndHeld[a.ID]
		s.mu.Unlock()
		why = apigen.EndSessionWaitStarting
		if held.session == deref(a.EndSessionID) && held.daemon {
			why = held.why
		}
	}
	return &why
}

// sessionChanges marks the agent while its harness is stopped for a new session or a new token.
func (s *Service) sessionChanges(id uuid.UUID, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.changingSession[id] = true
	} else {
		delete(s.changingSession, id)
	}
}

func (s *Service) isChangingSession(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changingSession[id]
}

// isEndedCommand: this process ended the harness before it had named its session.
func (s *Service) isEndedCommand(id uuid.UUID, command string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended, ok := s.endedCommands[id]
	return ok && ended == command
}

// saidOfEnded: the frame is a late one of a session that this process ended.
func (s *Service) saidOfEnded(agentID string, session *string, command string) bool {
	id, err := uuid.Parse(agentID)
	if err != nil {
		return false
	}
	if s.isEndedCommand(id, command) {
		return true
	}
	if session == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ended, ok := s.endedSessions[id]
	return ok && ended == *session
}
