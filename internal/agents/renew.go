package agents

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// RenewedToken is a token renewal's answer (qits-4742): the agent as Get
// answers it, its fields top level, and whether its old token is gone at
// qits-idp.
type RenewedToken = apigen.RenewedToken

// RenewToken gives a live agent a new qits-idp token without ending it: a
// token with the same claims (project goes by WithoutProject) and Git refs is minted
// and stored, the old one is revoked, and a RUNNING agent's harness is started again on its session,
// so it reads the new QITS_TOKEN. A QUEUED or STOPPED agent is not started:
// its next start carries the new token. Without force, the renewal of an agent
// whose harness runs is noted, and done once the agent is at rest
// (renew_noted.go).
//
// A RUNNING ad-hoc agent is stopped instead: its leader's terminal ends with
// the harness, and stops the agent then anyway. Its next start carries the new
// token. Nobody's terminal is taken at some later moment, so its renewal is
// never noted: while it works it is refused without force.
func (s *Service) RenewToken(ctx context.Context, id uuid.UUID, force bool, by string) (RenewedToken, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return RenewedToken{}, err
	}
	if isAdhoc(a) { // no start or stop of it goes on meanwhile
		s.adhocLock.Lock()
		defer s.adhocLock.Unlock()
		if a, err = s.require(ctx, id); err != nil {
			return RenewedToken{}, err
		}
	}
	if a.State == apigen.AgentStateRemoved.String() {
		return RenewedToken{}, conflict(CodeRemoved, "The agent was removed.")
	}
	if !s.renewable(a) {
		return RenewedToken{}, noToken()
	}
	switch {
	case force:
	case isAdhoc(a):
		if s.turnRunning(ctx, a) {
			return RenewedToken{}, conflict(CodeBusy, "The ad-hoc agent works, and a renewal stops it; renew with force to do so now.")
		}
	default:
		noted, err := s.renewalIsNoted(ctx, a)
		if err != nil {
			return RenewedToken{}, err
		}
		if noted {
			return s.noteRenewal(ctx, a, by)
		}
	}
	return s.renewNow(ctx, id, by)
}

// renewable: the agent holds a token, and there is a qits-idp to renew it.
func (s *Service) renewable(a store.AgentWorktree) bool {
	return holdsToken(a) && s.Tokens != nil && edgeConfigured(s.Domain)
}

func noToken() error {
	return conflict(CodeNoToken, "The agent holds no token; it gets one on its next start.")
}

// renewNow renews the token, whatever the agent does.
func (s *Service) renewNow(ctx context.Context, id uuid.UUID, by string) (RenewedToken, error) {
	done, err := s.replaceToken(ctx, id, by, false, nil)
	if err != nil {
		return RenewedToken{}, err
	}
	row := done.row

	// A RUNNING agent's harness holds the old token in its environment: it is
	// started again on its session, as Restart does. When its daemon does not
	// answer, the new token stays stored and the old one is revoked all the
	// same (a renewal is asked for because the old one must go); the refusal
	// is answered, and a restart once the daemon is back starts the harness
	// with the new token.
	var restartErr error
	var w *store.Workspace
	if row.WorkspaceID != nil {
		if w, err = s.activeWorkspace(ctx, *row.WorkspaceID); err != nil {
			restartErr = err
		}
	}
	switch {
	case restartErr != nil:
	case row.RunState != apigen.AgentRunStateRunning.String() || !(s.isStarted(id) || row.StartedAt != nil || s.parked(ctx, row)):
	case isAdhoc(row):
		_, restartErr = s.stopWhen(ctx, id, by, nil)
	case !s.parked(ctx, row) && !s.mayRunHarness(row, w): // its container is still to come, and its start reads the new token
	default:
		restartErr = s.restartRunning(ctx, row, by)
	}
	deleted := s.revokeRenewed(ctx, done)
	s.Kick()
	s.settled(ctx, row)
	if restartErr != nil {
		return RenewedToken{}, restartErr
	}
	return s.renewedView(ctx, id, true, deleted)
}

