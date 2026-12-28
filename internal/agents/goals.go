package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The goal (qits-5415): an agent that holds items is told, in one text, which of them wait for their next
// phase, and to start a fresh subagent for each. An event about one of its items makes the goal due. It is
// built only when it can be typed at once: the agent is idle and has heard everything else, since a harness
// knows a command only at the start of a message, and Antigravity joins what waits for the end of a turn.
//
// agent_goal.told keeps the state the agent was told of for each item, once its session took the goal. A
// goal goes out only when an item is in a state it was not told of, so neither a restart of this service
// nor a burst or a redelivery of events says one twice. A harness that is launched anew has lost its
// subagents, so there everything counts as untold. agent_goal.anew says so until a goal that names everything
// was taken there: it also names the items whose phase was running (qits-5509).
//
// agent_goal.sent is the brake for what this misses: a goal that names the same items in the same states as
// the last one is not sent, whatever told says, unless the harness is a new one.

const (
	// goalRetry is how long a goal waits after the items could not be read.
	goalRetry = 30 * time.Second
	// goalHeldRetry is how long after a goal was held, such as for a person's draft, the next is built.
	goalHeldRetry = time.Minute
	// goalSlack is how much earlier than a reading of the items an event may be dated that it lacks.
	goalSlack = 5 * time.Second
	// maxGoal keeps the text below the 4,000 characters that Claude Code takes.
	maxGoal = 3500

	tagReserved       = "RESERVED_FOR_HUMAN"
	tagCondition      = "CONDITION"
	blockAgentWaiting = "AGENT_WAITING"
)

// goalPhases are the phases that wait to be started, by the status they start from. While one runs, the
// item has another status (goalRunning). Only refining has none.
var goalPhases = map[string]string{
	"REPORTED":      "refine",
	"READY_FOR_DEV": "implement",
	"IMPLEMENTED":   "verify, by a subagent that did not implement it",
}

// goalRunning are the phases that run, by the status they have meanwhile. A goal names them only to a new
// harness, since their subagents ended with the one before.
var goalRunning = map[string]string{
	"IMPLEMENTING": goalPhases["READY_FOR_DEV"],
	"VERIFYING":    goalPhases["IMPLEMENTED"],
}

// goalTold is the state of an item that the agent was told of, as it was read at At, when the item had last
// changed at Updated. Moved: an event that may be newer came. An event is dated a little after the change it
// tells of, so its time alone does not say whether the reading had that change already; Updated does.
type goalTold struct {
	State   string    `json:"state"`
	At      time.Time `json:"at"`
	Updated string    `json:"updated,omitempty"`
	Moved   bool      `json:"moved,omitempty"`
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

// goalDue has the agent's goal built soon. item, when it is one, moved at at.
func (s *Service) goalDue(ctx context.Context, a store.AgentWorktree, item workids.Ref, at time.Time) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	return s.goalDueWith(ctx, a.ID, func(g *store.AgentGoal) bool {
		moved := false
		g.Told = toldMoved(g.Told, item.QualifiedID, at, &moved)
		if g.SaidTold != nil {
			g.SaidTold = ptr(toldMoved(*g.SaidTold, item.QualifiedID, at, &moved))
		}
		return moved
	})
}

// goalFirst has a goal built for an agent that never had one, for items that waited before there were goals.
func (s *Service) goalFirst(ctx context.Context, a store.AgentWorktree) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	due, since := s.goalTimes()
	return s.q.AgentGoalFirst(ctx, store.AgentGoalFirstParams{AgentID: a.ID, DueAt: due, Since: since})
}

// goalAnew: the agent's harness was launched anew, also when it resumed its session, and what it had started is
// gone. A goal that is on its way goes to the new one.
func (s *Service) goalAnew(ctx context.Context, q *store.Queries, a store.AgentWorktree) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	due, since := s.goalTimes()
	return q.AgentGoalAnew(ctx, store.AgentGoalAnewParams{AgentID: a.ID, DueAt: due, Since: since})
}

// goalTimes: a goal that is due since now is built at due.
func (s *Service) goalTimes() (due, since time.Time) {
	since = s.now().Truncate(time.Microsecond)
	return since.Add(s.Settings.GoalSettle).Truncate(time.Microsecond), since
}

