package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The goal (qits-5415): an agent that holds items is told, in one text, which of them wait for their next
// phase, and to start a fresh subagent for each. An event about one of its items makes the goal due. It is
// built only when it can be typed at once: the agent is idle and has heard everything else, since a harness
// knows a command only at the start of a message, and Antigravity joins what waits for the end of a turn.
//
// agent_goal.told keeps the state the agent was told of for each item. A goal goes out only when an item is
// in a state it was not told of, so neither a restart nor a burst or a redelivery of events says one twice.

const (
	// goalRetry is how long a goal waits after the items could not be read.
	goalRetry = 30 * time.Second
	// maxGoal keeps the text below the 4,000 characters that Claude Code takes.
	maxGoal = 3500

	tagReserved       = "RESERVED_FOR_HUMAN"
	tagCondition      = "CONDITION"
	blockAgentWaiting = "AGENT_WAITING"
)

// goalPhases are the phases that wait to be started, by the status they start from. While one runs, the
// item has another status. Only refining has none.
var goalPhases = map[string]string{
	"REPORTED":      "refine",
	"READY_FOR_DEV": "implement",
	"IMPLEMENTED":   "verify, by a subagent that did not implement it",
}

// goalTold is the state of an item that the agent was told of, and when.
type goalTold struct {
	State string    `json:"state"`
	At    time.Time `json:"at"`
}

func toldOf(raw string) map[string]goalTold {
	told := map[string]goalTold{}
	_ = json.Unmarshal([]byte(raw), &told)
	return told
}

// getsGoals: the agents whose work is what they are assigned. A dispatched agent is told its phases by the
// dispatch, and a project's own agents hold no items.
func getsGoals(a store.AgentWorktree) bool {
	return isNamed(a) && a.State == apigen.AgentStateActive.String()
}

// goalDue has the agent's goal built soon. item, when it is one, moved at at: what the agent was told of it
// before counts no more.
func (s *Service) goalDue(ctx context.Context, a store.AgentWorktree, item workids.Ref, at time.Time) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	due := s.now().Add(s.Settings.GoalSettle).Truncate(time.Microsecond)
	return s.tx(ctx, func(q *store.Queries) error {
		raw, err := q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: &due})
		if err != nil {
			return err
		}
		told := toldOf(raw)
		if was, ok := told[item.QualifiedID]; !ok || !was.At.Before(at) {
			return nil
		}
		delete(told, item.QualifiedID)
		return q.SetAgentGoalTold(ctx, store.SetAgentGoalToldParams{AgentID: a.ID, Told: toldText(told)})
	})
}

// goalsDueOn is goalDue for whoever holds the item. at is zero when it did not move.
func (s *Service) goalsDueOn(ctx context.Context, item workids.Ref, at time.Time) error {
	if !s.Settings.Goals {
		return nil
	}
	claims, err := s.openClaimsOn(ctx, item)
	if err != nil {
		return err
	}
	for _, c := range claims {
		a, found, err := s.getAgent(ctx, c.AgentID)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		if err := s.goalDue(ctx, a, workids.Ref{QualifiedID: c.QualifiedID}, at); err != nil {
			return err
		}
	}
	return nil
}

func toldText(told map[string]goalTold) string {
	raw, _ := json.Marshal(told)
	return string(raw)
}

// sendGoals gives each agent whose goal is due, and who can take it now, the message with it.
func (s *Service) sendGoals(ctx context.Context) {
	if !s.Settings.Goals {
		return
	}
	now := s.now().Truncate(time.Microsecond)
	due, err := s.q.ListDueAgentGoals(ctx, now)
	if err != nil {
		s.warn("goals", err)
		return
	}
	for _, g := range due {
		a, found, err := s.getAgent(ctx, g.AgentID)
		if err != nil {
			s.warn("goals", err)
			continue
		}
		if found && getsGoals(a) && !s.takesGoal(a) {
			continue // it stays due
		}
		s.warn("goals", s.sendGoal(ctx, a, g, now))
	}
}

// takesGoal: a text for the agent would be typed at once, and alone.
func (s *Service) takesGoal(a store.AgentWorktree) bool {
	return a.RunState == apigen.AgentRunStateRunning.String() && a.WorkspaceID != nil && a.StartRefusal == nil &&
		a.PendingText == nil && a.SaidID == nil && s.isStarted(a.ID) && s.daemonLive(*a.WorkspaceID) &&
		s.readsIdle(a) && !s.dialogOpen(a)
}

