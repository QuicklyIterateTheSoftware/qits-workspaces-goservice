package agents

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Project agents (qits-4851): a project's desk, its named agents and its
// refinement sessions. qits-projects says which of them it wants; here they
// are agents that hold no work item and no branch, and all of a project's
// share one workspace, which hosts nobody else.

func isProject(a store.AgentWorktree) bool { return a.Kind == apigen.AgentKindProject.String() }

// holdsNoItem: an agent whose row names no work item of its own, so nothing
// that follows an item's status, branch or release applies to it.
func holdsNoItem(a store.AgentWorktree) bool { return isNamed(a) || isProject(a) }

// alwaysPlaced: an agent that is queued again however often its workspace
// fails to start. Only a person or its project stops it.
func alwaysPlaced(a store.AgentWorktree) bool { return isStanding(a) || isProject(a) }

// projectSlotFor is the workspace the project agents of a's repository share,
// opened when there is none. nil when a has to wait: it could not be opened,
// or it failed and is started again in place, since its volume holds the
// checkout and a repository has only the one.
func (s *Service) projectSlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	w, err := s.q.FindProjectSlot(ctx, store.FindProjectSlotParams(a.Repository()))
	if isNoRows(err) {
		w, err = s.Lifecycle.CreateProjectSlot(ctx, a.Repository().Key())
	}
	if err != nil {
		s.log().Warn("no project workspace for an agent; it stays queued", "agent", a.ID, "error", err)
		return nil
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
		s.restartInPlace(a, w)
		return nil
	}
	return &w.ID
}

// onlyProjectAgents: every live agent there is a project agent.
func onlyProjectAgents(live []store.AgentWorktree) bool {
	for _, o := range live {
		if !isProject(o) {
			return false
		}
	}
	return true
}

// projectUUID is the UUID of the agent's project, which a token's claims name it by: the row's, else the
// one its slug has.
func (s *Service) projectUUID(ctx context.Context, a store.AgentWorktree) (string, error) {
	if a.ProjectID != nil {
		return *a.ProjectID, nil
	}
	id, err := s.projectID(ctx, deref(a.ProjectSlug))
	if err == nil && id == "" {
		err = errors.New("qits-projects lists no project " + deref(a.ProjectSlug))
	}
	return id, err
}

// errNoItemUUID: a refinement session's token cannot be minted, nor the session started without it.
var errNoItemUUID = errors.New("qits-projects does not say the UUID of the work item, which the claim entity of a refinement session's token needs")

func (s *Service) commissionProject(ctx context.Context, a store.AgentWorktree) (lifecycle.Token, error) {
	project, err := s.projectUUID(ctx, a)
	if err != nil {
		return lifecycle.Token{}, err
	}
	entity := deref(a.TokenEntity)
	if q := deref(a.TokenEntityQualifiedID); entity == "" && q != "" {
		item, found, err := s.lookUpWork(ctx, q)
		if err != nil {
			return lifecycle.Token{}, err
		}
		if !found {
			return lifecycle.Token{}, errors.New("qits-projects knows no work item " + q)
		}
		// qits-projects compares the claim with the UUID, and a token without the claim is bound to no item.
		if !uuidShaped.MatchString(item.WorkID) {
			return lifecycle.Token{}, fmt.Errorf("%w: %s", errNoItemUUID, q)
		}
		entity = item.WorkID
	}
	return s.Tokens.CommissionProjectAgent(ctx, deref(a.TokenKind), cmp.Or(deref(a.TokenContext), project), project, entity)
}

// mintProjectToken gives a project agent without a token its own. One another
// writer stored first stays, and this one is deleted. The error is errNoItemUUID: any other is logged,
// and the agent starts without a token.
func (s *Service) mintProjectToken(ctx context.Context, id uuid.UUID) error {
	if s.Tokens == nil || !edgeConfigured(s.Domain) {
		return nil
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || holdsToken(a) || a.State == apigen.AgentStateRemoved.String() || !isProject(a) {
		return nil
	}
	tok, err := s.commissionProject(ctx, a)
	if err != nil {
		s.log().Warn("could not mint a project agent's token; the next start tries again", "agent", id, "name", deref(a.AgentName),
			"kind", deref(a.TokenKind), "error", err)
		if errors.Is(err, errNoItemUUID) {
			return err
		}
		return nil
	}
	stored := false
	err = s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || holdsToken(row) || row.State == apigen.AgentStateRemoved.String() {
			return err
		}
		row.CommissionedTokenID, row.CommissionedTokenSubject, row.CommissionedToken = &tok.ID, &tok.Subject, &tok.Value
		stored = true
		return update(ctx, q, row)
	})
	if err != nil || !stored {
		s.warn("store a project agent's token", err)
		s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
	}
	return nil
}
