package agents

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What Antigravity needs besides the other harnesses (qits-5626). It sends its first hook with its first turn, so
// a terminal without a turn cannot be told from one that shows a dialog, and its daemon types nothing there.

const (
	// AgyResumeText goes with the resume of a session that has nothing else to hear. Only the daemon sees whether
	// the session's files are still there; without them the harness begins a new one with this text.
	AgyResumeText = "You were started again. Subagents and commands that ran in the background are gone. If you see your earlier " +
		"conversation above and were in the middle of something, look at how far it is and carry on; if you were not, end " +
		"your turn. If you see none, it was lost and this is a new session: look at what you are to work on and how far it " +
		"is, and carry on."

	// agyTurnWithin is how long the first turn may take to begin. It takes seconds.
	agyTurnWithin = 3 * time.Minute
	agyNoTurn     = "Antigravity was given its first turn and has not begun it. Its sign-in may have failed, or its terminal " +
		"asks something: look at the terminal."
)

// agyWithoutPerson: an Antigravity agent whose terminal nobody watches.
func agyWithoutPerson(a store.AgentWorktree) bool {
	return a.Harness == apigen.AgentHarnessAgy.String() && !isAdhoc(a) && !isProject(a)
}

// noteAgyTurns says of the agents that have begun no turn since their start that they do not run. No hook tells
// of a sign-in that fails (seen with agy 1.6.4: the terminal says so, and stays at its prompt).
func (s *Service) noteAgyTurns(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("antigravity", err)
		return
	}
	since := s.now().Add(-agyTurnWithin)
	for _, a := range placed {
		if !agyWithoutPerson(a) || waitsForQuota(a) || a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil || a.StartedAt.After(since) ||
			a.StartRefusal != nil || !s.isStarted(a.ID) || !s.daemonLive(*a.WorkspaceID) || s.hasShownLife(a) ||
			s.daemonSeen(*a.WorkspaceID).connectedAt.After(since) { // it says again what it knows
			continue
		}
		s.recordRefusal(ctx, *a.WorkspaceID, a, agyNoTurn)
	}
}

// neverBegan: the present harness of an Antigravity agent has begun no turn in time (noteAgyTurns).
func neverBegan(a store.AgentWorktree) bool { return deref(a.StartRefusal) == agyNoTurn }

// hasShownLife: the agent's present harness has sent a hook. A crash may leave the last word of the one before,
// which its daemon says again when it connects.
func (s *Service) hasShownLife(a store.AgentWorktree) bool {
	e, ok := s.activity.entryOf(a)
	return ok && e.state != apigen.AgentActivityStateEnded.String() && e.command == deref(a.CommandID)
}

// agyRuns takes noteAgyTurns' word back from the locked row, as a hook of this command has come.
func (s *Service) agyRuns(a *store.AgentWorktree, commandID string) {
	if deref(a.StartRefusal) != agyNoTurn || deref(a.CommandID) != commandID {
		return
	}
	a.StartRefusal, a.StartRefusedAt = nil, nil
	s.mu.Lock()
	delete(s.lastRefusal, a.ID)
	s.mu.Unlock()
}
