package agents

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The agents of one work item. Nothing creates one any more (qits-5425), but those that stand in the
// database go on until they are removed, so the tests create them here as the service did.

// Request is what an agent of one item is created with.
type Request struct {
	RepositoryID, WrapperBranch, WorkID string
	EntityID, TicketID, EpicID          *string
	// Harness is CLAUDE, KIMI or AGY; CLAUDE when empty.
	Harness     string
	Instruction *string
	Facts       *Facts
}

// Dispatch holds the created agent.
type Dispatch struct{ Agent Agent }

// Dispatch creates the work item's agent and has it placed.
func (s *Service) Dispatch(ctx context.Context, r Request) (Dispatch, error) {
	workID := trimSpace(r.WorkID)
	branch := trimSpace(r.WrapperBranch)
	repo, err := s.requireRepository(ctx, r.RepositoryID)
	if err != nil {
		return Dispatch{}, err
	}
	main := defaultBranchOf(repo)
	entityID, away, unverified := s.qualifiedID(ctx, workID, trimmed(r.EntityID))
	stored := entityID // qits-projects' answer, or nil for the background pass (qits-4935)
	if q := workids.Qualified(workID); away && q != "" {
		stored = &q // which finds the agent whichever id the next dispatch has
	}
	if unverified != nil {
		return Dispatch{}, unverified
	}
	id := uuid.Must(uuid.NewV7())
	harness := r.Harness
	if harness == "" {
		harness = apigen.AgentHarnessClaude.String()
	}
	refs, _ := json.Marshal(gitRefsFor(branch, main))
	now := s.now()
	a := store.AgentWorktree{}
	s.applyFacts(&a, r.Facts, nil, nil)
	repoProject, repoName := repo.Ref().Names()
	_, err = s.q.InsertAgent(ctx, store.InsertAgentParams{ID: id, RepositoryID: repo.ID,
		RepositoryProject: repoProject, RepositoryName: repoName, WorkID: &workID,
		EntityID: entityID, TicketID: trimmed(r.TicketID), EpicID: trimmed(r.EpicID),
		WrapperBranch: &branch, Harness: harness, PendingText: trimmed(r.Instruction), GitRefs: ptr(string(refs)),
		EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus, EntityBlocked: a.EntityBlocked,
		BlockedAt: a.BlockedAt, CreatedAt: now, QueuedAt: &now, CausationID: causation(ctx),
		WorkQualifiedID: stored})
	if err != nil {
		return Dispatch{}, err
	}
	s.log().Info("an agent was created", "agent", id, "work", workID, "branch", branch)
	s.relayActivity(ctx, store.AgentWorktree{ID: id, WorkID: &workID}, false, "AgentDispatched", nil, s.now())
	s.mintToken(ctx, id)
	s.placeQueued(ctx)
	s.Kick()
	placed, err := s.require(ctx, id)
	if err != nil {
		return Dispatch{}, err
	}
	v, err := s.view(ctx, placed)
	if err != nil {
		return Dispatch{}, err
	}
	return Dispatch{Agent: v}, nil
}

// qualifiedID is the qualified id qits-projects gives the work item. One for an item it does not know is left
// out, and while it does not answer the item stays without one, unless one was given or other rows miss theirs.
func (s *Service) qualifiedID(ctx context.Context, workID string, given *string) (qualified *string, away bool, _ error) {
	if s.Projects == nil {
		return nil, false, nil
	}
	item, found, err := s.Projects.WorkItem(ctx, workID)
	if err != nil {
		if given == nil {
			// The item may have an agent that only its qualified id finds: not a second one for it.
			if missing, unread := s.q.AreWorkIDsMissing(ctx); unread == nil && !missing {
				return nil, true, nil
			}
		}
		return nil, false, err
	}
	if !found || item.QualifiedID == "" {
		return nil, false, nil
	}
	return &item.QualifiedID, false, nil
}

func (s *Service) requireRepository(ctx context.Context, id string) (lifecycle.Repository, error) {
	if s.Repositories == nil || strings.TrimSpace(id) == "" {
		return lifecycle.Repository{}, notFound("Repository not found: " + cut(id, 64))
	}
	r, found, err := s.Repositories.Find(ctx, id)
	if err != nil {
		return r, err
	}
	if !found {
		return r, notFound("Repository not found: " + cut(id, 64))
	}
	return r, nil
}
