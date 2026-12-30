package agents

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The end of a goal that cannot be met now (qits-5771). Claude Code does not let an agent stop while its goal is
// unmet, so an agent that only waits would be kept going. Once all that is left of its items is paused (goals.go), the
// goal is cleared, and so never shown as reached by waiting. While another item can go on, it stays.
//
// The daemon does it, and sees to it that no goal of a person's is cleared. An older daemon cannot, and Antigravity
// has no such command: its agent cancels the goal itself. There the goal only counts as ended here.

// activeGoal is agent_goal.active.
type activeGoal struct {
	Text string `json:"text"`
}

// goalLook is what the agent's goal was looked at with last. With the same it is not looked at again before until.
type goalLook struct {
	with  string
	until time.Time
}

// endGoals clears the active goals of agents that hold nothing but paused items.
func (s *Service) endGoals(ctx context.Context) {
	if !s.Settings.Goals {
		return
	}
	active, err := s.q.ListActiveAgentGoals(ctx)
	if err != nil {
		s.warn("goals", err)
		return
	}
	for _, g := range active {
		a, found, err := s.getAgent(ctx, g.AgentID)
		if err != nil {
			s.warn("goals", err)
			continue
		}
		// A turn has ended. Background work may go on: the goal would keep the agent going after it.
		if !found || !getsGoals(a) || a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil || !s.isStarted(a.ID) ||
			!s.daemonLive(*a.WorkspaceID) || !s.readsIdle(a) || s.dialogOpen(a) || waitsForQuota(a) || s.restsAfterError(a) {
			continue
		}
		s.warn("goals", s.endGoal(ctx, a, g))
	}
}

func (s *Service) endGoal(ctx context.Context, a store.AgentWorktree, g store.AgentGoal) error {
	closing, err := s.isClosing(ctx, a)
	if err != nil {
		return err
	}
	now := s.now()
	looked := func(until time.Time) {
		s.mu.Lock()
		s.goalLooks[a.ID] = goalLook{with: deref(g.Active), until: until}
		s.mu.Unlock()
	}
	var active activeGoal
	_ = json.Unmarshal([]byte(deref(g.Active)), &active)
	if closing {
		with := "closing\n" + deref(g.Active)
		s.mu.Lock()
		last := s.goalLooks[a.ID]
		s.mu.Unlock()
		if last.with == with && now.Before(last.until) {
			return nil
		}
		state, ended := s.clearGoalOn(ctx, *a.WorkspaceID, a.ID, active.Text)
		if !ended {
			s.mu.Lock()
			s.goalLooks[a.ID] = goalLook{with: with, until: now.Add(goalEndRetry)}
			s.mu.Unlock()
			return nil
		}
		n, err := s.q.EndAgentGoal(ctx, store.EndAgentGoalParams{AgentID: a.ID, Active: g.Active})
		if err == nil && n > 0 {
			s.log().Info("an agent's goal has ended, since it is closing", "agent", a.ID, "name", deref(a.AgentName), "state", state)
		}
		return err
	}
	waits, err := s.pausingWaits(ctx, a)
	if err != nil {
		return err
	}
	// The items are read at each end of a turn, after a wait began or ended, and now and then, since a block, a need
	// or a tag may come at any time.
	slices.Sort(waits)
	with := deref(g.Active) + "\n" + strings.Join(waits, ",") + "\n" + s.activity.idleAt(a).String()
	s.mu.Lock()
	last := s.goalLooks[a.ID]
	s.mu.Unlock()
	if last.with == with && now.Before(last.until) {
		return nil
	}
	looked = func(until time.Time) {
		s.mu.Lock()
		s.goalLooks[a.ID] = goalLook{with, until}
		s.mu.Unlock()
	}
	held, err := s.heldBy(ctx, a)
	if err != nil {
		looked(now.Add(goalRetry))
		return err
	}
	o := outlookOf(held, waits)
	if len(o.goOn) > 0 || len(o.paused) == 0 {
		looked(now.Add(goalLookAgain))
		return nil
	}
	state, ended := s.clearGoalOn(ctx, *a.WorkspaceID, a.ID, active.Text)
	if !ended {
		looked(now.Add(goalEndRetry))
		return nil
	}
	n, err := s.q.EndAgentGoal(ctx, store.EndAgentGoalParams{AgentID: a.ID, Active: g.Active})
	if err == nil && n > 0 {
		s.log().Info("an agent's goal has ended, since all that is left of its items is paused", "agent", a.ID, "name", deref(a.AgentName),
			"paused", strings.Join(o.paused, ", "), "state", state)
	}
	return err
}

// isClosing reports whether the agent is ending (worker), resolving removal, or transitioning (qits-5987).
func (s *Service) isClosing(ctx context.Context, a store.AgentWorktree) (bool, error) {
	return s.isClosingTx(ctx, s.q, a)
}

func (s *Service) isClosingTx(ctx context.Context, q *store.Queries, a store.AgentWorktree) (bool, error) {
	if removalGoesOn(a) {
		return true, nil
	}
	if isAdhoc(a) {
		if going, err := transitionGoesOnTx(ctx, q, a.ID); err != nil || going {
			return going, err
		}
	}
	if isWorker(a) {
		w, err := q.GetWorker(ctx, a.ID)
		if isNoRows(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return w.EndingAt != nil && w.EndedAt == nil, nil
	}
	return false, nil
}

// clearGoalOn has the daemon clear the goal text. ended: it did, or there is nothing that it can clear.
func (s *Service) clearGoalOn(ctx context.Context, rowID int64, id uuid.UUID, text string) (state string, ended bool) {
	a, err := s.call(ctx, rowID, http.MethodPost, daemonhost.AgentPath(id, daemonhost.VerbClearGoal), nil, map[string]string{"text": text})
	switch {
	case err != nil || a == nil || daemonhost.UnknownAgent(a):
		return "", false
	case a.Status == http.StatusNotFound || a.Status == http.StatusMethodNotAllowed:
		return "DAEMON_TOO_OLD", true
	case a.Status < 200 || a.Status > 299:
		return "", false
	}
	var out struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(a.Body, &out)
	return out.State, out.State == "CLEARED" || out.State == "NOT_ACTIVE" || out.State == "UNSUPPORTED"
}
