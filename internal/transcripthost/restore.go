package transcripthost

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

// RestoreChunkBytes is the most bytes of a file one restore chunk carries (SessionRestore.
// CHUNK_BYTES): one request through the workspace's tunnel, read whole into the daemon's memory.
const RestoreChunkBytes = 1 << 20

// SessionFilesChunk is the body of the daemon's POST agent-worktrees/<agent>/session-files: one
// chunk of one file, in the Java key order.
type SessionFilesChunk struct {
	SessionID string `json:"sessionId"`
	File      string `json:"file"`
	Offset    int64  `json:"offset"`
	Data      string `json:"data"`
	Last      bool   `json:"last"`
}

// Upload sends one chunk to the daemon and answers its HTTP status, or -1 when it did not
// answer.
type Upload func(ctx context.Context, chunk SessionFilesChunk) int

// RestoreResult is how a restore went.
type RestoreResult string

const (
	// Restored: every held file is in place on the daemon.
	Restored RestoreResult = "RESTORED"
	// NoCopy: this service holds no transcript of the session.
	NoCopy RestoreResult = "NO_COPY"
	// RestoreFailed: a read or a chunk failed; the daemon starts a new session.
	RestoreFailed RestoreResult = "FAILED"
)

// RestoreOutcome is what Restore did, and what went wrong when it did not.
type RestoreOutcome struct {
	Result RestoreResult
	Detail string
}

// Holds tells whether the store holds a transcript of the agent's session: what makes an agent
// start "restorable" (qits-2088). A malformed id, or an unreadable store, holds nothing.
func Holds(s *Store, agentID, sessionID string) bool {
	if s == nil || sessionID == "" {
		return false
	}
	agent, err := uuid.Parse(agentID)
	if err != nil {
		return false
	}
	files, err := s.Files(agent, sessionID)
	return err == nil && len(files) > 0
}

// Restore puts a session the store holds back on a daemon whose credential volume lost it
// (SessionRestore): every sidechain, then the main file last, chunk by chunk, until one fails.
func Restore(ctx context.Context, s *Store, agentID, sessionID string, upload Upload, chunkBytes int) RestoreOutcome {
	agent, err := uuid.Parse(agentID)
	if err != nil {
		return RestoreOutcome{RestoreFailed, "could not list the held files: " + err.Error()}
	}
	files, err := s.Files(agent, sessionID)
	if err != nil {
		return RestoreOutcome{RestoreFailed, "could not list the held files: " + err.Error()}
	}
	if len(files) == 0 {
		return RestoreOutcome{NoCopy, "no transcript of the session is held"}
	}
	var sent int64
	for _, file := range files {
		var offset int64
		for last := false; !last; {
			chunk, err := s.Read(agent, sessionID, file, offset, chunkBytes)
			if err != nil {
				return RestoreOutcome{RestoreFailed, fmt.Sprintf("could not read %s: %v", file, err)}
			}
			status := upload(ctx, SessionFilesChunk{SessionID: sessionID, File: file, Offset: offset, Data: chunk.Data, Last: chunk.Last})
			if status < 200 || status >= 300 {
				answer := "nothing"
				if status >= 0 {
					answer = strconv.Itoa(status)
				}
				return RestoreOutcome{RestoreFailed, fmt.Sprintf("the daemon answered %s to %s at %d", answer, file, offset)}
			}
			sent += chunk.Next - offset
			offset, last = chunk.Next, chunk.Last
		}
	}
	return RestoreOutcome{Restored, fmt.Sprintf("%d file(s), %d bytes", len(files), sent)}
}

// DaemonUpload is the Upload into the workspace's daemon: POST
// agent-worktrees/<agent>/session-files through its tunnel.
func DaemonUpload(c *daemonhost.Client, workspaceID int64, agent uuid.UUID) Upload {
	return func(ctx context.Context, chunk SessionFilesChunk) int {
		a, err := c.Do(ctx, workspaceID, daemonhost.Request{Method: http.MethodPost,
			Path: daemonhost.AgentPath(agent, daemonhost.VerbSessionFiles), Body: chunk})
		var unread *daemonhost.Unread
		if errors.As(err, &unread) {
			return unread.Status
		}
		if err != nil || a == nil {
			return -1
		}
		return a.Status
	}
}
