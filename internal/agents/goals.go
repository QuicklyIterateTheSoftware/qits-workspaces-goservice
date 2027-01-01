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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The goal (qits-5415, qits-5771): an agent that holds items has one goal, the same for all of them: its list of items
// shows only VERIFIED or REFINED ones, or none. It names no item, so it stays right while items come, move and go.
//
// An agent gets it when it has sat idle for a while, with no turn and no background work, although an item of its can go
// on (outlookOf). A REFINED item asks for nothing, since a person may have asked for no more. An item that is paused
// cannot go on: the agent has an open wait for a release, a branch's delivery or an answer to a comment, or the item
// has an unmet need, a block, or a tag for a person or a condition. No other wait pauses it.
// A paused item does not meet the goal. When nothing but paused items is left, the platform clears it (endGoals).
//
// The reconciliation of the claims finds who holds an item that can go on, and makes a goal due (goalFirst). Once one
// was sent, the next is due goalAgain later (agent_goal.due_at). That is the only brake: an agent that still sits idle
// then, with an item that can go on, does not work on its goal, whatever became of that. It ends early when the goal is
// cleared, or when the harness is launched anew.

const (
	// goalAgain is how long after a goal the next one is sent at the earliest.
	goalAgain = 30 * time.Minute
	// goalRetry is how long a goal waits after the items could not be read.
	goalRetry = 30 * time.Second
	// goalHeldRetry is how long after a goal was held, such as for a person's draft, the next is built.
	goalHeldRetry = time.Minute
	// goalEndRetry is how long after a goal could not be cleared it is tried again.
	goalEndRetry = 10 * time.Second
	// goalLookAgain is how long after it was found that the active goal can stay this is looked at again.
	goalLookAgain = time.Minute
	// maxNote is how long the list of unmet needs gets.
	maxNote = 3500

	tagReserved       = "RESERVED_FOR_HUMAN"
	tagCondition      = "CONDITION"
	blockAgentWaiting = "AGENT_WAITING"
	blockUnmetNeeds   = "UNMET_NEEDS"

	// toldNeeds is what agent_goal.told says of an item whose unmet need the agent was told of.
	toldNeeds = "NEEDS"
)

// The goal's text. It is short on purpose, since it is typed into the agent's session each time. Claude Code has a small
// model check it against the conversation alone after each turn, so the list has to be shown there. The platform cannot
// see that an agent waits for the answer to a question that it asked in its session, so it is told to block the item.
// A worker's guide has it file an issue and give the item back instead.
const (
	goalText = "Reached when the output of `qits work list --assigned-to-me`, run after your last change and shown here, " +
		"has only VERIFIED or REFINED epics and tickets, or none. Do yourself whatever you can: start it, test it, fix it. " +
		"Give an item back only if it cannot go on soon, with a need that says what it waits for. " +
		"An item is paused, which does not reach the goal, while you have a `qits wait` for its release, its branch or an answer " +
		"to a comment, or while it has an unmet need, a block or a tag. A timer or any other wait pauses nothing. " +
		"For a person's answer use `qits work block --entity ID --reason '...'`, and `qits work unblock --entity ID` once you " +
		"have it, unless your guide has you give the item back. " +
		"Each phase gets a fresh subagent; the one that verifies did not implement the item."
	goalGone = " Your subagents from before the relaunch are gone."
	// goalPaused: Claude Code's goal is cleared by the platform; Antigravity's agent alone can end its goal, and it
	// does not stop before.
	goalPaused    = " When only paused items are left, end your turn: the platform then ends this goal."
	goalPausedAgy = " When only paused items are left, cancel this goal, do not complete it."
)

func textOfGoal(anew bool, harness string) string {
	text := goalText
	if anew {
		text += goalGone
	}
	if harness == apigen.AgentHarnessAgy.String() {
		return notify.WrapNotification(text + goalPausedAgy)
	}
	return notify.WrapNotification(text + goalPaused)
}

// getsGoals: the agents whose work is what they are assigned. A dispatched agent is told its phases by the
// dispatch, and a project's own agents hold no items.
func getsGoals(a store.AgentWorktree) bool {
	return isNamed(a) && a.State == apigen.AgentStateActive.String()
}

