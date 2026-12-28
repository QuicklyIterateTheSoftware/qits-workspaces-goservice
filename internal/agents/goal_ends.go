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
// unmet, so an agent that only waits would be kept going. As soon as an item of the active goal can no longer go on,
// the goal is cleared. The items that can go on get another one, by the rule for any goal.
//
// The daemon does it, and sees to it that no goal of a person's is cleared. An older daemon cannot, and Antigravity
// has no such command: its agent cancels the goal itself. There the goal only counts as ended here.

// activeGoal is agent_goal.active.
type activeGoal struct {
	Text  string `json:"text"`
	Items string `json:"items"` // as agent_goal.sent
}

// goalLook is what the agent's goal was looked at with last. With the same it is not looked at again before until.
type goalLook struct {
	with  string
	until time.Time
}

// endGoals clears the active goals of which an item cannot go on.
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
			!s.daemonLive(*a.WorkspaceID) || !s.readsIdle(a) || s.dialogOpen(a) || waitsForQuota(a) {
			continue
		}
		s.warn("goals", s.endGoal(ctx, a, g))
	}
}

func (s *Service) endGoal(ctx context.Context, a store.AgentWorktree, g store.AgentGoal) error {
	waits, err := s.q.ListItemsAgentWaitsOn(ctx, store.ListItemsAgentWaitsOnParams{AgentID: a.ID, Subject: a.CommissionedTokenSubject})
	if err != nil {
		return err
	}
	// The items are read at each end of a turn, after an event about one, which moves due_at, and now and then, since
	// no event tells of a new need or tag.
	now := s.now()
	slices.Sort(waits)
	with := deref(g.Active) + "\n" + strings.Join(waits, ",")
	with += "\n" + s.activity.idleAt(a).String()
	if g.DueAt != nil {
		with += "\n" + g.DueAt.String()
	}
	s.mu.Lock()
	last := s.goalLooks[a.ID]
	s.mu.Unlock()
	if last.with == with && now.Before(last.until) {
		return nil
	}
	looked := func(until time.Time) {
		s.mu.Lock()
		s.goalLooks[a.ID] = goalLook{with, until}
		s.mu.Unlock()
	}
	var active activeGoal
	_ = json.Unmarshal([]byte(deref(g.Active)), &active)
	why, err := s.goalWaitsFor(ctx, a, active, waits)
	if err != nil {
		looked(now.Add(goalRetry))
		return err
	}
	if why == "" {
		looked(now.Add(goalLookAgain))
		return nil
	}
	state, ended := s.clearGoalOn(ctx, *a.WorkspaceID, a.ID, active.Text)
	if !ended {
		looked(now.Add(goalEndRetry))
		return nil
	}
	// What was said of unmet needs was no goal, and stays said.
	told := toldOf(g.Told)
	for id, target := range told {
		if target != toldNeeds {
			delete(told, id)
		}
	}
	n, err := s.q.EndAgentGoal(ctx, store.EndAgentGoalParams{AgentID: a.ID, Active: g.Active, Was: g.Told, Told: toldText(told),
		At: now.Truncate(time.Microsecond)})
	if err == nil && n > 0 {
		s.log().Info("an agent's goal has ended, since an item of it cannot go on", "agent", a.ID, "name", deref(a.AgentName),
			"items", active.Items, "item", why, "state", state)
	}
	return err
}

// goalWaitsFor is an item of the goal that has not reached its target and cannot go on now, or that the agent has
// given back; "" when there is none.
func (s *Service) goalWaitsFor(ctx context.Context, a store.AgentWorktree, goal activeGoal, waits []string) (string, error) {
	held, err := s.heldBy(ctx, a)
	if err != nil {
		return "", err
	}
	for _, named := range strings.Split(goal.Items, ", ") {
		id, target, ok := strings.Cut(named, " ")
		if !ok {
			continue
		}
		i := slices.IndexFunc(held, func(w WorkItem) bool { return w.QualifiedID == id })
		if i < 0 {
			w, found, err := s.Projects.WorkItem(ctx, id)
			if err != nil {
				return "", err
			}
			if !found || !reached(w, target) {
				return id, nil
			}
			continue
		}
		if w := held[i]; !reached(w, target) && (keptBack(w) || waitedFor(waits, id) || unmetNeeds(w.Needs) != "") {
			return id, nil
		}
	}
	return "", nil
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
