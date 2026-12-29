package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The goal (qits-5415, qits-5771): an agent that holds items is told, in one text, which status each of them is to
// reach next. It gets one only after it has sat idle for a while, with no turn and no background work: a harness that
// has a goal does not stop before that is met. An event about one of its items makes the goal due. It goes out only
// when the agent has heard everything else, since a harness knows a command only at the start of a message, and
// Antigravity joins what waits for the end of a turn.
//
// An item that cannot go on is in no goal: the agent has an open wait for it, or it has an unmet need, a block, or a
// tag for a person or a condition. When that begins for an item of the goal that the session works on
// (agent_goal.active), the platform clears the goal (endGoals), since waiting never meets it.
//
// agent_goal.told keeps the target that the agent was told of for each item, once its session took the goal. A goal
// goes out only when an item has another target, so neither a restart of this service nor a burst or a redelivery of
// events says one twice. A goal that was cleared, and a harness that is launched anew, were told of nothing.
//
// agent_goal.sent is the brake for what this misses: a goal that names the same items with the same targets as the
// last one is not sent, whatever told says, unless that one was cleared, a wait ended or the harness is a new one.

const (
	// goalRetry is how long a goal waits after the items could not be read.
	goalRetry = 30 * time.Second
	// goalHeldRetry is how long after a goal was held, such as for a person's draft, the next is built.
	goalHeldRetry = time.Minute
	// goalEndRetry is how long after a goal could not be cleared it is tried again.
	goalEndRetry = 10 * time.Second
	// goalLookAgain is how long after it was found that the active goal can stay this is looked at again.
	goalLookAgain = time.Minute
	// maxGoal keeps the text below the 4,000 characters that Claude Code takes.
	maxGoal = 3500

	tagReserved       = "RESERVED_FOR_HUMAN"
	tagCondition      = "CONDITION"
	blockAgentWaiting = "AGENT_WAITING"

	// toldNeeds is what told says of an item that the agent was told of because of its unmet need.
	toldNeeds = "NEEDS"
)

// goalTargets are the statuses that an item is to reach, by the one it has.
var goalTargets = map[string]string{
	"REPORTED":      "REFINED",
	"READY_FOR_DEV": "IMPLEMENTED",
	"IMPLEMENTING":  "IMPLEMENTED",
	"IMPLEMENTED":   "VERIFIED",
	"VERIFYING":     "VERIFIED",
}

// statusOrder are the statuses of a ticket and an epic, in their order. A dropped one has nothing left to reach.
var statusOrder = []string{"REPORTED", "REFINED", "READY_FOR_DEV", "IMPLEMENTING", "IMPLEMENTED", "VERIFYING", "VERIFIED", "DONE", "DROPPED"}

func itemStatus(w WorkItem) string { return strings.ToUpper(strings.TrimSpace(w.Status)) }

func reached(w WorkItem, target string) bool {
	return slices.Index(statusOrder, itemStatus(w)) >= slices.Index(statusOrder, target)
}

// toldOf reads agent_goal.told. What a version before the targets wrote there counts as nothing.
func toldOf(raw string) map[string]string {
	var all map[string]any
	_ = json.Unmarshal([]byte(raw), &all)
	told := map[string]string{}
	for id, v := range all {
		if target, ok := v.(string); ok {
			told[id] = target
		}
	}
	return told
}

// getsGoals: the agents whose work is what they are assigned. A dispatched agent is told its phases by the
// dispatch, and a project's own agents hold no items.
func getsGoals(a store.AgentWorktree) bool {
	return isNamed(a) && a.State == apigen.AgentStateActive.String()
}

// goalDue has the agent's goal built soon.
func (s *Service) goalDue(ctx context.Context, a store.AgentWorktree) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	due, since := s.goalTimes()
	return s.q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: due, Since: since})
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

