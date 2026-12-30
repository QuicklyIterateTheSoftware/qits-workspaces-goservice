package agents

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Whether an agent's harness was stopped in the middle of a turn (turn_open, qits-5925). Claude Code resumes such a
// session and waits at its prompt. The daemon puts the first prompt of the agent's surface before every start, so a
// worker or a dispatched agent goes on by that. The surfaces of a project's own agents, such as the desk, have none:
// this service tells them.
//
// waiting_since cannot say it: a container that stops ends the harness, which is reported as a wait for input, and a
// crash clears it. The activity in memory goes with the daemon's connection.

// cutShort: the agent resumes a session on Claude Code that was in a turn, and nobody but this service tells it to go on.
// A person leads a refinement session.
func cutShort(a store.AgentWorktree) bool {
	return a.TurnOpen && isProject(a) && deref(a.TokenKind) != kindRefinement && a.Harness == apigen.AgentHarnessClaude.String() &&
		nonBlank(a.SessionID) != nil
}

// turnTold is what a frame of commandID, sent at when, tells of the agent's turn; told is false when that is nothing. A
// turn that ended with work in the background is open. The end of a harness says nothing: it may have been in a turn.
func turnTold(a store.AgentWorktree, awaitingInput *bool, hookEvent, commandID string, when time.Time) (open, told bool) {
	if awaitingInput == nil || endsHarness(hookEvent) {
		return false, false
	}
	if a.StartedAt != nil && when.Before(*a.StartedAt) && commandID != deref(a.CommandID) {
		return false, false // the last word of the harness before, which its daemon says again
	}
	return !*awaitingInput, true
}

// setTurnOpen writes it for the locked row.
func setTurnOpen(ctx context.Context, q *store.Queries, a *store.AgentWorktree, open bool) error {
	if a.TurnOpen == open {
		return nil
	}
	a.TurnOpen = open
	return q.SetAgentTurnOpen(ctx, store.SetAgentTurnOpenParams{ID: a.ID, TurnOpen: open})
}
