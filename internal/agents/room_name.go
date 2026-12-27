package agents

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The session name of a refinement session (qits-4854): its daemon names it for the work item it
// refines, as it does for an item's own agent, and types a `/rename` when the facts change. That is
// no message: it starts no turn.
//
// The item is only what the session is about. The agent does not work on it, so nothing of it is
// kept on the row, where attention, the cleanup, the counts and the lists read an agent's item: a
// start reads the facts from qits-projects, and a mark passes them on.

// roomFacts are the item of a refinement session, for its start: its readable id, and its facts with
// the source of its block. Facts that cannot be read are nil, and the daemon keeps those it has.
func (s *Service) roomFacts(ctx context.Context, a store.AgentWorktree) (id *string, facts *EntityFacts, blockSource *string) {
	id = trimmed(a.TokenEntityQualifiedID)
	ref := deref(id)
	if ref == "" {
		ref = deref(trimmed(a.TokenEntity))
	}
	if !isProject(a) || ref == "" || s.Projects == nil {
		return id, nil, nil
	}
	call, cancel := context.WithTimeout(ctx, sessionNameWait)
	defer cancel()
	item, found, err := s.Projects.WorkItem(call, ref)
	if err != nil || !found {
		s.log().Warn("could not read the work item of a refinement session for its name", "agent", a.ID, "item", ref, "found", found, "error", err)
		return id, nil, nil
	}
	if id == nil {
		id = trimmed(&item.QualifiedID)
	}
	return id, FactsOf(&item.Title, &item.Status, item.Blocked), trimmed(item.BlockSource)
}

// roomProject is the slug of the project whose checkout the refinement session of item starts in, "" for
// that of the workspace's own project and for every other agent (qits-5430).
func roomProject(a store.AgentWorktree, item *string) string {
	own := deref(a.ProjectSlug)
	if !isProject(a) || deref(a.TokenKind) != kindRefinement || own == "" {
		return ""
	}
	if of := workids.ProjectOf(workids.RefOf(deref(a.TokenEntity), deref(item)).QualifiedID); of != own {
		return of
	}
	return ""
}

// tellRooms tells the running refinement sessions of an item its new facts. A daemon that does not
// take them is told at the next start or mark.
func (s *Service) tellRooms(ctx context.Context, item workids.Ref, f Facts, blockSource *string) {
	rooms, err := s.q.ListRunningRefinementsOfItem(ctx, store.ListRunningRefinementsOfItemParams{QualifiedID: item.QualifiedID, ItemID: item.WorkID})
	if err != nil {
		s.warn("refinement session name", err)
		return
	}
	n := f.normalized()
	for _, a := range rooms {
		if a.WorkspaceID == nil || !s.isStarted(a.ID) || s.Daemon == nil {
			continue
		}
		title := n.Title
		if title == nil {
			title = a.Description
		}
		s.noteFacts(a.ID) // before and after, as in mark
		s.entity(ctx, *a.WorkspaceID, a.ID, title, n.Status, n.Blocked, trimmed(blockSource))
		s.noteFacts(a.ID)
	}
}