func (s *Service) renewedView(ctx context.Context, id uuid.UUID, renewed, deleted bool) (RenewedToken, error) {
	v, err := s.Get(ctx, id)
	if err != nil {
		return RenewedToken{}, err
	}
	var out RenewedToken
	spread(&out, v)
	out.Renewed, out.OldTokenDeleted = renewed, deleted
	return out, nil
}

// tokenMint is what a renewed token states, read before anything changes.
type tokenMint struct {
	refs []string
	mint func(ctx context.Context) (lifecycle.Token, error)
}

// tokenMintOf reads what the agent's renewed token states. Nothing is minted yet.
func (s *Service) tokenMintOf(ctx context.Context, a store.AgentWorktree) (m tokenMint, err error) {
	id := a.ID.String()
	switch {
	case isStanding(a) && !isWorker(a):
		if m.refs, err = s.standingRefs(ctx, a.ID); err != nil {
			return m, err
		}
		if m.refs == nil {
			m.refs = []string{}
		}
		project := ""
		if !s.WithoutProject.For(ctx, lifecycle.TokenDeveloper) {
			if project, err = s.projectUUID(ctx, a); err != nil {
				return m, err
			}
		}
		m.mint = func(ctx context.Context) (lifecycle.Token, error) {
			return s.Tokens.CommissionStandingAgent(ctx, id, deref(a.ProjectSlug), project, deref(a.AgentName), m.refs)
		}
	case isProject(a):
		m.mint, err = s.projectMint(ctx, a)
	default:
		project := ""
		if !s.namesNoProject(ctx, a) {
			if project, err = s.projectOf(ctx, a.Repository().Key()); err != nil {
				s.log().Warn("an agent's token was not renewed: its project could not be read; nothing changed", "agent", id, "error", err)
				return m, &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
					Message: "The agent's project could not be read; nothing changed. Try again."}
			}
		}
		if m.refs, err = s.agentRefs(ctx, a); err != nil {
			return m, err
		}
		var person string
		if person, err = s.personOf(ctx, a); err != nil {
			return m, err
		}
		m.mint = func(ctx context.Context) (lifecycle.Token, error) {
			return s.Tokens.CommissionAgent(ctx, id, project, m.refs, a.AdminAgent, person)
		}
	}
	return m, err
}

// replacedToken is a renewal that is stored.
type replacedToken struct {
	row store.AgentWorktree
	old string // the id of the token before
	// rotated: qits-idp rotates a project-agent token in place: the same id holds the
	// new value, and the old value is refused already. That id is never
	// deleted here, or the new token would go with it.
	rotated bool
}

// replaceToken mints the agent's new token and stores it, one renewal at a time. may, unless nil, is asked of the row
// before anything is minted. stopped: the agent's harness was stopped for it, so its next start is a new one.
func (s *Service) replaceToken(ctx context.Context, id uuid.UUID, by string, stopped bool, may func(store.AgentWorktree) error) (replacedToken, error) {
	done, err := s.mintAndStore(ctx, id, stopped, may)
	if err != nil {
		return done, err
	}
	if isWork(done.row) {
		s.settleWorkRefs(ctx, id) // an item assigned meanwhile gave its refs to the old token
	}
	s.audit(done.row, "token-renewed", by, done.row.RunState, done.row.RunState)
	s.log().Info("an agent's token was renewed", "agent", id, "oldToken", done.old, "newToken", *done.row.CommissionedTokenID, "rotated", done.rotated)
	return done, nil
}

