package transcripthost

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// ErrNoAgent and ErrNoWorkspace are an agent or a workspace row that does not exist.
var (
	ErrNoAgent     = errors.New("transcripthost: no such agent")
	ErrNoWorkspace = errors.New("transcripthost: no such workspace")
)

// Reads are the sessions the session APIs answer (AgentTranscripts, ArchivedAgentTranscripts):
// what an agent's daemon shipped into the store, and nothing else. A removed agent's sessions
// still answer, and so do a resolved workspace's: the store outlives both.
type Reads struct {
	Queries *store.Queries
	Store   *Store
}

// AgentSessions are the agent's sessions, oldest first. ErrNoAgent when there is no such agent.
func (r Reads) AgentSessions(ctx context.Context, agentID uuid.UUID) ([]Session, error) {
	a, err := r.AgentArchive(ctx, agentID)
	if err != nil {
		return nil, err
	}
	return a.Sessions(), nil
}

// AgentArchive is the agent's directory of the store. ErrNoAgent when there is no such agent.
func (r Reads) AgentArchive(ctx context.Context, agentID uuid.UUID) (Archive, error) {
	if _, err := r.Queries.GetAgent(ctx, agentID); errors.Is(err, pgx.ErrNoRows) {
		return Archive{}, ErrNoAgent
	} else if err != nil {
		return Archive{}, err
	}
	return r.archive(agentID)
}

// WorkspaceSessions are the sessions of the workspace's agents, agent by agent in the order they
// were created. ErrNoWorkspace when there is no such row, of any status.
func (r Reads) WorkspaceSessions(ctx context.Context, rowID int64) ([]Session, error) {
	agents, err := r.agentsOf(ctx, rowID)
	if err != nil {
		return nil, err
	}
	sessions := []Session{}
	for _, a := range agents {
		archive, err := r.archive(a.ID)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, archive.Sessions()...)
	}
	return sessions, nil
}

// WorkspaceArchive is the directory of the workspace's agent that holds the session.
// ErrNoWorkspace when there is no such row; ErrNoSession when no agent of it holds the session.
func (r Reads) WorkspaceArchive(ctx context.Context, rowID int64, sessionID string) (Archive, error) {
	agents, err := r.agentsOf(ctx, rowID)
	if err != nil {
		return Archive{}, err
	}
	for _, a := range agents {
		archive, err := r.archive(a.ID)
		if err != nil {
			return Archive{}, err
		}
		if archive.Holds(sessionID) {
			return archive, nil
		}
	}
	return Archive{}, ErrNoSession
}

func (r Reads) agentsOf(ctx context.Context, rowID int64) ([]store.AgentWorktree, error) {
	if _, err := r.Queries.GetWorkspace(ctx, rowID); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoWorkspace
	} else if err != nil {
		return nil, err
	}
	return r.Queries.ListAgentsByWorkspace(ctx, rowID)
}

func (r Reads) archive(agentID uuid.UUID) (Archive, error) {
	dir, err := r.Store.AgentDir(agentID)
	if err != nil {
		return Archive{}, err
	}
	return ArchiveOf(dir), nil
}
