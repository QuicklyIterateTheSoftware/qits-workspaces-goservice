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
	return a.Sessions(ctx)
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

// WorkspaceAgents are the workspace row, of any status, and its agents in the order they were
// created. ErrNoWorkspace when there is no such row. The caller picks whose sessions it serves.
func (r Reads) WorkspaceAgents(ctx context.Context, rowID int64) (store.Workspace, []store.AgentWorktree, error) {
	w, err := r.Queries.GetWorkspace(ctx, rowID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Workspace{}, nil, ErrNoWorkspace
	}
	if err != nil {
		return store.Workspace{}, nil, err
	}
	agents, err := r.Queries.ListAgentsByWorkspace(ctx, rowID)
	return w, agents, err
}

// SessionsOf are the sessions of the agents, agent by agent.
func (r Reads) SessionsOf(ctx context.Context, agents []store.AgentWorktree) ([]Session, error) {
	sessions, left := []Session{}, int64(countMost)
	for _, a := range agents {
		archive, err := r.archive(a.ID)
		if err != nil {
			return nil, err
		}
		of, err := archive.sessions(ctx, &left)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, of...)
	}
	return sessions, nil
}

// ArchiveHolding is the directory of the one of the agents that holds the session. ErrNoSession
// when none does.
func (r Reads) ArchiveHolding(agents []store.AgentWorktree, sessionID string) (Archive, error) {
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

func (r Reads) archive(agentID uuid.UUID) (Archive, error) {
	dir, err := r.Store.AgentDir(agentID)
	if err != nil {
		return Archive{}, err
	}
	return ArchiveOf(dir), nil
}
