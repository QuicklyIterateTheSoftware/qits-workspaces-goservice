package waits

import (
	"cmp"
	"context"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The wait events, with the Java records' names and fields (workspaces-events).
// eventId and occurredAt ride the envelope; a null field is left out of the
// payload, as the Java library's canonical JSON does it.
const (
	NameAgentWaitClosed = "AgentWaitClosed"
	NameDeskWaitClosed  = "DeskWaitClosed"
)

type agentWaitClosed struct {
	rowTwins
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	ProjectID       string  `json:"projectId,omitempty"`
	ProjectSlug     string  `json:"projectSlug,omitempty"`
	WaitID          string  `json:"waitId"`
	State           string  `json:"state"`
	MatchedEventID  *string `json:"matchedEventId,omitempty"`
	Label           *string `json:"label,omitempty"`
	Reason          *string `json:"reason,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// deskWaitClosed is the desk's wake (qits-1618): qits-projects hands turn to
// the desk. Its id is the row's closed_event_id, so a re-publish is the same
// event.
type deskWaitClosed struct {
	WaitID             string  `json:"waitId"`
	ProjectID          string  `json:"projectId"`
	ProjectSlug        string  `json:"projectSlug,omitempty"`
	Label              string  `json:"label"`
	State              string  `json:"state"`
	EventName          *string `json:"eventName,omitempty"`
	MatchedEventID     *string `json:"matchedEventId,omitempty"`
	Turn               *string `json:"turn,omitempty"`
	ClosedAt           string  `json:"closedAt"`
	SubjectKind        *string `json:"subjectKind,omitempty"`
	SubjectRef         *string `json:"subjectRef,omitempty"`
	SubjectQualifiedID *string `json:"subjectQualifiedId,omitempty"`
}

// agentIDs are the five ids every agent wait event carries, read after the
// write committed.
type agentIDs struct {
	agentID, workID, repositoryID, projectID string
	workspaceID                              *string
	rowTwins
}

// rowTwins are the row's store.Repository.Key and Item: an event's twins are looked up by them, also for
// a row without the UUIDs.
type rowTwins struct{ repository, item string }

func twinsOf(a store.AgentWorktree) rowTwins { return rowTwins{a.Repository().Key(), a.Item()} }

func idOrNone(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// pending is news of one agent's wait once its write committed: for the open pages, and with a build also an
// event, built from the agent's ids.
type pending struct {
	agentID uuid.UUID
	name    string
	build   func(a agentIDs) any
	at      time.Time
}

// closedEvent is the AgentWaitClosed of an agent's wait; label and reason only
// for a BROKEN close.
func (s *Service) closedEvent(agentID, waitID uuid.UUID, state string, matched *string, label, reason *string) pending {
	at := s.now()
	return pending{agentID: agentID, name: NameAgentWaitClosed, at: at, build: func(a agentIDs) any {
		return agentWaitClosed{rowTwins: a.rowTwins, AgentID: a.agentID, WorkID: a.workID, WorkspaceID: a.workspaceID,
			RepositoryID: a.repositoryID, ProjectID: a.projectID, WaitID: waitID.String(), State: state,
			MatchedEventID: matched, Label: label, Reason: reason}
	}}
}

// changed says that the subject state of the agent's wait moved: the open pages are told, and no event.
func changed(w store.AgentWait) *pending { return &pending{agentID: deref2(w.AgentID)} }

func deref2(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// deskClosedEvent is the DeskWaitClosed a closed desk wait's row records.
func deskClosedEvent(w store.AgentWait) eventstream.Event {
	closedAt := time.Time{}
	if w.ClosedAt != nil {
		closedAt = *w.ClosedAt
	}
	kind, ref, qid := w.SubjectKind, w.SubjectRef, w.SubjectQualifiedID
	if deref(kind) == apigen.WaitSubjectKindOther.String() {
		sel, _ := storedSelection(w.Selection)
		if request := StepWaitRequest(sel); request != "" {
			kind, ref, qid = ptr(apigen.WaitSubjectKindReleaseRequest.String()), &request, &request
		}
	}
	return eventstream.Event{ID: w.ClosedEventID.String(), Name: NameDeskWaitClosed, OccurredAt: closedAt,
		Payload: deskWaitClosed{WaitID: w.ID.String(), ProjectID: deref(w.ProjectSlug), Label: w.Label,
			State: w.State, EventName: w.EventName, MatchedEventID: w.MatchedEventID, Turn: w.ClosedTurn,
			ClosedAt: javaInstant(closedAt), SubjectKind: kind, SubjectRef: ref, SubjectQualifiedID: qid}}
}

// withTwins fills an event's readable twins, as Java EventTwins does on
// every publish: the project id becomes its slug, which stands in projectSlug
// too (qits-4935), and an agent event gains repoName and workQualifiedId. A lookup that fails costs the twin, never the
// event.
func (s *Service) withTwins(ctx context.Context, e eventstream.Event) eventstream.Event {
	// project is the slug in projectId's place, the id itself when the slug is not known, and the slug.
	project := func(id string) (string, string) {
		if s.Twins != nil && id != "" {
			if v := s.Twins.ProjectSlug(ctx, id); v != "" {
				id = v
			}
		}
		if workids.IsUUID(id) {
			return id, ""
		}
		return id, id
	}
	qualified := func(workID string) string {
		if s.Twins == nil || workID == "" {
			return ""
		}
		return s.Twins.WorkQualifiedID(ctx, workID)
	}
	switch p := e.Payload.(type) {
	case agentWaitClosed:
		p.ProjectID, p.ProjectSlug = project(p.ProjectID)
		p.RepoName, p.WorkQualifiedID = s.repoName(ctx, cmp.Or(p.repository, p.RepositoryID)), qualified(cmp.Or(p.item, p.WorkID))
		e.Payload = p
	case deskWaitClosed:
		p.ProjectID, p.ProjectSlug = project(p.ProjectID)
		e.Payload = p
	}
	return e
}

// publish hands e to the bus; it reports whether the bus took it (delivered,
// or held by its outbox).
func (s *Service) publish(ctx context.Context, e eventstream.Event) bool {
	if s.Bus == nil {
		return false
	}
	e = s.withTwins(ctx, e)
	if _, err := s.Bus.Publish(context.WithoutCancel(ctx), e); err != nil {
		s.log().Warn("a wait event was not announced", "event", e.Name, "id", e.ID, "error", err)
		return false
	}
	return true
}

// announceAll tells the open pages of the agents and publishes each pending's
// event, if it has one, with the agent's ids as they are read after the write
// committed; then it evaluates those agents' attention again.
func (s *Service) announceAll(ctx context.Context, ps []pending) {
	if len(ps) == 0 {
		return
	}
	for _, p := range ps {
		s.Feed.AgentsChanged(p.agentID.String())
	}
	defer func() {
		if s.Agents != nil {
			ids := make([]uuid.UUID, 0, len(ps))
			for _, p := range ps {
				ids = append(ids, p.agentID)
			}
			s.Agents.Reevaluate(ctx, ids)
		}
	}()
	if s.Bus == nil {
		return
	}
	rows := map[uuid.UUID]*agentIDs{}
	for _, p := range ps {
		if _, done := rows[p.agentID]; done || p.build == nil {
			continue
		}
		a, err := s.q.GetAgent(ctx, p.agentID)
		if err != nil {
			if !isNoRows(err) {
				s.log().Warn("wait announcements not made: the agent could not be read", "agent", p.agentID, "error", err)
			}
			rows[p.agentID] = nil
			continue
		}
		ids := &agentIDs{agentID: a.ID.String(), workID: deref(a.WorkID), repositoryID: deref(a.RepositoryID),
			projectID: s.projectOf(ctx, a.Repository().Key()), rowTwins: twinsOf(a)}
		if a.WorkspaceID != nil {
			ids.workspaceID = ptr(itoa(*a.WorkspaceID))
		}
		rows[p.agentID] = ids
	}
	for _, p := range ps {
		if ids := rows[p.agentID]; ids != nil && p.build != nil {
			s.publish(ctx, eventstream.Event{Name: p.name, OccurredAt: p.at, Payload: p.build(*ids)})
		}
	}
}