// goalFirst has a goal built for an agent that holds held, if one of them can go on or has an unmet need that the agent
// was not told of, unless one is due already.
func (s *Service) goalFirst(ctx context.Context, a store.AgentWorktree, held []WorkItem) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	if closing, err := s.isClosing(ctx, a); err != nil || closing {
		return err
	}
	waits, err := s.pausingWaits(ctx, a)
	if err != nil {
		return err
	}
	o := outlookOf(held, waits)
	if len(o.goOn) == 0 && len(o.needs) == 0 {
		return nil
	}
	return s.q.AgentGoalFirst(ctx, store.AgentGoalFirstParams{AgentID: a.ID, At: s.now().Truncate(time.Microsecond),
		GoesOn: len(o.goOn) > 0, Needs: slices.Collect(maps.Keys(o.needs))})
}

// goalAnew: the agent's harness was launched anew, also when it resumed its session, and what it had started is
// gone. A goal that is on its way goes to the new one.
func (s *Service) goalAnew(ctx context.Context, q *store.Queries, a store.AgentWorktree) error {
	if !s.Settings.Goals || !getsGoals(a) {
		return nil
	}
	return q.AgentGoalAnew(ctx, store.AgentGoalAnewParams{AgentID: a.ID, At: s.now().Truncate(time.Microsecond)})
}

// pausingWaits are the items that the agent waits for in a way that pauses them; "" is a wait that names none.
func (s *Service) pausingWaits(ctx context.Context, a store.AgentWorktree) ([]string, error) {
	return s.q.ListItemsPausedByWaits(ctx, store.ListItemsPausedByWaitsParams{AgentID: a.ID, Subject: a.CommissionedTokenSubject})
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
		if found && getsGoals(a) {
			if closing, err := s.isClosing(ctx, a); err != nil {
				s.warn("goals", err)
				continue
			} else if closing || !s.takesGoal(a) {
				continue // it stays due
			}
		}
		s.warn("goals", s.sendGoal(ctx, a, g, now))
	}
}

// takesGoal: the agent has sat idle long enough, and a text for it would be typed at once, and alone.
func (s *Service) takesGoal(a store.AgentWorktree) bool {
	if a.StartRefusal != nil || a.SaidID != nil || !s.readsIdle(a) || waitsForQuota(a) || s.restsAfterError(a) || asksToEnd(a) || s.restWaitsFor(a, a.PendingText != nil) != noWait {
		return false
	}
	since := quietSince(a)
	quiet := s.now().Add(-s.Settings.GoalQuiet)
	// An older daemon does not say that Claude Code goes on for its goal, only that it has stopped again.
	return since != nil && !since.After(quiet) && !s.activity.idleAt(a).After(quiet)
}

func (s *Service) sendGoal(ctx context.Context, a store.AgentWorktree, g store.AgentGoal, now time.Time) error {
	var o outlook
	if getsGoals(a) {
		waits, err := s.pausingWaits(ctx, a)
		if err != nil {
			return err
		}
		held, err := s.heldBy(ctx, a)
		if err != nil {
			later := now.Add(goalRetry)
			s.warn("goals", s.q.PutOffAgentGoal(ctx, store.PutOffAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Later: &later}))
			return err
		}
		o = outlookOf(held, waits)
	}
	note, told := needsNote(o.needs, g)
	sent := false
	err := s.tx(ctx, func(q *store.Queries) error {
		settle := func() (int64, error) {
			return q.SettleAgentGoal(ctx, store.SettleAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Told: told})
		}
		if note == "" && len(o.goOn) == 0 {
			_, err := settle()
			return err
		}
		row, found, err := lockAgent(ctx, q, g.AgentID)
		if err != nil || !found || !getsGoals(row) || !s.takesGoal(row) || claimedForRemoval(row) {
			return err
		}
		if closing, err := s.isClosingTx(ctx, q, row); err != nil || closing {
			return err
		}
		if note != "" { // a message of its own: the goal comes once the agent is idle again
			if n, err := settle(); err != nil || n == 0 {
				return err // another process did it
			}
			row.PendingText = &note
			return update(ctx, q, row)
		}
		// Its message begins here, so a notice that comes before it is typed goes out after it.
		row.PendingText = ptr(textOfGoal(g.Anew, row.Harness))
		beginMessage(&row, now)
		again := now.Add(goalAgain)
		if n, err := q.SayAgentGoal(ctx, store.SayAgentGoalParams{AgentID: g.AgentID, DueAt: g.DueAt, Again: &again, Told: told,
			SaidID: row.SaidID}); err != nil || n == 0 {
			return err
		}
		sent = true
		return update(ctx, q, row)
	})
	if err == nil && sent {
		s.log().Info("a goal is sent to an agent", "agent", a.ID, "name", deref(a.AgentName), "goOn", strings.Join(o.goOn, ", "),
			"paused", strings.Join(o.paused, ", "))
	}
	return err
}

