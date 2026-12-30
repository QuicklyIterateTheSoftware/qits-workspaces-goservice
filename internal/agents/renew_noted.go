package agents

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A token renewal of an agent whose harness runs is noted on its row and done once the agent is at rest (qits-5534),
// by the wait of new_session.go: a pass looks whether anything is known that stands in the way, and the daemon looks
// last and stops the harness in the same step. Only then the token is minted, since the old value of one that qits-idp
// rotates in place is dead from that moment on. driveRunning starts the agent again on its session in the same pass,
// with what it still has to hear.
//
// There is no longest wait: at its end only the turn could be cut off, which force does. A try that fails leaves the
// agent on its old token and the request on the row. UpdateAgent and UpdateProjectAgent clear the request with every
// change of the token, whoever makes it.

const (
	// renewAnswer is how long the answer waits for the renewal of an agent that seems to be at rest.
	renewAnswer = 10 * time.Second
	// renewHold is how long after the end of a turn a new message waits for a noted renewal at most, ...
	renewHold = 15 * time.Second
	// ... and renewSettle when the daemon can first find the agent at rest: it wants 3 s without a turn or a text.
	renewSettle = 3500 * time.Millisecond

	renewRetry    = time.Minute
	renewRetryMax = 30 * time.Minute
	// renewAlarm is the failure in a row that raises an issue.
	renewAlarm = 3
)

// errNotToRenew: the renewal was taken back or done by somebody else, or another process started the agent meanwhile.
var errNotToRenew = errors.New("the renewal does not stand any more")

// heldRenewal is why a noted renewal was not done when it was tried last.
type heldRenewal struct {
	asked  time.Time
	why    apigen.EndSessionWait
	daemon bool // its daemon said so
}

// renewalLook is the next look of a pass at an agent's noted renewal, for the calls that wait for it.
type renewalLook struct {
	done            chan struct{}
	oldTokenDeleted bool
}

// renewalIsNoted: the agent's harness may run, or a start of it may be under way, so its renewal is a pass's.
func (s *Service) renewalIsNoted(ctx context.Context, a store.AgentWorktree) (bool, error) {
	if a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil {
		return false, nil
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	return s.mayRunHarness(a, w) || s.daemonLive(*a.WorkspaceID), err
}

// mayRunHarness: a harness of the agent may run in its ACTIVE workspace w, nil when that is gone.
func (s *Service) mayRunHarness(a store.AgentWorktree, w *store.Workspace) bool {
	switch {
	case a.RunState != apigen.AgentRunStateRunning.String() || w == nil:
		return false
	case !s.daemonLive(w.ID) && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String():
		return false // its container is gone or still to come
	}
	return a.StartedAt != nil || a.StartedWorkspaceID != nil || s.isStarted(a.ID)
}

// noteRenewal notes the renewal and has a pass look at it. It waits for that only when the agent seems to be at rest.
func (s *Service) noteRenewal(ctx context.Context, a store.AgentWorktree, by string) (RenewedToken, error) {
	look := s.nextRenewalLook(a.ID)
	row, err := s.q.AskTokenRenewal(ctx, store.AskTokenRenewalParams{ID: a.ID, AskedAt: s.now().Truncate(time.Microsecond), AskedBy: by})
	if isNoRows(err) { // removed, or its token let go, since a was read
		if row, err = s.require(ctx, a.ID); err != nil {
			return RenewedToken{}, err
		}
		if row.State == apigen.AgentStateRemoved.String() {
			return RenewedToken{}, conflict(CodeRemoved, "The agent was removed.")
		}
		return RenewedToken{}, noToken()
	}
	if err != nil {
		return RenewedToken{}, err
	}
	if a.TokenRenewalRequestedAt == nil {
		s.audit(row, "gets a new token once it is at rest, asked for", by, row.RunState, row.RunState)
		s.changed(row.Repository().Key(), row.WorkspaceID, TopicAgents)
	}
	s.Kick()
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil {
		return RenewedToken{}, err
	}
	if s.renewalWaitsFor(row, w) == noWait && s.renewalDue(row) {
		wait := time.NewTimer(renewAnswer)
		defer wait.Stop()
		select {
		case <-look.done:
		case <-wait.C:
		case <-ctx.Done():
			return RenewedToken{}, ctx.Err()
		}
	}
	now, err := s.require(ctx, a.ID)
	if err != nil {
		return RenewedToken{}, err
	}
	renewed := now.TokenRenewalRequestedAt == nil && holdsToken(now) && !sameString(now.CommissionedToken, a.CommissionedToken)
	deleted := false
	if renewed {
		select {
		case <-look.done:
			deleted = look.oldTokenDeleted
		default: // it is being deleted
		}
	}
	return s.renewedView(ctx, a.ID, renewed, deleted)
}

// CancelTokenRenewal takes a noted renewal back; nothing noted is no error. One whose token is minted already goes on.
func (s *Service) CancelTokenRenewal(ctx context.Context, id uuid.UUID, by string) (Agent, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return Agent{}, err
	}
	n, err := s.q.CancelTokenRenewal(ctx, id)
	if err != nil {
		return Agent{}, err
	}
	if n > 0 {
		if s.daemonHoldsRenewal(a) == apigen.EndSessionWaitDaemonUnreachable {
			s.forget(id)
		}
		s.audit(a, "keeps its token: the noted renewal was taken back", by, a.RunState, a.RunState)
		s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
		s.Kick() // a message may wait for it
	}
	return s.Get(ctx, id)
}