func (s *Service) mintAndStore(ctx context.Context, id uuid.UUID, stopped bool, may func(store.AgentWorktree) error) (done replacedToken, _ error) {
	s.renewLock.Lock()
	defer s.renewLock.Unlock()
	a, err := s.require(ctx, id)
	if err != nil {
		return done, err
	}
	if may != nil {
		if err := may(a); err != nil {
			return done, err
		}
	}
	if !s.renewable(a) {
		return done, noToken()
	}
	old := *a.CommissionedTokenID
	m, err := s.tokenMintOf(ctx, a)
	var tok lifecycle.Token
	if err == nil {
		tok, err = m.mint(ctx)
	} else if !isProject(a) {
		return done, err
	}
	if errors.Is(err, lifecycle.ErrPersonGone) {
		s.log().Info("an agent's token was not renewed: its leader was deleted", "agent", id)
		return done, leaderGone()
	}
	if err != nil {
		s.log().Warn("could not mint an agent's renewed token; nothing changed", "agent", id, "error", err)
		return done, &tokenUnavailable{cause: err}
	}
	done.old, done.rotated = old, tok.ID == old

	err = s.tx(ctx, func(q *store.Queries) error {
		locked, err := lockedLive(ctx, q, id)
		if err != nil {
			return err
		}
		if deref(locked.CommissionedTokenID) != old {
			return conflict(CodeTokenChanged, "The agent's token changed while it was renewed; renew it again.")
		}
		locked.CommissionedTokenID, locked.CommissionedTokenSubject, locked.CommissionedToken = &tok.ID, &tok.Subject, &tok.Value
		if isNamed(a) || isWork(a) && !sameGitRefsJSON(locked.GitRefs, m.refs) {
			refsJSON, _ := json.Marshal(m.refs)
			locked.GitRefs = ptr(string(refsJSON))
		}
		if stopped {
			locked.StartedAt = nil
		}
		done.row = locked
		return update(ctx, q, locked) // clears a noted renewal
	})
	if err != nil {
		if r, ok := lifecycle.AsRefusal(err); done.rotated && ok && r.Code == CodeRemoved {
			return done, err // nobody needs it any more; the commission reconcile deletes it
		}
		if done.rotated {
			// The old value is dead at qits-idp and the new one is not stored: the row
			// keeps a refused token until a second renewal stores one.
			s.log().Error("an agent's token was rotated at qits-idp, but the new one could not be stored; renew it again",
				"agent", id, "token", old, "error", err)
		} else {
			s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
		}
	}
	return done, err
}

// tokenUnavailable is the refusal of a renewal that qits-idp did not mint, with why.
type tokenUnavailable struct{ cause error }

func (e *tokenUnavailable) Error() string {
	return "qits-idp did not mint the token: " + e.cause.Error()
}

func (e *tokenUnavailable) Unwrap() error {
	return &lifecycle.Refusal{Status: http.StatusBadGateway, Code: CodeTokenUnavailable,
		Message: "qits-idp did not mint the agent's new token; nothing changed. Try again."}
}

// revokeRenewed revokes the token before the renewal, and tells whether it is gone.
func (s *Service) revokeRenewed(ctx context.Context, done replacedToken) bool {
	if done.rotated {
		return true
	}
	if err := s.Tokens.Revoke(context.WithoutCancel(ctx), done.old); err != nil {
		s.log().Error("could not delete an agent's old token at qits-idp; the commission reconcile deletes it",
			"agent", done.row.ID, "token", done.old, "error", err)
		return false
	}
	return true
}

// turnRunning: the agent's harness is in a turn, or its daemon reports it
// busy in the background (a subagent, a monitor or a background shell).
func (s *Service) turnRunning(ctx context.Context, a store.AgentWorktree) bool {
	if a.RunState != apigen.AgentRunStateRunning.String() || !s.isStarted(a.ID) {
		return false
	}
	if a.WaitingSince == nil {
		return true
	}
	if a.WorkspaceID == nil || s.Daemon == nil {
		return false
	}
	answer := s.checkCleanup(ctx, *a.WorkspaceID, a.ID, ptr(false)) // only whether it is busy
	return answer.found && answer.check.busy
}
