package agents

import (
	"context"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Project agents (qits-4851): a project's desk, its named agents and its
// refinement sessions. qits-projects says which of them it wants; here they
// are agents that hold no work item and no branch, and all of a project's
// share one workspace, which hosts nobody else.

func isProject(a store.AgentWorktree) bool { return a.Kind == store.KindProject }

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
	w, err := s.q.FindProjectSlot(ctx, a.RepositoryID)
	if isNoRows(err) {
		w, err = s.Lifecycle.CreateProjectSlot(ctx, a.RepositoryID)
	}
	if err != nil {
		s.log().Warn("no project workspace for an agent; it stays queued", "agent", a.ID, "error", err)
		return nil
	}
	if w.RuntimeStatus == store.RuntimeFailed {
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

func (s *Service) commissionProject(ctx context.Context, a store.AgentWorktree) (lifecycle.Token, error) {
	return s.Tokens.CommissionProjectAgent(ctx, deref(a.TokenKind), deref(a.TokenContext), deref(a.ProjectID), deref(a.TokenEntity))
}

// mintProjectToken gives a project agent without a token its own. One another
// writer stored first stays, and this one is deleted.
func (s *Service) mintProjectToken(ctx context.Context, id uuid.UUID) {
	if s.Tokens == nil || !edgeConfigured(s.Domain) {
		return
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || holdsToken(a) || a.State == store.AgentRemoved || !isProject(a) {
		return
	}
	tok, err := s.commissionProject(ctx, a)
	if err != nil {
		s.log().Warn("could not mint a project agent's token; the next start tries again", "agent", id, "name", deref(a.AgentName),
			"kind", deref(a.TokenKind), "error", err)
		return
	}
	stored := false
	err = s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || holdsToken(row) || row.State == store.AgentRemoved {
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
}
