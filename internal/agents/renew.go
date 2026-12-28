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
// its next start carries the new token. Without force, an agent with a turn
// running (or harness work in the background) is refused, as the restart
// would stop it.
//
// A RUNNING ad-hoc agent is stopped instead: its leader's terminal ends with
// the harness, and stops the agent then anyway. Its next start carries the new
// token.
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
	if !holdsToken(a) || s.Tokens == nil || !edgeConfigured(s.Domain) {
		return RenewedToken{}, conflict(CodeNoToken, "The agent holds no token; it gets one on its next start.")
	}
	if !force && s.turnRunning(ctx, a) {
		return RenewedToken{}, conflict(CodeBusy, "The agent has a turn running; renew with force to stop it.")
	}
	old := *a.CommissionedTokenID

	var tok lifecycle.Token
	var refs []string
	standing := isStanding(a) && !isWorker(a)
	if standing {
		if refs, err = s.standingRefs(ctx, id); err != nil {
			return RenewedToken{}, err
		}
		if refs == nil {
			refs = []string{}
		}
		project := ""
		if !s.WithoutProject.For(ctx, lifecycle.TokenDeveloper) {
			if project, err = s.projectUUID(ctx, a); err != nil {
				return RenewedToken{}, err
			}
		}
		tok, err = s.Tokens.CommissionStandingAgent(ctx, id.String(), deref(a.ProjectSlug), project, deref(a.AgentName), refs)
	} else if isProject(a) {
		tok, err = s.commissionProject(ctx, a)
	} else {
		project := ""
		var unknown error
		if !s.namesNoProject(ctx, a) {
			project, unknown = s.projectOf(ctx, a.Repository().Key())
		}
		if unknown != nil {
			s.log().Warn("an agent's token was not renewed: its project could not be read; nothing changed", "agent", id, "error", unknown)
			return RenewedToken{}, &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
				Message: "The agent's project could not be read; nothing changed. Try again."}
		}
		if refs, err = s.agentRefs(ctx, a); err != nil {
			return RenewedToken{}, err
		}
		var person string
		if person, err = s.personOf(ctx, a); err != nil {
			return RenewedToken{}, err
		}
		tok, err = s.Tokens.CommissionAgent(ctx, id.String(), project, refs, a.AdminAgent, person)
	}
	if errors.Is(err, lifecycle.ErrPersonGone) {
		s.log().Info("an agent's token was not renewed: its leader was deleted", "agent", id)
		return RenewedToken{}, leaderGone()
	}
	if err != nil {
		s.log().Warn("could not mint an agent's renewed token; nothing changed", "agent", id, "error", err)
		return RenewedToken{}, &lifecycle.Refusal{Status: http.StatusBadGateway, Code: CodeTokenUnavailable,
			Message: "qits-idp did not mint the agent's new token; nothing changed. Try again."}
	}
	// qits-idp rotates a project-agent token in place: the same id holds the
	// new value, and the old value is refused already. That id is never
	// deleted here, or the new token would go with it.
	rotated := tok.ID == old

	var row store.AgentWorktree
	err = s.tx(ctx, func(q *store.Queries) error {
		locked, err := lockedLive(ctx, q, id)
		if err != nil {
			return err
		}
		if deref(locked.CommissionedTokenID) != old {
			return conflict(CodeTokenChanged, "The agent's token changed while it was renewed; renew it again.")
		}
		locked.CommissionedTokenID, locked.CommissionedTokenSubject, locked.CommissionedToken = &tok.ID, &tok.Subject, &tok.Value
		if isNamed(a) || isWork(a) && !sameGitRefsJSON(locked.GitRefs, refs) {
			refsJSON, _ := json.Marshal(refs)
			locked.GitRefs = ptr(string(refsJSON))
		}
		row = locked
		return update(ctx, q, locked)
	})
	if err != nil {
		if rotated {
			// The old value is dead at qits-idp and the new one is not stored: the row
			// keeps a refused token until a second renewal stores one.
			s.log().Error("an agent's token was rotated at qits-idp, but the new one could not be stored; renew it again",
				"agent", id, "token", old, "error", err)
		} else {
			s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
		}
		return RenewedToken{}, err
	}
	if isWork(row) {
		s.settleWorkRefs(ctx, id) // an item assigned meanwhile gave its refs to the old token
	}
	s.audit(row, "token-renewed", by, row.RunState, row.RunState)
	s.log().Info("an agent's token was renewed", "agent", id, "oldToken", old, "newToken", tok.ID, "rotated", rotated)

	// A RUNNING agent's harness holds the old token in its environment: it is
	// started again on its session, as Restart does. When its daemon does not
	// answer, the new token stays stored and the old one is revoked all the
	// same (a renewal is asked for because the old one must go); the refusal
	// is answered, and a restart once the daemon is back starts the harness
	// with the new token.
	var restartErr error
	switch {
	case row.RunState != apigen.AgentRunStateRunning.String() || !(s.isStarted(id) || row.StartedAt != nil || s.parked(ctx, row)):
	case isAdhoc(row):
		_, restartErr = s.stopWhen(ctx, id, by, nil)
	default:
		restartErr = s.restartRunning(ctx, row, by)
	}

	deleted := rotated
	if !rotated {
		if err := s.Tokens.Revoke(context.WithoutCancel(ctx), old); err != nil {
			s.log().Error("could not delete an agent's old token at qits-idp; the commission reconcile deletes it",
				"agent", id, "token", old, "error", err)
		} else {
			deleted = true
		}
	}
	s.Kick()
	s.settled(ctx, row)
	if restartErr != nil {
		return RenewedToken{}, restartErr
	}
	v, err := s.Get(ctx, id)
	if err != nil {
		return RenewedToken{}, err
	}
	var out RenewedToken
	spread(&out, v)
	out.OldTokenDeleted = deleted
	return out, nil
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