// renewTokens does the noted renewals that can be done.
func (s *Service) renewTokens(ctx context.Context) {
	noted, err := s.q.ListTokenRenewals(ctx)
	if err != nil {
		s.warn("renew tokens", err)
		return
	}
	s.mu.Lock()
	still := map[uuid.UUID]bool{}
	for _, a := range noted {
		still[a.ID] = true
	}
	for id := range s.renewalHeld {
		if !still[id] {
			delete(s.renewalHeld, id)
		}
	}
	s.mu.Unlock()
	for _, a := range noted {
		if s.renewingNow(a.ID) {
			continue
		}
		if started, err := s.renewNoted(ctx, a); started {
			continue
		} else {
			s.warn("renew tokens", err)
			s.renewalLooked(a.ID, false)
		}
	}
}

// renewingNow: the agent's noted renewal is talking to qits-idp off-pass.
func (s *Service) renewingNow(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewing[id]
}

// renewNoted checks whether the agent's noted renewal can proceed now, stops its harness if one may run, and hands
// the qits-idp work off the pass. started: the off-pass renewal was launched and will call renewalLooked when done.
func (s *Service) renewNoted(ctx context.Context, a store.AgentWorktree) (started bool, _ error) {
	if !s.renewable(a) || !s.renewalDue(a) {
		return false, nil
	}
	var w *store.Workspace
	var err error
	if a.WorkspaceID != nil {
		if w, err = s.activeWorkspace(ctx, *a.WorkspaceID); err != nil {
			return false, err
		}
	}
	if why := s.renewalWaitsFor(a, w); why != noWait {
		s.noteRenewalWait(a, why, false)
		return false, nil
	}
	// What cannot be read is found out before anything is stopped.
	if _, err := s.tokenMintOf(ctx, a); err != nil {
		return false, s.renewalFailed(ctx, a, false, err)
	}
	stopped := false
	if s.mayRunHarness(a, w) {
		if stopped, err = s.stopForRenewal(ctx, a, w); err != nil || !stopped {
			s.sessionChanges(a.ID, false)
			return false, err
		}
	}
	s.startNotedRenewal(ctx, a, stopped)
	return true, nil
}

// startNotedRenewal runs the qits-idp mint/store/revoke tail off the scheduler pass so a slow qits-idp does not
// hold up other agents.
func (s *Service) startNotedRenewal(ctx context.Context, a store.AgentWorktree, stopped bool) {
	if stopped {
		ctx = context.WithoutCancel(ctx) // no shutdown leaves it half done
	}
	s.mu.Lock()
	s.renewing[a.ID] = true
	s.mu.Unlock()
	s.state().renewals.Add(1)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer s.state().renewals.Add(-1)
		s.finishNotedRenewal(ctx, a, stopped)
	}()
}

func (s *Service) finishNotedRenewal(ctx context.Context, a store.AgentWorktree, stopped bool) {
	deleted := false
	defer func() {
		if stopped {
			s.forget(a.ID) // so driveRunning starts it, on whichever token it has then
			s.sessionChanges(a.ID, false)
		}
		s.mu.Lock()
		delete(s.renewing, a.ID)
		s.mu.Unlock()
		s.Kick()
		s.renewalLooked(a.ID, deleted)
	}()
	done, err := s.replaceToken(ctx, a.ID, deref(a.TokenRenewalRequestedBy), stopped, func(row store.AgentWorktree) error {
		if row.State == apigen.AgentStateRemoved.String() || !sameTime(row.TokenRenewalRequestedAt, a.TokenRenewalRequestedAt) ||
			!sameString(row.CommissionedToken, a.CommissionedToken) || !sameStart(row, a) {
			return errNotToRenew
		}
		return nil
	})
	switch {
	case errors.Is(err, errNotToRenew):
		s.log().Info("a noted token renewal was taken back or overtaken while the agent was stopped for it", "agent", a.ID)
		if stopped {
			s.warn("renew tokens", s.stoppedForRenewal(ctx, a))
		}
		return
	case err != nil:
		s.warn("renew tokens", s.renewalFailed(ctx, a, stopped, err))
		return
	}
	deleted = s.revokeRenewed(ctx, done)
	s.settled(ctx, done.row)
}

