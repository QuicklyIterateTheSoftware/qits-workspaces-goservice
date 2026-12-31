package agents

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The session name of an ad-hoc agent (qits-5063, qits-6107) or a worker (qits-5619): what its session is
// called says how much of its assigned work is done, followed by its display name (<done>/<all> <name>, or
// <name> alone without items).
//
// An event only marks the agent. The scheduler pass reads the work from qits-projects, keeps the name
// on the row and tells the agent's daemon, which keeps nothing over its own restart: again on every
// connection. No failure reaches an event or a start. The standing reconcile marks every one of them,
// so it makes good a failed read or a missed event.

const (
	// sessionNameWait bounds each network call for a name: a pass has other agents to see to.
	sessionNameWait = 10 * time.Second
)

// toldName is the name a daemon was told, and on which connection.
type toldName struct {
	name      string
	connected time.Time
}

// doneWork: the statuses that count as done in a session name. A claim is still open at VERIFIED.
func doneWork(status string) bool {
	return isClosedClaimStatus(status) || strings.EqualFold(strings.TrimSpace(status), "VERIFIED")
}

// namedForWork: the agent's session name says how much of its work is done (ListAgentsNamedForWork).
func namedForWork(a store.AgentWorktree) bool { return isAdhoc(a) || isWorker(a) }

// counted is name behind how many of items are done, <done>/<all>, so that the agents can be compared at a
// glance; name alone without items. Both ad-hoc agents and workers are named so, also with one item left.
func counted(items []WorkItem, name string) string {
	if len(items) == 0 {
		return name
	}
	done := 0
	for _, i := range items {
		if doneWork(i.Status) {
			done++
		}
	}
	return fmt.Sprintf("%d/%d %s", done, len(items), name)
}

// counterOf is the counter a session name begins with; the names from before qits-5785 have none there.
var counterOf = regexp.MustCompile(`^\d+/\d+ `)

// sessionNameDue has the next pass work out the agent's session name.
func (s *Service) sessionNameDue(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nameDue[id] = true
}

// namesAfterTransition marks the agents named for their work that hold the item or held it.
func (s *Service) namesAfterTransition(ctx context.Context, item workids.Ref) {
	ids, err := s.q.ListAgentIDsNamedForClaimedEntity(ctx,
		store.ListAgentIDsNamedForClaimedEntityParams{QualifiedID: item.QualifiedID, EntityID: item.WorkID})
	if err != nil {
		s.warn("session name", err)
		return
	}
	for _, id := range ids {
		s.sessionNameDue(id)
	}
	if len(ids) > 0 {
		s.Kick()
	}
}

// nameSessions works out the names that are due and tells the daemons those they do not have.
func (s *Service) nameSessions(ctx context.Context) {
	rows, err := s.q.ListAgentsNamedForWork(ctx)
	if err != nil {
		s.warn("session name", err)
		return
	}
	for _, a := range rows {
		if s.untold(a) {
			continue // a daemon types a new name; it stays due
		}
		s.mu.Lock()
		due := s.nameDue[a.ID]
		s.mu.Unlock()
		name := a.SessionName
		if due {
			name = s.workOutSessionName(ctx, a)
		}
		if name != nil && a.RunState == apigen.AgentRunStateRunning.String() && a.WorkspaceID != nil && s.isStarted(a.ID) && s.daemonLive(*a.WorkspaceID) {
			s.tellSessionName(ctx, *a.WorkspaceID, a.ID, *name)
		}
	}
}

// workOutSessionName reads the agent's work and keeps the name it gives. When that fails it is the last
// name, nil when there is none. Only a pass calls it.
func (s *Service) workOutSessionName(ctx context.Context, a store.AgentWorktree) *string {
	s.mu.Lock()
	delete(s.nameDue, a.ID)
	s.mu.Unlock()
	if s.Projects == nil {
		return a.SessionName
	}
	agent := displayName(a)
	call, cancel := context.WithTimeout(ctx, sessionNameWait)
	defer cancel()
	work, err := s.heldBy(call, a)
	if err != nil {
		s.log().Warn("could not read an agent's work for its session name; the reconcile will", "agent", a.ID, "error", err)
		return a.SessionName
	}
	var held []WorkItem
	for _, w := range work {
		if w.holder().isAgent(a.ID) {
			held = append(held, w)
		}
	}
	name := counted(held, agent)
	if a.SessionName == nil || *a.SessionName != name {
		s.warn("session name", s.q.SetAgentSessionName(ctx, store.SetAgentSessionNameParams{ID: a.ID, SessionName: name}))
	}
	return &name
}

// tellSessionName tells the daemon the name, unless it was told it on this connection. One that did not
// answer is asked again in the next pass. A refusal is an answer, and so is the 404 of a daemon from
// before the call.
func (s *Service) tellSessionName(ctx context.Context, rowID int64, id uuid.UUID, name string) {
	now := toldName{name, s.daemonSeen(rowID).connectedAt}
	s.mu.Lock()
	told, ok := s.nameTold[id]
	s.mu.Unlock()
	if ok && told.name == name && told.connected.Equal(now.connected) {
		return
	}
	call, cancel := context.WithTimeout(ctx, sessionNameWait)
	defer cancel()
	a, err := s.sessionNameOn(call, rowID, id, name)
	var unread *daemonhost.Unread
	switch {
	case errors.As(err, &unread) && unread.Status < 500:
	case err != nil || a == nil || a.Status >= 500:
		s.log().Debug("a daemon took no session name; the next pass tells it again", "workspace", rowID, "agent", id, "error", err)
		return
	case a.Status >= 300:
		s.log().Info("a daemon does not set the session name", "workspace", rowID, "agent", id, "status", a.Status, "message", cut(messageOf(a.Body), 200))
	}
	s.mu.Lock()
	s.nameTold[id] = now
	s.mu.Unlock()
}

func (s *Service) sessionNameOn(ctx context.Context, rowID int64, id uuid.UUID, name string) (*daemonhost.Answer, error) {
	return s.call(ctx, rowID, http.MethodPost, daemonhost.AgentPath(id, daemonhost.VerbSessionName), nil, map[string]string{"name": name})
}
