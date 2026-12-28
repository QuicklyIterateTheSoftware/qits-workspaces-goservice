package agents

import (
	"cmp"
	"context"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// An agent whose work item goes to somebody else, or to nobody, gets a turn
// that says so, so that it stops working on it (qits-5035).
//
// No turn when the agent made the change itself, when the item is at an end,
// when the agent is not ACTIVE, and when the agent holds the item again by
// now. standing_agent_notice is claimed with the turn, so an event delivered
// twice gives one.

// takenOverText is `(<who> has assigned <item> to <holder>: …)`, or
// `(<who> has unassigned <item> from you: …)`.
func takenOverText(e EntityAssignedEvent, item string) string {
	const stop = ": stop working on it, and say on the item what you have not pushed)"
	who := standingActor(e.ChangedByName, e.ChangedBy)
	to := strings.TrimSpace(deref(e.Assignee))
	switch {
	case to == "" && e.holder().nameAlone():
		if who == "" {
			return "(" + item + " was unassigned from you" + stop
		}
		return "(" + who + " has unassigned " + item + " from you" + stop
	case to == "" || uuidShaped.MatchString(to):
		to = "somebody else"
	case to == item && deref(e.AssigneeType) == assigneeAgent:
		to = "the agent dispatched for it" // which has the item's id as its name
	}
	if who == "" {
		return "(" + item + " was assigned to " + to + stop
	}
	return "(" + who + " has assigned " + item + " to " + to + stop
}

// atAnEnd: nobody works on an item with this status any more.
func atAnEnd(status string) bool {
	return isClosed(ptr(strings.TrimSpace(status))) || isClosedClaimStatus(status)
}

// IsOpen: the item is one that its holder still has to work on. A feature and a task are parts of their
// epic, and never open by themselves.
func (w WorkItem) IsOpen() bool {
	switch strings.ToUpper(strings.TrimSpace(w.Archetype)) {
	case "FEATURE", "TASK":
		return false
	}
	return !atAnEnd(w.Status)
}

// tellTakenOver tells the agent that the item of e is no longer its own.
func (s *Service) tellTakenOver(ctx context.Context, eventID string, agent store.AgentWorktree, item workids.Ref, e EntityAssignedEvent) error {
	if atAnEnd(e.Status) || agent.State != apigen.AgentStateActive.String() ||
		e.ChangedBy != nil && agent.CommissionedTokenSubject != nil && *e.ChangedBy == *agent.CommissionedTokenSubject {
		return nil
	}
	if s.Projects != nil {
		// The item as it is now: the event may be late.
		now, found, err := s.Projects.WorkItem(ctx, cmp.Or(strings.TrimSpace(e.EntityID), strings.TrimSpace(e.QualifiedID)))
		switch {
		case err != nil:
			s.log().Warn("a work item could not be read; its previous holder is told by the event alone", "entity", e.EntityID, "agent", agent.ID, "error", err)
		case found && (atAnEnd(now.Status) || standingMatchesAssignee(agent, now.holder()) && (!now.holder().nameAlone() || !isNamed(agent) ||
			s.isOfProject(ctx, agent, now))):
			return nil
		}
	}
	if !isNamed(agent) && s.parked(ctx, agent) {
		// A turn would start its stopped workspace, only to say that there is nothing to do.
		s.log().Info("an agent whose item was taken over is not told: its workspace is stopped", "agent", agent.ID, "entity", e.EntityID)
		return nil
	}
	_, err := s.queueNotice(ctx, agent.ID, eventID, takenOverText(e, eventItemName(e.QualifiedID, item, projectRefOf(e.ProjectID, e.ProjectSlug), e.Number)),
		func(a store.AgentWorktree) bool { return isNamed(a) || a.Kind == apigen.AgentKindWork.String() })
	return err
}

// dispatchedHolder is the ACTIVE agent dispatched for a work item that held
// the item of e before it moved. The named agents are the roster's.
func (s *Service) dispatchedHolder(ctx context.Context, item workids.Ref, e EntityAssignedEvent) (store.AgentWorktree, bool, error) {
	none := store.AgentWorktree{}
	was := e.previousHolder()
	var a store.AgentWorktree
	if was.nameAlone() {
		if strings.TrimSpace(deref(was.name)) == "" {
			return none, false, nil
		}
		row, err := s.q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(item))
		if isNoRows(err) {
			return none, false, nil
		}
		if err != nil {
			return none, false, err
		}
		a = row
	} else {
		id, err := uuid.Parse(strings.TrimSpace(deref(was.id)))
		if err != nil {
			return none, false, nil
		}
		row, found, err := s.getAgent(ctx, id)
		if err != nil || !found {
			return none, false, err
		}
		a = row
	}
	moved := standingMatchesAssignee(a, was) && !standingMatchesAssignee(a, e.holder())
	return a, moved && a.Kind == apigen.AgentKindWork.String() && a.State == apigen.AgentStateActive.String(), nil
}

// heldByAnother: qits-projects says that a user or another agent holds the
// item the agent was dispatched for, by type and id. Not so for nobody, for a
// name without an id, and when it does not answer.
func (s *Service) heldByAnother(ctx context.Context, id uuid.UUID) bool {
	if s.Projects == nil {
		return false
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || a.Item() == "" {
		return false
	}
	item, found, err := s.Projects.WorkItem(ctx, a.Item())
	if err != nil {
		s.log().Warn("a work item could not be read; its agent is nudged, or its workspace started, whoever holds it", "work", a.Item(), "agent", id, "error", err)
		return false
	}
	h := item.holder()
	return found && strings.TrimSpace(deref(h.typ)) != "" && strings.TrimSpace(deref(h.id)) != "" && !h.isAgent(id)
}