// stopForRenewal has the daemon stop the agent's harness, if the request still stands and nothing is in the way.
func (s *Service) stopForRenewal(ctx context.Context, a store.AgentWorktree, w *store.Workspace) (bool, error) {
	row, found, err := s.getAgent(ctx, a.ID)
	if err != nil || !found || row.State == apigen.AgentStateRemoved.String() || !sameTime(row.TokenRenewalRequestedAt, a.TokenRenewalRequestedAt) ||
		!sameInt(row.WorkspaceID, a.WorkspaceID) || !sameString(row.SessionID, a.SessionID) {
		return false, err // a later pass sees what it is now
	}
	if why := s.renewalWaitsFor(row, w); why != noWait {
		s.noteRenewalWait(row, why, false)
		return false, nil
	}
	session := nonBlank(row.SessionID)
	if session == nil { // it was stopped meanwhile
		return false, nil
	}
	s.sessionChanges(a.ID, true)
	// A daemon that never started the agent runs no harness of it.
	if why, _ := s.yieldIdleOn(ctx, w.ID, a.ID, *session); why != noWait {
		s.noteRenewalWait(row, why, true)
		return false, nil
	}
	return true, nil
}

// sameStart: no other process started the agent since before was read.
func sameStart(row, before store.AgentWorktree) bool {
	return row.StartedAt == nil || (sameTime(row.StartedAt, before.StartedAt) && sameString(row.CommandID, before.CommandID))
}

// stoppedForRenewal writes that the agent's harness was stopped and its token is still the one it was.
func (s *Service) stoppedForRenewal(ctx context.Context, a store.AgentWorktree) error {
	return s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.State == apigen.AgentStateRemoved.String() || row.StartedAt == nil || !sameStart(row, a) {
			return err
		}
		row.StartedAt = nil
		return update(ctx, q, row)
	})
}

// renewalFailed keeps that a try failed, for the next one and for whoever looks.
func (s *Service) renewalFailed(ctx context.Context, a store.AgentWorktree, stopped bool, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err() // cut short by the shutdown
	}
	if stopped {
		s.warn("renew tokens", s.stoppedForRenewal(ctx, a))
	}
	why := cause.Error()
	if r, ok := lifecycle.AsRefusal(cause); ok && !errors.As(cause, new(*tokenUnavailable)) {
		why = r.Message
	}
	why = cut(redact.Tokens(why), 500)
	n, err := s.q.FailTokenRenewal(ctx, store.FailTokenRenewalParams{ID: a.ID, FailedAt: s.now().Truncate(time.Microsecond), Error: why})
	if isNoRows(err) {
		return nil // taken back meanwhile
	}
	if err != nil {
		return err
	}
	log := s.log().Warn
	if n == renewAlarm {
		log = s.log().Error
	}
	log("an agent's noted token renewal failed; it goes on with its old token, and the renewal is tried again", "agent", a.ID,
		"name", deref(a.AgentName), "work", a.Item(), "failures", n, "next", instant(s.now().Add(renewalPause(n))), "error", why)
	s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
	return nil
}

// renewalPause is how long after failures in a row the next try comes.
func renewalPause(failures int32) time.Duration {
	if failures <= 0 {
		return 0
	}
	return min(renewRetry<<min(failures-1, 10), renewRetryMax)
}

// renewalDue: the pause after the last failed try is over.
func (s *Service) renewalDue(a store.AgentWorktree) bool {
	return a.TokenRenewalFailedAt == nil || !a.TokenRenewalFailedAt.Add(renewalPause(a.TokenRenewalFailures)).After(s.now())
}

