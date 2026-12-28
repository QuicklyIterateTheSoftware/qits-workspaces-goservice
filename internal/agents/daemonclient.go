package agents

import (
	"cmp"
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

// DaemonClient makes the agent machinery's calls into a workspace daemon exactly as the service
// makes them (daemon.go): the paths, the bodies and how the answers are read. The consumer pact
// with qits-workspace-daemon (internal/contracts) drives it, as Java's pact drives
// DaemonAgentClient.
type DaemonClient struct{ s *Service }

// NewDaemonClient calls through d.
func NewDaemonClient(d Daemon) DaemonClient { return DaemonClient{&Service{Daemon: d}} }

// StartOnce sends one start, as the service sends it, and answers the daemon's status: no
// restore after a lost session (Java DaemonAgentClient.startAnswer).
func (c DaemonClient) StartOnce(ctx context.Context, rowID int64, req StartRequest) (int, error) {
	req.Surface, req.Mode = startSurface, startMode
	a, err := c.s.call(ctx, rowID, http.MethodPost, daemonhost.AgentWorktrees, nil, req)
	if err != nil {
		return 0, err
	}
	return a.Status, nil
}

// Start starts the agent's harness: the outcome and, when refused, why.
func (c DaemonClient) Start(ctx context.Context, rowID int64, req StartRequest) (daemonhost.Outcome, string) {
	req.Surface, req.Mode = cmp.Or(req.Surface, startSurface), startMode
	st := c.s.startOnDaemon(ctx, rowID, req)
	return st.outcome, st.detail
}

// Turn says text to the agent's harness.
func (c DaemonClient) Turn(ctx context.Context, rowID int64, id uuid.UUID, text string) daemonhost.Outcome {
	return c.s.turn(ctx, rowID, id, text)
}

// Say says text to the agent's harness as the message id, or asks what became of it: the state, ""
// from a daemon that knows no ids, and when the session took it.
func (c DaemonClient) Say(ctx context.Context, rowID int64, agentID, id uuid.UUID, text string) (daemonhost.Outcome, string, time.Time) {
	t := c.s.tell(ctx, rowID, agentID, id, text, false)
	return t.outcome, t.state, t.takenAt
}

// Yield stops the agent's harness and keeps its worktree.
func (c DaemonClient) Yield(ctx context.Context, rowID int64, id uuid.UUID) daemonhost.Outcome {
	return c.s.yieldOn(ctx, rowID, id)
}

// YieldIdle stops the agent's harness if it is at rest in the session: "" when it was stopped or none runs, else
// why it was not. unknown: the daemon does not know the agent.
func (c DaemonClient) YieldIdle(ctx context.Context, rowID int64, id uuid.UUID, session string) (why string, unknown bool) {
	w, unknown := c.s.yieldIdleOn(ctx, rowID, id, session)
	return w.String(), unknown
}

// Entity tells the harness its item's facts.
func (c DaemonClient) Entity(ctx context.Context, rowID int64, id uuid.UUID, title, status *string, blocked bool) daemonhost.Outcome {
	return c.s.entity(ctx, rowID, id, title, status, blocked, nil)
}

// SessionName sets what the session of an ad-hoc agent or a worker is called.
func (c DaemonClient) SessionName(ctx context.Context, rowID int64, id uuid.UUID, name string) daemonhost.Outcome {
	return daemonhost.OutcomeOf(c.s.sessionNameOn(ctx, rowID, id, name))
}

// ClearGoal ends the goal text that the platform gave the agent: the daemon's word for what became of it, and whether
// it has ended.
func (c DaemonClient) ClearGoal(ctx context.Context, rowID int64, id uuid.UUID, text string) (state string, ended bool) {
	return c.s.clearGoalOn(ctx, rowID, id, text)
}

// Interrupt sends ESC to the agent's harness.
func (c DaemonClient) Interrupt(ctx context.Context, rowID int64, id uuid.UUID) (daemonhost.Outcome, string) {
	return c.s.interruptOn(ctx, rowID, id)
}

// Remove removes the agent's worktrees; force removes them with unpushed work.
func (c DaemonClient) Remove(ctx context.Context, rowID int64, id uuid.UUID, force bool) daemonhost.Outcome {
	return c.s.removeOn(ctx, rowID, id, force, nil)
}

// CleanupCheck asks the daemon about the agent's worktrees: whether it answered a check, whether
// it does not know the agent, and whether the check says clean and busy. whole is as for checkCleanup.
func (c DaemonClient) CleanupCheck(ctx context.Context, rowID int64, id uuid.UUID, whole *bool) (found, unknownAgent, clean, busy bool) {
	a := c.s.checkCleanup(ctx, rowID, id, whole)
	return a.found, a.unknownAgent, a.check.clean, a.check.busy
}

// Harness asks whether the agent's harness runs, and as which command and session.
func (c DaemonClient) Harness(ctx context.Context, rowID int64, id uuid.UUID) (running bool, commandID, sessionID *string, o daemonhost.Outcome) {
	h, o := c.s.harnessOn(ctx, rowID, id)
	return h.Running, h.CommandID, h.SessionID, o
}
