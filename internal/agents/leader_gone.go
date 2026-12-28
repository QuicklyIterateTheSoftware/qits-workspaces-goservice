package agents

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An ad-hoc agent ends with its leader (qits-5568). Only its leader can remove
// it, so when qits-idp deletes that person, this service does. Their machine is
// not asked for anything but to stop the harness: the files on it stay.

// DeletedLeadersID is the consumer id of the listener for deleted leaders.
const DeletedLeadersID = "qits-workspaces-goservice.DeletedLeaders"

// NameUserDeleted is qits-idp's event for a person who was deleted.
const NameUserDeleted = "UserDeleted"

const detailLeaderGone = "its leader was deleted"

func leaderGone() error {
	return conflict(CodeAdhocLeaderGone, "The person who leads this agent was deleted, so it gets no token.")
}

// personOf is the qits-idp user that agent a works for: an ad-hoc agent's
// leader, "" for every other agent. A leader that is no user id is named to
// nobody: qits-idp would refuse the token for it.
func (s *Service) personOf(ctx context.Context, a store.AgentWorktree) (string, error) {
	if !isAdhoc(a) || a.WorkspaceID == nil {
		return "", nil
	}
	w, err := s.workspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil {
		return "", err
	}
	id, ok := userID(deref(w.Leader))
	if !ok {
		s.log().Info("an ad-hoc agent's token names no person: its leader is no user id", "agent", a.ID, "workspace", w.ID)
		return "", nil
	}
	return id, nil
}

// userID is ref as qits-idp writes the id of a user; false for anything else.
func userID(ref string) (string, bool) {
	id, err := uuid.Parse(ref)
	if err != nil || id == uuid.Nil {
		return "", false
	}
	return id.String(), true
}

// leaderListener ends the agents of deleted people. It replays the log once:
// people were deleted before it listened, and their agents live on.
func (s *Service) leaderListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID:      DeletedLeadersID,
		Names:           []string{NameUserDeleted},
		ReplayFromEpoch: true,
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			return s.onUserDeleted(ctx, f)
		},
	}
}

func (s *Service) onUserDeleted(ctx context.Context, f eventstream.Frame) error {
	var e struct {
		UserID string `json:"userId"`
	}
	err := f.Decode(&e)
	person, ok := userID(e.UserID)
	if err != nil || !ok {
		// It names nobody, and would not the next time either.
		s.log().Warn("a UserDeleted names no user; no agent ends", "event", f.ID, "error", err)
		return nil
	}
	ended, err := s.endAgentsOf(ctx, person)
	if err != nil {
		return err
	}
	s.log().Info("a person was deleted; the ad-hoc agents they led ended", "user", person, "agents", ended)
	return nil
}

// endAgentsOf removes the live ad-hoc agents that leader leads, and the
// workspaces left without an agent. It fails while one of the agents is left,
// so that the event comes again.
func (s *Service) endAgentsOf(ctx context.Context, leader string) (ended int, err error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	rows, err := s.q.ListLiveAdhocAgentsByLeader(ctx, leader)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	workspaces := map[int64]bool{}
	for _, a := range rows {
		workspaces[*a.WorkspaceID] = true
		if _, err := s.stopWhen(ctx, a.ID, provisionFailedBy, nil); err != nil {
			s.warn("end a deleted person's agent", err)
			continue
		}
		s.markRemoved(ctx, a.ID, RemovedDiscarded, false, detailLeaderGone, provisionFailedBy)
	}
	for id := range workspaces { // the sweep makes good what fails here
		s.warn("end a deleted person's workspace", s.removeWhenEmpty(ctx, id))
	}
	s.Kick()
	left, err := s.q.ListLiveAdhocAgentsByLeader(ctx, leader)
	if err == nil && len(left) > 0 {
		err = fmt.Errorf("%d of %d ad-hoc agents of the deleted person %s could not be ended", len(left), len(rows), leader)
	}
	return len(rows) - len(left), err
}

// removeWhenEmpty removes an ad-hoc workspace that no live agent is in.
func (s *Service) removeWhenEmpty(ctx context.Context, rowID int64) error {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil || len(live) > 0 {
		return err
	}
	w, err := s.activeWorkspace(ctx, rowID)
	if err != nil || w == nil {
		return err
	}
	return s.removeAdhocWorkspace(ctx, *w, false)
}