// renewalWaitsFor is what this service knows that stands in the way of the noted renewal. A text that only waits on
// the row does not: it is said after the start. noWait as well when no harness runs.
func (s *Service) renewalWaitsFor(a store.AgentWorktree, w *store.Workspace) apigen.EndSessionWait {
	if !s.mayRunHarness(a, w) {
		return noWait
	}
	why := s.restWaitsFor(a, a.SaidAt != nil && saidStands(a))
	session := nonBlank(a.SessionID) != nil
	if why == apigen.EndSessionWaitStarting && session && (a.StartedAt == nil || a.StartRefusal != nil) && !s.replaceBegun(w.ID) {
		return noWait // nothing may run for long, such as after a refused start: the daemon knows
	}
	if why == noWait && !session {
		return apigen.EndSessionWaitStarting // the daemon is asked by the session, and none is known yet
	}
	if why == noWait && s.restsAfterError(a) {
		return apigen.EndSessionWaitNotQuietYet // the end of the harness would hide whether that was a usage limit
	}
	return why
}

// noteRenewalWait keeps why the renewal was not done, and logs it once for each new reason.
func (s *Service) noteRenewalWait(a store.AgentWorktree, why apigen.EndSessionWait, daemon bool) {
	held := heldRenewal{asked: *a.TokenRenewalRequestedAt, why: why, daemon: daemon}
	s.mu.Lock()
	before := s.renewalHeld[a.ID]
	s.renewalHeld[a.ID] = held
	s.mu.Unlock()
	if before.why != why || !before.asked.Equal(held.asked) {
		s.log().Info("an agent's token renewal waits", "agent", a.ID, "name", deref(a.AgentName), "why", why.String())
	}
}

// daemonHoldsRenewal is why the daemon refused the renewal last, noWait when it did not.
func (s *Service) daemonHoldsRenewal(a store.AgentWorktree) apigen.EndSessionWait {
	s.mu.Lock()
	defer s.mu.Unlock()
	held := s.renewalHeld[a.ID]
	if !held.daemon || a.TokenRenewalRequestedAt == nil || !held.asked.Equal(*a.TokenRenewalRequestedAt) {
		return noWait
	}
	return held.why
}

// tokenRenewalView is the noted renewal as the views show it, nil when none is.
func (s *Service) tokenRenewalView(a store.AgentWorktree, w *store.Workspace) *apigen.TokenRenewal {
	if a.TokenRenewalRequestedAt == nil || a.State == apigen.AgentStateRemoved.String() {
		return nil
	}
	v := &apigen.TokenRenewal{RequestedAt: *a.TokenRenewalRequestedAt, RequestedBy: deref(a.TokenRenewalRequestedBy),
		WaitsFor: nil, Failures: a.TokenRenewalFailures, FailedAt: a.TokenRenewalFailedAt, Error: a.TokenRenewalError}
	why := s.renewalWaitsFor(a, w)
	if why == noWait && s.renewalDue(a) && s.mayRunHarness(a, w) {
		why = s.daemonHoldsRenewal(a) // what only it sees
	}
	if why != noWait {
		v.WaitsFor = &why
	}
	return v
}

// heldForRenewal holds a new message of an agent that rests, for renewHold after the end of its turn at most, so that
// a noted renewal comes first: the message would begin the next turn before the daemon finds the agent at rest. The
// message stays on the row, and is said after the start with the new token.
func (s *Service) heldForRenewal(a store.AgentWorktree, now time.Time) bool {
	if a.TokenRenewalRequestedAt == nil || !s.renewable(a) || !s.renewalDue(a) || s.restWaitsFor(a, false) != noWait ||
		s.daemonHoldsRenewal(a) == apigen.EndSessionWaitDaemonTooOld {
		return false
	}
	ended := s.activity.freeAt(a)
	left := ended.Add(renewHold).Sub(now)
	if ended.IsZero() || left <= 0 {
		return false
	}
	next := ended.Add(renewSettle).Sub(now)
	if next <= 0 {
		next = renewSettle
	}
	time.AfterFunc(min(next, left), s.Kick)
	return true
}

// nextRenewalLook is what the next look of a pass at the agent's noted renewal will be told on.
func (s *Service) nextRenewalLook(id uuid.UUID) *renewalLook {
	s.mu.Lock()
	defer s.mu.Unlock()
	look := s.renewalLooks[id]
	if look == nil {
		look = &renewalLook{done: make(chan struct{})}
		s.renewalLooks[id] = look
	}
	return look
}

func (s *Service) renewalLooked(id uuid.UUID, oldTokenDeleted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if look := s.renewalLooks[id]; look != nil {
		look.oldTokenDeleted = oldTokenDeleted
		close(look.done)
		delete(s.renewalLooks, id)
	}
}