func (s *Service) goalDueWith(ctx context.Context, id uuid.UUID, change func(g *store.AgentGoal) bool) error {
	due, since := s.goalTimes()
	return s.tx(ctx, func(q *store.Queries) error {
		g, err := q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: id, DueAt: due, Since: since})
		if err != nil || !change(&g) {
			return err
		}
		return q.SetAgentGoalTold(ctx, store.SetAgentGoalToldParams{AgentID: id, Told: g.Told, SaidTold: g.SaidTold})
	})
}

// toldMoved notes in told that the item moved at at, unless that was well before it was read.
func toldMoved(raw, item string, at time.Time, moved *bool) string {
	told := toldOf(raw)
	was, ok := told[item]
	if !ok || was.Moved || !at.After(was.At.Add(-goalSlack)) {
		return raw
	}
	was.Moved, *moved = true, true
	told[item] = was
	return toldText(told)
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
	var text, sent string
	var next *time.Time
	told := map[string]goalTold{}
	if getsGoals(a) {
		read := s.now().Truncate(time.Microsecond)
		waits, err := s.q.ListItemsAgentWaitsOn(ctx, store.ListItemsAgentWaitsOnParams{AgentID: a.ID, Subject: a.CommissionedTokenSubject})
		if err != nil {
			return err
		}
		held, err := s.heldBy(ctx, a)
		if err != nil {
			later := now.Add(goalRetry)
			s.warn("goals", s.q.PutOffAgentGoal(ctx, store.PutOffAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Later: &later}))
			return err
		}
		held = slices.DeleteFunc(slices.Clone(held), func(w WorkItem) bool { return slices.Contains(waits, w.QualifiedID) })
		var rest bool
		if text, told, sent, rest = goalText(held, toldOf(g.Told), g.Anew, read); rest {
			next = ptr(now.Add(goalRetry))
		}
		if text != "" && sent == deref(g.Sent) {
			s.log().Info("a goal is not sent: the last one named the same", "agent", a.ID, "items", sent)
			text = ""
		}
	}
	return s.tx(ctx, func(q *store.Queries) error {
		if text == "" {
			_, err := q.SettleAgentGoal(ctx, store.SettleAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Told: toldText(told)})
			return err
		}
		row, found, err := lockAgent(ctx, q, g.AgentID)
		if err != nil || !found || !getsGoals(row) || !s.takesGoal(row) {
			return err
		}
		// Its message begins here, so a notice that comes before it is typed goes out after it.
		row.PendingText = &text
		beginMessage(&row, now)
		if n, err := q.SayAgentGoal(ctx, store.SayAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Next: next, SaidID: row.SaidID,
			SaidTold: ptr(toldText(told)), Sent: &sent}); err != nil || n == 0 {
			return err // an event came meanwhile
		}
		return update(ctx, q, row)
	})
}

// goalTaken notes in q's transaction that the agent has taken the message id. goal is what it named, when it
// was a goal. Whoever finds that a message was heard calls it, else its items count as untold for good.
func goalTaken(ctx context.Context, q *store.Queries, agentID, id uuid.UUID) (goal []string, err error) {
	return q.TakeAgentGoal(ctx, store.TakeAgentGoalParams{AgentID: agentID, SaidID: &id})
}

// goalDropped takes the goal id back that the daemon could not type and did not keep: until it can be
// typed it may be outdated, so another is built then.
func (s *Service) goalDropped(ctx context.Context, agentID, id uuid.UUID) {
	later := s.now().Add(goalHeldRetry).Truncate(time.Microsecond)
	more := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, agentID)
		if err != nil || !found || !sameUUID(row.SaidID, &id) {
			return err
		}
		if n, err := q.DropAgentGoal(ctx, store.DropAgentGoalParams{AgentID: agentID, SaidID: &id, Later: later}); err != nil || n == 0 {
			return err
		}
		cutSaid(&row)
		more = row.PendingText != nil
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("goals", err)
		return
	}
	s.mu.Lock()
	delete(s.pendingSince, agentID)
	s.mu.Unlock()
	if more {
		s.Kick()
	}
}