// goalsDueOn is goalDue for whoever holds the item.
func (s *Service) goalsDueOn(ctx context.Context, item workids.Ref) error {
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
		if err := s.goalDue(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

func toldText(told map[string]string) string {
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

// takesGoal: the agent has sat idle long enough, and a text for it would be typed at once, and alone.
func (s *Service) takesGoal(a store.AgentWorktree) bool {
	if a.StartRefusal != nil || a.SaidID != nil || !s.readsIdle(a) || waitsForQuota(a) || asksToEnd(a) || s.restWaitsFor(a, a.PendingText != nil) != noWait {
		return false
	}
	since := quietSince(a)
	quiet := s.now().Add(-s.Settings.GoalQuiet)
	// An older daemon does not say that Claude Code goes on for its goal, only that it has stopped again.
	return since != nil && !since.After(quiet) && !s.activity.idleAt(a).After(quiet)
}

func (s *Service) sendGoal(ctx context.Context, a store.AgentWorktree, g store.AgentGoal, now time.Time) error {
	var goal nextGoal
	if getsGoals(a) {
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
		told := toldOf(g.Told)
		if g.Anew {
			clear(told) // a goal that was on its way at the launch did not say so
		}
		goal = goalText(held, waits, told, g.Anew, a.Harness)
		if goal.text != "" && goal.sent == deref(g.Sent) && !g.Anew {
			s.log().Info("a goal is not sent: the last one named the same", "agent", a.ID, "items", goal.sent)
			goal.text = ""
		}
	}
	return s.tx(ctx, func(q *store.Queries) error {
		settle := func(told map[string]string) (int64, error) {
			return q.SettleAgentGoal(ctx, store.SettleAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Told: toldText(told)})
		}
		if goal.text == "" && goal.note == "" {
			_, err := settle(goal.told)
			return err
		}
		row, found, err := lockAgent(ctx, q, g.AgentID)
		if err != nil || !found || !getsGoals(row) || !s.takesGoal(row) {
			return err
		}
		if goal.text == "" {
			maps.Copy(goal.told, goal.noted)
			if n, err := settle(goal.told); err != nil || n == 0 {
				return err // an event came meanwhile
			}
			row.PendingText = &goal.note
			return update(ctx, q, row)
		}
		// Its message begins here, so a notice that comes before it is typed goes out after it.
		row.PendingText = &goal.text
		beginMessage(&row, now)
		var next *time.Time
		if goal.note != "" {
			next = &now // a message of its own, once the agent is idle again
		}
		if n, err := q.SayAgentGoal(ctx, store.SayAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Next: next, SaidID: row.SaidID,
			SaidTold: ptr(toldText(goal.told)), Sent: &goal.sent}); err != nil || n == 0 {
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

// nextGoal is what an agent is told of its items.
type nextGoal struct {
	text string            // the goal, "" when it has heard of everything
	sent string            // the items that it names, with their targets
	told map[string]string // what the agent has been told of then
	// note tells of the items whose need is not met, once, in an ordinary message. noted is what told says of them.
	note  string
	noted map[string]string
}

// keptBack: nobody but a person, or what blocks it, moves the item on.
func keptBack(w WorkItem) bool {
	return slices.Contains(w.Tags, tagReserved) || slices.Contains(w.Tags, tagCondition) ||
		(w.Blocked != nil && *w.Blocked && deref(w.BlockSource) != blockAgentWaiting)
}

// waitedFor: the agent has an open wait for the item, or one that names no item, which may be for any.
func waitedFor(waits []string, id string) bool {
	return slices.Contains(waits, id) || slices.Contains(waits, "")
}

// goalText is the goal for an agent that holds held, has open waits for waits and was told of told. anew: its
// harness is a new one.
func goalText(held []WorkItem, waits []string, told map[string]string, anew bool, harness string) nextGoal {
	goal := nextGoal{told: map[string]string{}, noted: map[string]string{}}
	var news, known []string
	needs := map[string]string{}
	for _, w := range held {
		id, target := w.QualifiedID, goalTargets[itemStatus(w)]
		if target == "" || id == "" || (w.Archetype != "TICKET" && w.Archetype != "EPIC") || keptBack(w) || waitedFor(waits, id) {
			continue
		}
		if unmet := unmetNeeds(w.Needs); unmet != "" {
			if told[id] == toldNeeds {
				goal.told[id] = toldNeeds
			} else {
				goal.noted[id], needs[id] = toldNeeds, id+" (needs "+unmet+")"
			}
			continue
		}
		if goal.told[id] = target; told[id] == target {
			known = append(known, id)
		} else {
			news = append(news, id)
		}
	}
	gone := ""
	if anew {
		gone = " Your subagents from before the relaunch are gone."
	}
	byID := func(x, y string) int { return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y)) }
	if len(needs) > 0 {
		lines, size := []string{}, 0
		for _, id := range slices.SortedFunc(maps.Keys(needs), byID) {
			if size += len(needs[id]) + 2; size > maxGoal {
				lines = append(lines, "and more: `qits work list --assigned-to-me`")
				break
			}
			lines = append(lines, needs[id])
		}
		goal.note = "What these items need is not met yet: " + strings.Join(lines, ", ") +
			". Do only what is independent of it, or give the item back." + gone
	}
	if len(news) == 0 {
		return goal
	}
	slices.SortFunc(news, byID)
	slices.SortFunc(known, byID)
	named, size, more := map[string][]string{}, 0, false
	var all []string
	for _, id := range append(news, known...) {
		target := goal.told[id]
		all = append(all, id+" "+target)
		if size += len(id) + 2; size > maxGoal-900 {
			more = true
			continue
		}
		named[target] = append(named[target], id)
	}
	// Short on purpose: it is typed into the agent's session each time. Claude Code has a small model check it against
	// the conversation after each turn. The platform cannot see that an agent waits for the answer to a question that it
	// asked in its session, so it is told to block the item, which goalTargets' statuses all allow. A worker's guide has
	// it file an issue and give the item back instead.
	var b strings.Builder
	b.WriteString("Reached, shown by `qits work list --assigned-to-me` or `qits work details` after the last change:")
	for _, target := range []string{"IMPLEMENTED", "VERIFIED", "REFINED"} {
		if ids := named[target]; len(ids) > 0 {
			slices.SortFunc(ids, byID)
			b.WriteString(" " + target + " or later: " + strings.Join(ids, ", ") + ".")
		}
	}
	if more {
		b.WriteString(" There are more items in that list, for later.")
	}
	b.WriteString(" Or dropped, or no longer yours. Waiting does not count: declare it with `qits wait`, or for a person's answer " +
		"with `qits work block --entity ID --reason '...'`, and `qits work unblock --entity ID` once you have it, unless your guide " +
		"has you give the item back. Each phase gets a fresh subagent; the one that verifies did not implement the item." + gone)
	if harness == apigen.AgentHarnessAgy.String() {
		// Its agent alone can end a goal, and it does not stop before.
		b.WriteString(" When all that is left waits or is blocked, cancel this goal, do not complete it.")
	}
	slices.Sort(all)
	goal.text, goal.sent = b.String(), strings.Join(all, ", ")
	return goal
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
