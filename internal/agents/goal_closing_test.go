package agents_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ending or closing Claude Code agents unconditionally clear their active /goal and receive no new goals (qits-5987).
func TestClosingAgentsClearActiveGoalAndSuppressNewGoals(t *testing.T) {
	t.Run("adhoc resolving removal", func(t *testing.T) {
		g := newGoalsOf(t, false, false)
		g.h.set(func(h *harness) { h.clear = "CLEARED" })
		g.has(item("qits-1", "IMPLEMENTING"))
		text := g.want(1)
		// Item is NOT paused — normally endGoals would keep the goal.
		g.turn()
		g.passes()
		if got := g.clearedGoals(); len(got) != 0 {
			t.Fatalf("cleared non-paused goal before closing: %q", got)
		}
		// Mark the ad-hoc agent as resolving removal.
		now := time.Now().Truncate(time.Microsecond)
		if err := g.q.SetAdhocRemoval(context.Background(), store.SetAdhocRemovalParams{
			ID: uuid.MustParse(g.id), AskedAt: &now, AskedBy: ptr("alice"), Prompt: ptr("resolve now"),
		}); err != nil {
			t.Fatal(err)
		}
		g.passes()
		if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
			t.Fatalf("cleared %q, want %q", got, []string{text})
		}
		// No new goal is sent while resolving removal.
		g.rests(time.Hour)
		g.passes()
		g.want(1)
	})

	t.Run("adhoc transitioning", func(t *testing.T) {
		g := newGoalsOf(t, false, false)
		g.h.set(func(h *harness) { h.clear = "CLEARED" })
		g.has(item("qits-1", "IMPLEMENTING"))
		text := g.want(1)
		now := time.Now().Truncate(time.Microsecond)
		if _, err := g.q.UpsertAgentTransition(context.Background(), store.UpsertAgentTransitionParams{
			SourceAgentID: uuid.MustParse(g.id),
			TargetHarness: ptr(apigen.AgentHarnessAgy.String()),
			RequestedBy:   "alice",
			Prompt:        "handover prompt",
			RequestedAt:   now,
		}); err != nil {
			t.Fatal(err)
		}
		g.passes()
		if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
			t.Fatalf("cleared %q, want %q", got, []string{text})
		}
		// No new goal is sent while transitioning.
		g.rests(time.Hour)
		g.passes()
		g.want(1)
	})

	t.Run("ending worker", func(t *testing.T) {
		g := newGoalsOf(t, true, false)
		g.h.set(func(h *harness) { h.clear = "CLEARED" })
		g.has(item("qits-1", "IMPLEMENTING"))
		text := g.want(1)
		// Turn the standing agent into a worker row in ENDING state (workers have project_slug = null).
		now := time.Now().Truncate(time.Microsecond)
		if _, err := g.db.Exec(context.Background(), `update agent_worktree set kind = 'WORKER', project_slug = null where id = $1`, g.id); err != nil {
			t.Fatal(err)
		}
		if _, err := g.q.InsertWorker(context.Background(), store.InsertWorkerParams{
			AgentID: uuid.MustParse(g.id), CreatedAt: now, CreatedBy: "test",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := g.db.Exec(context.Background(), `update worker set workspace_id = $3, working_at = $2, ending_at = $2, ending_by = 'test' where agent_id = $1`, g.id, now, *g.row(g.id).WorkspaceID); err != nil {
			t.Fatal(err)
		}
		g.passes()
		if got := g.clearedGoals(); !slices.Equal(got, []string{text}) {
			t.Fatalf("cleared %q, want %q", got, []string{text})
		}
		// Suppresses sendGoals while ENDING.
		g.rests(time.Hour)
		g.passes()
		g.want(1)
	})
}

// Antigravity closing/handover prompts include an explicit cancel-goal instruction (qits-5987).
func TestAgyHandoverPromptIncludesCancelGoalInstruction(t *testing.T) {
	r := newResolving(t)
	r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })

	// Ad-hoc transition handover prompt on AGY includes cancel-goal instruction.
	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessClaude.String()), "switching", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	turns := r.daemon.turns()
	if len(turns) != 1 || !strings.Contains(turns[0], "cancel it (do not complete it)") {
		t.Fatalf("AGY handover turn = %q, want cancel-goal instruction", turns)
	}
}