// goalText is the goal for an agent that holds held and was told of told, "" when it has heard of
// everything that waits. anew: its harness is a new one, so a phase that runs and that it was not told of has
// no subagent any more. next is what it has been told of then, sent the items it names with their states, and
// rest whether something new did not fit.
func goalText(held []WorkItem, told map[string]goalTold, anew bool, now time.Time) (text string, next map[string]goalTold, sent string, rest bool) {
	type named struct {
		id, line string
		needs    bool
		runs     bool
		told     goalTold
	}
	var news, known []named
	next = map[string]goalTold{}
	for _, w := range held {
		status := strings.ToUpper(strings.TrimSpace(w.Status))
		phase, runs := goalPhases[status], false
		if phase == "" && anew {
			phase, runs = goalRunning[status], true
		}
		if phase == "" || w.QualifiedID == "" || (w.Archetype != "TICKET" && w.Archetype != "EPIC") ||
			slices.Contains(w.Tags, tagReserved) || slices.Contains(w.Tags, tagCondition) ||
			(w.Blocked != nil && *w.Blocked && deref(w.BlockSource) != blockAgentWaiting) {
			continue
		}
		n := named{id: w.QualifiedID, line: w.QualifiedID + " (" + phase + ")", runs: runs, told: goalTold{State: status, At: now, Updated: w.UpdatedAt}}
		once := status == "REPORTED" // nothing shows that somebody refines it
		if unmet := unmetNeeds(w.Needs); unmet != "" {
			n.line, n.needs, once = w.QualifiedID+" (needs "+unmet+")", true, true
			if runs {
				n.line = w.QualifiedID + " (go on to " + phase + "; needs " + unmet + ")"
			}
			n.told.State += " NEEDS"
		}
		was, ok := told[w.QualifiedID]
		switch {
		case runs && ok: // the new harness was told of it, and started the phase
		case !ok || was.State != n.told.State || (was.Moved && (w.UpdatedAt == "" || w.UpdatedAt != was.Updated)):
			news = append(news, n)
			continue
		case !once:
			known = append(known, n)
		}
		next[w.QualifiedID] = n.told
	}
	if len(news) == 0 {
		return "", next, "", false
	}
	for _, l := range [][]named{news, known} {
		slices.SortFunc(l, func(x, y named) int {
			return cmp.Or(cmp.Compare(len(x.id), len(y.id)), strings.Compare(x.id, y.id))
		})
	}
	var phases, running, needing, all []string
	size, more, runs := 0, false, false
	for i, n := range append(news, known...) {
		if size += len(n.line) + 2; size > maxGoal-1300 {
			more, rest = true, rest || i < len(news)
			continue
		}
		next[n.id] = n.told
		all = append(all, n.id+" "+n.told.State)
		runs = runs || n.runs
		if n.needs {
			needing = append(needing, n.line)
		} else if n.runs {
			running = append(running, n.line)
		} else {
			phases = append(phases, n.line)
		}
	}
	var b strings.Builder
	if len(phases) > 0 {
		// Claude Code checks a goal only once no subagent runs, often long after the phase that it names. So this asks
		// only for what happened, and not for the form of an answer.
		b.WriteString("Each of these work items gets a fresh subagent of its own for the phase named here: " + strings.Join(phases, ", ") +
			". That is dealt with once you started one for it at any time in this session, also when it has finished or the item " +
			"has moved on since. Do not wait for it, and start no second one. ")
		if anew {
			b.WriteString("One that was lost when your harness was launched anew does not count. ")
		}
	}
	if len(running) > 0 {
		// Not known: whether a phase began before the launch. UpdatedAt moves with every change of the item.
		b.WriteString("These are in a phase, and your harness was launched anew, so their subagents may have ended with the one before: " +
			strings.Join(running, ", ") + ". Each has a subagent that still works, or a fresh one, which you started to go on with that " +
			"phase from what the item's thread says, without starting over what is done. If you know of none, start one, and no " +
			"second one. Started is enough here too. ")
	}
	if len(needing) > 0 {
		b.WriteString("These items have a need that is not met: " + strings.Join(needing, ", ") +
			". Have a fresh subagent do the part that does not depend on it, or give the item back. ")
	}
	if runs {
		// The harness may have ended for want of memory.
		b.WriteString("Of all items named here, start only as many at a time as the memory of the workspace allows, and the others " +
			"after them: naming that order counts as dealt with. ")
	}
	if more {
		b.WriteString("You hold more items than are named here: see `qits work list --assigned-to-me`. ")
	}
	b.WriteString("An item is also dealt with once you gave it back, set a need on it or said what it waits for, anywhere in this " +
		"session. Your own word is enough, and no summary is needed.")
	slices.Sort(all)
	return b.String(), next, strings.Join(all, ", "), rest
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