func (s *Service) sendGoal(ctx context.Context, a store.AgentWorktree, g store.AgentGoal, now time.Time) error {
	var text string
	told := map[string]goalTold{}
	if getsGoals(a) {
		held, err := s.Projects.ListAssignedWork(ctx, a.Project(), a.ID, deref(a.AgentName))
		if err != nil {
			later := now.Add(goalRetry)
			s.warn("goals", s.q.PutOffAgentGoal(ctx, store.PutOffAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Later: &later}))
			return err
		}
		text, told = goalText(held, toldOf(g.Told), now)
	}
	sent := false
	err := s.tx(ctx, func(q *store.Queries) error {
		settled := store.SettleAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Told: toldText(told)}
		if text == "" {
			_, err := q.SettleAgentGoal(ctx, settled)
			return err
		}
		row, found, err := lockAgent(ctx, q, g.AgentID)
		if err != nil || !found || !getsGoals(row) || !s.takesGoal(row) {
			return err
		}
		// Its message begins here, so a notice that comes before it is typed goes out after it.
		row.PendingText = &text
		beginMessage(&row, now)
		settled.SaidID = row.SaidID
		if n, err := q.SettleAgentGoal(ctx, settled); err != nil || n == 0 {
			return err // an event came meanwhile
		}
		sent = true
		return update(ctx, q, row)
	})
	if err == nil && sent {
		s.log().Info("an agent gets a goal: items of it wait for their next phase", "agent", g.AgentID, "items", len(told))
	}
	return err
}

// goalText is the goal for an agent that holds held and was told of told, "" when it has heard of
// everything that waits. next is what it has been told of then.
func goalText(held []WorkItem, told map[string]goalTold, now time.Time) (text string, next map[string]goalTold) {
	held = slices.Clone(held)
	slices.SortFunc(held, func(x, y WorkItem) int {
		return cmp.Or(cmp.Compare(len(x.QualifiedID), len(y.QualifiedID)), strings.Compare(x.QualifiedID, y.QualifiedID))
	})
	next = map[string]goalTold{}
	var phases, needing []string
	size, news, more := 0, false, false
	for _, w := range held {
		status := strings.ToUpper(strings.TrimSpace(w.Status))
		phase := goalPhases[status]
		if phase == "" || w.QualifiedID == "" || (w.Archetype != "TICKET" && w.Archetype != "EPIC") ||
			slices.Contains(w.Tags, tagReserved) || slices.Contains(w.Tags, tagCondition) ||
			(w.Blocked != nil && *w.Blocked && deref(w.BlockSource) != blockAgentWaiting) {
			continue
		}
		state, line, list := status, w.QualifiedID+" ("+phase+")", &phases
		once := status == "REPORTED" // nothing shows that somebody refines it
		if unmet := unmetNeeds(w.Needs); unmet != "" {
			state, line, list, once = status+" NEEDS", w.QualifiedID+" (needs "+unmet+")", &needing, true
		}
		was, known := told[w.QualifiedID]
		known = known && was.State == state
		if known && once {
			next[w.QualifiedID] = was
			continue
		}
		if size += len(line) + 2; size > maxGoal-1200 {
			more = true // not told of, so a later goal names it
			if known {
				next[w.QualifiedID] = was
			}
			continue
		}
		news = news || !known
		if !known {
			was = goalTold{State: state, At: now}
		}
		next[w.QualifiedID] = was
		*list = append(*list, line)
	}
	if !news {
		return "", next
	}
	var b strings.Builder
	if len(phases) > 0 {
		b.WriteString("Each of these work items has a fresh subagent of its own, which you started for its next phase: " +
			strings.Join(phases, ", ") + ". Start the ones that are missing. Started is enough: do not wait for one to finish, " +
			"and start no second one for a phase that has one. ")
	}
	if len(needing) > 0 {
		b.WriteString("These items have a need that is not met: " + strings.Join(needing, ", ") +
			". Have a fresh subagent do the part that does not depend on it, or give the item back. ")
	}
	if more {
		b.WriteString("You hold more items than are named here: see `qits work list --assigned-to-me`. ")
	}
	b.WriteString("An item is also dealt with when you gave it back, when you set a need on it, or when you said in one line " +
		"what it waits for. End with one line for each item named here: its subagent, or what you did instead.")
	return b.String(), next
}

// unmetNeeds names what an item still waits for, "" when that is nothing.
func unmetNeeds(needs []Need) string {
	var out []string
	for _, n := range needs {
		if n.Met {
			continue
		}
		if len(out) == 3 {
			return strings.Join(out, " and ") + " and more"
		}
		name := cut(strings.Join(strings.Fields(n.Title), " "), 120)
		if id := strings.TrimSpace(deref(n.QualifiedID)); id != "" {
			name = id + " at " + n.Status
		}
		out = append(out, name)
	}
	return strings.Join(out, " and ")
}