// goalTaken notes in q's transaction that the agent has taken the message id, and tells whether it was a goal. Whoever
// finds that a message was heard calls it.
func goalTaken(ctx context.Context, q *store.Queries, agentID, id uuid.UUID) (bool, error) {
	n, err := q.TakeAgentGoal(ctx, store.TakeAgentGoalParams{AgentID: agentID, SaidID: &id})
	return n > 0, err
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

// keptBack: nobody but a person, or what blocks it, moves the item on.
func keptBack(w WorkItem) bool {
	return slices.Contains(w.Tags, tagReserved) || slices.Contains(w.Tags, tagCondition) ||
		(w.Blocked != nil && *w.Blocked && deref(w.BlockSource) != blockAgentWaiting && deref(w.BlockSource) != blockUnmetNeeds)
}

// waitedFor: the agent has an open wait for the item, or one that names no item, which may be for any.
func waitedFor(waits []string, id string) bool {
	return slices.Contains(waits, id) || slices.Contains(waits, "")
}

// outlook is what an agent's items ask of it now.
type outlook struct {
	goOn   []string          // the items that are neither VERIFIED nor REFINED and can go on
	paused []string          // those that cannot now
	needs  map[string]string // of these, what the unmet needs of an item are
}

// outlookOf is the outlook of an agent that holds held and has waits (pausingWaits).
func outlookOf(held []WorkItem, waits []string) outlook {
	o := outlook{needs: map[string]string{}}
	for _, w := range held {
		id, status := w.QualifiedID, strings.ToUpper(strings.TrimSpace(w.Status))
		if id == "" || (w.Archetype != "TICKET" && w.Archetype != "EPIC") || slices.Contains([]string{"", "REFINED", "VERIFIED", "DONE", "DROPPED"}, status) {
			continue
		}
		back, unmet := keptBack(w) || waitedFor(waits, id), unmetNeeds(w.Needs)
		if !back && unmet == "" {
			o.goOn = append(o.goOn, id)
			continue
		}
		o.paused = append(o.paused, id)
		if !back {
			o.needs[id] = unmet
		}
	}
	return o
}

// needsNote tells of the items with an unmet need that g's agent was not told of, once, in an ordinary message, "" for
// none. told is agent_goal.told then.
func needsNote(needs map[string]string, g store.AgentGoal) (note, told string) {
	was, now := map[string]any{}, map[string]string{}
	_ = json.Unmarshal([]byte(g.Told), &was)
	var lines []string
	size, more := 0, false
	for _, id := range slices.SortedFunc(maps.Keys(needs), func(x, y string) int { return cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y)) }) {
		now[id] = toldNeeds
		if was[id] == toldNeeds {
			continue
		}
		line := id + " (needs " + needs[id] + ")"
		if size += len(line) + 2; size > maxNote {
			more = true
			continue
		}
		lines = append(lines, line)
	}
	raw, _ := json.Marshal(now)
	if len(lines) == 0 {
		return "", string(raw)
	}
	if more {
		lines = append(lines, "and more: `qits work list --assigned-to-me`")
	}
	note = "What these items need is not met yet: " + strings.Join(lines, ", ") +
		". Do only what is independent of it, or give the item back."
	if g.Anew {
		note += goalGone
	}
	return notify.WrapNotification(note), string(raw)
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
