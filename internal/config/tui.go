package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultTUIMaxSessions caps concurrent browser TUI sessions (qits-6045) so
// spawned `qits agents open --web` processes (~15-25 MiB RSS each) stay
// bounded within the service's memory ceiling alongside git mirror fetches.
const (
	DefaultTUIMaxSessions   = 12
	DefaultTUIShutdownGrace = 2 * time.Second
)

// TUI configures WS /workspaces/agent/{agentId}/tui (qits-6045).
type TUI struct {
	// Binary is the path to the qits CLI (QITS_WORKSPACES_TUI_BINARY).
	// Empty resolves /usr/local/bin/qits, then qits on PATH.
	Binary string
	// MaxSessions is the maximum concurrent web TUI sessions
	// (QITS_WORKSPACES_TUI_MAX_SESSIONS, default 12).
	MaxSessions int
	// ShutdownGrace is how long a disconnecting web TUI waits after SIGTERM
	// before escalating to SIGKILL (QITS_WORKSPACES_TUI_SHUTDOWN_GRACE, default 2s).
	ShutdownGrace time.Duration
}

func loadTUI() (TUI, error) {
	t := TUI{
		Binary:      get("QITS_WORKSPACES_TUI_BINARY", ""),
		MaxSessions: DefaultTUIMaxSessions,
	}
	if raw := strings.TrimSpace(os.Getenv("QITS_WORKSPACES_TUI_MAX_SESSIONS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return TUI{}, fmt.Errorf("QITS_WORKSPACES_TUI_MAX_SESSIONS: %q is not a positive integer", raw)
		}
		t.MaxSessions = n
	}
	var err error
	if t.ShutdownGrace, err = duration("QITS_WORKSPACES_TUI_SHUTDOWN_GRACE", DefaultTUIShutdownGrace); err != nil {
		return TUI{}, err
	}
	return t, nil
}
