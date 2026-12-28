package transcripthost

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Sender sends a frame to a workspace's daemon. *daemonhost.Registry is one.
type Sender interface {
	Send(ctx context.Context, workspaceID int64, m daemonproto.Message) error
}

// queued is the most transcript chunks waiting to be written. A chunk is up to 128 KiB of text.
const queued = 64

// enqueueWait is how long a socket waits for room in the queue before its chunk is dropped. A
// dropped chunk is a gap the next chunk's offset shows, and the resync re-sends it.
const enqueueWait = 5 * time.Second

// Ingest writes a daemon's TranscriptChunk frames into the store and answers a chunk that does
// not start where the store ends with a TranscriptResync (TranscriptIngest). It is a
// daemonhost.Listener; the writes run in Run, one at a time in arrival order, never on the
// socket's goroutine.
//
// Whose transcript it is, is decided here and not by the frame: the frame's agentId when it
// names one, else the agent running its commandId; either way only an agent placed in, or last
// started in, the workspace whose socket the chunk came on. Anything else is dropped and never
// written: a daemon ships only its own agents' sessions.
type Ingest struct {
	Queries *store.Queries
	Store   *Store
	// Usage, when set, counts the usage in what a chunk appended.
	Usage *Recorder
	// Daemons sends the resync.
	Daemons Sender
	Log     *slog.Logger

	jobs chan job
}

type job struct {
	workspaceID int64
	chunk       daemonproto.TranscriptChunk
}

// NewIngest returns an ingest with its queue.
func NewIngest(i Ingest) *Ingest {
	i.jobs = make(chan job, queued)
	return &i
}

// DaemonConnected is nothing to the ingest.
func (i *Ingest) DaemonConnected(daemonhost.Info) {}

// DaemonDisconnected is nothing to the ingest.
func (i *Ingest) DaemonDisconnected(int64) {}

// DaemonFrame queues a transcript chunk.
func (i *Ingest) DaemonFrame(workspaceID int64, m daemonproto.Message) {
	c, ok := m.(daemonproto.TranscriptChunk)
	if !ok {
		return
	}
	select {
	case i.jobs <- job{workspaceID, c}:
		return
	default:
	}
	t := time.NewTimer(enqueueWait)
	defer t.Stop()
	select {
	case i.jobs <- job{workspaceID, c}:
	case <-t.C:
		i.log().Warn("dropped a transcript chunk: the queue is full", "workspace", workspaceID,
			"session", daemonproto.V(c.SessionID), "file", daemonproto.V(c.File))
	}
}

// Run writes the queued chunks until ctx ends.
func (i *Ingest) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-i.jobs:
			i.Accept(ctx, j.workspaceID, j.chunk)
		}
	}
}

// Accept appends a chunk for an agent of the workspace, and sends the daemon a resync when the
// chunk's offset is not the size held. It answers the resync it sent, if any. The daemon relies on that:
// before it sends data, it asks for the size with an empty chunk at an offset no file ends at (qits-5659).
func (i *Ingest) Accept(ctx context.Context, workspaceID int64, c daemonproto.TranscriptChunk) *daemonproto.TranscriptResync {
	agent, ok := i.agentOf(ctx, workspaceID, c)
	if !ok {
		return nil
	}
	session, file := daemonproto.V(c.SessionID), daemonproto.V(c.File)
	// Every platform token in the chunk is masked before it is stored (qits-4720), at the same
	// length: the daemon counts the source's bytes, so the next chunk's offset still matches. A
	// token the daemon cut across two chunks is masked by Append (maskStraddle).
	appended, err := i.Store.Append(agent.ID, session, file, c.Offset, redact.Tokens(c.Data))
	switch {
	case errors.Is(err, ErrAddress):
		i.log().Warn("dropped a transcript chunk", "workspace", workspaceID, "agent", agent.ID, "error", err)
		return nil
	case err != nil:
		i.log().Warn("could not store a transcript chunk", "workspace", workspaceID, "agent", agent.ID,
			"session", session, "file", file, "error", err)
		return nil
	}
	if appended.Appended {
		if strings.Contains(c.Data, "\n") {
			if err := i.Store.countNew(ctx, agent.ID, session, file); err != nil {
				i.log().Warn("could not count the lines of a transcript chunk", "workspace", workspaceID,
					"agent", agent.ID, "session", session, "file", file, "error", err)
			}
		}
		if i.Usage != nil {
			if err := i.Usage.RecordAppended(ctx, agent.ID, session, file, c.Offset, appended.Size); err != nil {
				i.log().Warn("could not count the usage in a transcript chunk", "workspace", workspaceID,
					"agent", agent.ID, "session", session, "file", file, "error", err)
			}
		}
		return nil
	}
	// An empty chunk is a daemon's question for the size held, not a mistake (qits-5659).
	if c.Data != "" {
		i.log().Debug("a transcript chunk does not start where the store ends; resyncing", "workspace", workspaceID,
			"agent", agent.ID, "session", session, "file", file, "offset", c.Offset, "held", appended.Size)
	}
	resync := daemonproto.TranscriptResync{SessionID: c.SessionID, File: c.File, Size: appended.Size}
	if i.Daemons != nil {
		if err := i.Daemons.Send(ctx, workspaceID, resync); err != nil {
			i.log().Debug("could not send a transcript resync", "workspace", workspaceID, "error", err)
		}
	}
	return &resync
}

// agentOf is the chunk's agent when it is one of the workspace's.
func (i *Ingest) agentOf(ctx context.Context, workspaceID int64, c daemonproto.TranscriptChunk) (store.AgentWorktree, bool) {
	named := strings.TrimSpace(daemonproto.V(c.AgentID))
	var (
		agent store.AgentWorktree
		err   error
	)
	if named != "" {
		id, perr := uuid.Parse(named)
		if perr != nil {
			i.log().Warn("dropped a transcript chunk naming no agent id", "workspace", workspaceID, "agent", cut(named))
			return agent, false
		}
		agent, err = i.Queries.GetAgent(ctx, id)
		if err == nil && !belongsTo(agent, workspaceID) {
			err = pgx.ErrNoRows
		}
	} else {
		command := daemonproto.V(c.CommandID)
		if strings.TrimSpace(command) == "" {
			err = pgx.ErrNoRows
		} else {
			agent, err = i.Queries.FindAgentByCommandInWorkspace(ctx,
				store.FindAgentByCommandInWorkspaceParams{CommandID: command, WorkspaceID: workspaceID})
		}
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// A frame naming no agent is normally a command no agent owns (the sign-in terminal).
		// One naming an agent that is not this workspace's is a daemon writing someone else's
		// history, which is worth seeing.
		level := slog.LevelDebug
		if named != "" {
			level = slog.LevelWarn
		}
		i.log().Log(ctx, level, "dropped a transcript chunk: not one of the workspace's agents", "workspace", workspaceID,
			"agent", cut(named), "command", cut(daemonproto.V(c.CommandID)), "session", cut(daemonproto.V(c.SessionID)))
		return agent, false
	case err != nil:
		i.log().Warn("could not read a transcript chunk's agent", "workspace", workspaceID, "error", err)
		return agent, false
	}
	return agent, true
}

func belongsTo(a store.AgentWorktree, workspaceID int64) bool {
	return (a.WorkspaceID != nil && *a.WorkspaceID == workspaceID) ||
		(a.StartedWorkspaceID != nil && *a.StartedWorkspaceID == workspaceID)
}

func (i *Ingest) log() *slog.Logger {
	if i.Log != nil {
		return i.Log
	}
	return slog.Default()
}
