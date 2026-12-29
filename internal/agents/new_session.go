package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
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

// EndSession asks to end a session of a project agent, asked for first at AskedAt.
type EndSession struct {
	SessionID string
	AskedAt   time.Time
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

// asksToEnd: the row's request is about the session it has.
func asksToEnd(a store.AgentWorktree) bool {
	return a.EndSessionID != nil && sameString(a.EndSessionID, a.SessionID)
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
			_, err := s.q.AskEndSession(ctx, store.AskEndSessionParams{ID: a.ID, SessionID: nil, AskedAt: nil})
			s.warn("end sessions", err)
			continue
		}
		if why := s.sessionEndWaitsFor(a); why != noWait {
			s.noteSessionEnd(a, why, false)
			continue
		}
		s.warn("end sessions", s.endSession(ctx, a.ID, *a.EndSessionID))
	}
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
// reason to wait: no harness runs, and the daemon makes sure of it.
func (s *Service) sessionEndWaitsFor(a store.AgentWorktree) apigen.EndSessionWait {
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

// endSession ends the agent's session if it still can be when its row is locked.
func (s *Service) endSession(ctx context.Context, id uuid.UUID, session string) error {
	var a store.AgentWorktree
	ready := false
	defer s.sessionChanges(id, false)
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || !asksToEnd(row) || *row.EndSessionID != session {
			return err
		}
		if why := s.sessionEndWaitsFor(row); why != noWait {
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
	return s.sessionEnded(context.WithoutCancel(ctx), a, session)
}

// sessionEnded writes that the harness of a's session was stopped. A request that was withdrawn meanwhile leaves the
// agent its session. A row that names another start than a does was started again by another process: nothing is
// written, and the request stands.
func (s *Service) sessionEnded(ctx context.Context, a store.AgentWorktree, session string) error {
	ended, stopped := false, false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State != apigen.AgentStateActive.String() || deref(row.SessionID) != session ||
			(row.StartedAt != nil && (!sameTime(row.StartedAt, a.StartedAt) || !sameString(row.CommandID, a.CommandID))) {
			return err
		}
		stopped = true
		if !asksToEnd(row) {
			row.StartedAt = nil
			return update(ctx, q, row)
		}
		ended = true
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
	}
	s.mu.Unlock()
	if ended {
		s.audit(a, "gets a new conversation, and its session "+session+" is ended", projectWantedBy, a.RunState, a.RunState)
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
	case unknown || why == noWait || why == apigen.EndSessionWaitOtherSession: // the new one may run: the start attaches to it
		return true
	case why == apigen.EndSessionWaitDaemonTooOld && a.StartedWorkspaceID == nil:
		return true // a new agent, of which no daemon remembers a session
	case why == apigen.EndSessionWaitWorking || why == apigen.EndSessionWaitBackgroundWork || why == apigen.EndSessionWaitDialog ||
		why == apigen.EndSessionWaitDraft || why == apigen.EndSessionWaitDaemonTooOld:
		s.recordRefusal(ctx, rowID, a, "The agent begins a new conversation once its ended one, which runs again, can be stopped: "+why.String()+".")
	}
	return false
}

// noteSessionEnd keeps why the session was not ended, and logs it once for each new reason.
func (s *Service) noteSessionEnd(a store.AgentWorktree, why apigen.EndSessionWait, daemon bool) {
	held := heldSessionEnd{session: *a.EndSessionID, why: why, daemon: daemon}
	s.mu.Lock()
	before := s.sessionEndHeld[a.ID]
	s.sessionEndHeld[a.ID] = held
	s.mu.Unlock()
	if before != held {
		s.log().Info("the end of an agent's session waits", "agent", a.ID, "name", deref(a.AgentName), "session", held.session, "why", why.String())
	}
}

// endSessionWaitsFor is what the view says: nil when nothing is asked for, or it is done.
func (s *Service) endSessionWaitsFor(a store.AgentWorktree) *apigen.EndSessionWait {
	if !asksToEnd(a) {
		return nil
	}
	why := s.sessionEndWaitsFor(a)
	if why == noWait {
		// What only the daemon sees, as it said last. Without that the change is about to begin, or under way.
		s.mu.Lock()
		held := s.sessionEndHeld[a.ID]
		s.mu.Unlock()
		why = apigen.EndSessionWaitStarting
		if held.session == *a.EndSessionID && held.daemon {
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

// saidOfEnded: the frame is a late one of a session that this process ended.
func (s *Service) saidOfEnded(agentID string, session *string) bool {
	id, err := uuid.Parse(agentID)
	if err != nil || session == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ended, ok := s.endedSessions[id]
	return ok && ended == *session
}
