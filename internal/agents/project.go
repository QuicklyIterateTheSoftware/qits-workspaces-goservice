package agents

import (
	"cmp"
	"context"
	"errors"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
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

// projectUUID is the UUID of the agent's project, which a token's claims name it by.
func (s *Service) projectUUID(ctx context.Context, a store.AgentWorktree) (string, error) {
	id, err := s.projectID(ctx, deref(a.ProjectSlug))
	if err == nil && id == "" {
		err = errors.New("qits-projects lists no project " + deref(a.ProjectSlug))
	}
	return id, err
}

// tokenProject is the UUID of the project the token of a project agent names: the agent's, but for a
// refinement session that of its work item. The refinement sessions of every project share one workspace
// (qits-5404), and qits-projects judges a token by the project it names. The item's qualified id says its
// project; a row that has the UUID alone is asked for at qits-projects. What cannot be told is an error,
// never the workspace's project.
func (s *Service) tokenProject(ctx context.Context, a store.AgentWorktree) (string, error) {
	if deref(a.TokenKind) != kindRefinement {
		return s.projectUUID(ctx, a)
	}
	item, err := roomItem(a)
	if err != nil {
		return "", err
	}
	if item.QualifiedID == "" {
		name, err := s.workIDs.Name(ctx, item.WorkID)
		if err != nil {
			return "", err
		}
		if name == "" {
			return "", errors.New("qits-projects has no work item " + item.WorkID)
		}
		item.QualifiedID = name
	}
	slug := workids.ProjectOf(item.QualifiedID)
	if slug == deref(a.ProjectSlug) {
		return s.projectUUID(ctx, a)
	}
	id, err := s.projectID(ctx, slug)
	if err == nil && id == "" {
		err = errors.New("qits-projects lists no project " + cut(slug, 100) + ", of the work item " + cut(item.QualifiedID, 100))
	}
	return id, err
}

// roomItem is the work item of a refinement session, by one id at least.
func roomItem(a store.AgentWorktree) (workids.Ref, error) {
	item := workids.RefOf(deref(a.TokenEntity), deref(a.TokenEntityQualifiedID))
	if item.QualifiedID == "" && !workids.IsUUID(item.WorkID) {
		return item, errors.New("the refinement session's work item has no id: " + cut(item.WorkID, 100))
	}
	return item, nil
}

// projectTokenKind is the kind of a project agent's token.
func projectTokenKind(a store.AgentWorktree) string {
	switch deref(a.TokenKind) {
	case kindRefinement:
		return lifecycle.TokenRoom
	case "named-agent":
		return lifecycle.TokenUIBuilder
	}
	return lifecycle.TokenDesk
}

func (s *Service) commissionProject(ctx context.Context, a store.AgentWorktree) (lifecycle.Token, error) {
	mint, err := s.projectMint(ctx, a)
	if err != nil {
		return lifecycle.Token{}, err
	}
	return mint(ctx)
}

// projectMint reads what the token of a project agent states; the answer mints it.
func (s *Service) projectMint(ctx context.Context, a store.AgentWorktree) (func(context.Context) (lifecycle.Token, error), error) {
	project, tokenContext := "", deref(a.TokenContext)
	without := s.WithoutProject.For(ctx, projectTokenKind(a))
	if without && deref(a.TokenKind) == kindRefinement {
		if _, err := roomItem(a); err != nil { // its claim entity needs one
			return nil, err
		}
	}
	if !without || tokenContext == "" { // a row without a context has the project for it
		var err error
		if project, err = s.tokenProject(ctx, a); err != nil {
			return nil, err
		}
		tokenContext = cmp.Or(tokenContext, project)
	}
	if without {
		project = ""
	}
	// The claim names the item by its qualified id; qits-projects takes either (qits-4935).
	entity := cmp.Or(deref(a.TokenEntityQualifiedID), deref(a.TokenEntity))
	return func(ctx context.Context) (lifecycle.Token, error) {
		return s.Tokens.CommissionProjectAgent(ctx, a.ID.String(), deref(a.TokenKind), tokenContext, project, entity)
	}, nil
}

// mintProjectToken gives a project agent without a token its own. One another
// writer stored first stays, and this one is deleted.
func (s *Service) mintProjectToken(ctx context.Context, id uuid.UUID) {
	if s.Tokens == nil || !edgeConfigured(s.Domain) {
		return
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || holdsToken(a) || a.State == apigen.AgentStateRemoved.String() || !isProject(a) {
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
}
