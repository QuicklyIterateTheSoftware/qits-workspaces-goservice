package agents_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

type fakeHandovers struct {
	text string
	err  error
}

func (f fakeHandovers) LastAnswer(context.Context, uuid.UUID, string) (string, error) {
	return f.text, f.err
}

type storeHandovers struct {
	reads transcripthost.Reads
}

func (h storeHandovers) LastAnswer(ctx context.Context, agentID uuid.UUID, sessionID string) (string, error) {
	arch, err := h.reads.AgentArchive(ctx, agentID)
	if err != nil {
		return "", err
	}
	if sessionID != "" {
		ans, err := arch.LastAnswer(ctx, sessionID)
		if err != nil {
			return "", err
		}
		if ans.Text != nil && strings.TrimSpace(*ans.Text) != "" {
			return *ans.Text, nil
		}
	}
	sessions, err := arch.Sessions(ctx)
	if err != nil || len(sessions) == 0 {
		return "", err
	}
	ans, err := arch.LastAnswer(ctx, sessions[len(sessions)-1].SessionID)
	if err != nil || ans.Text == nil {
		return "", err
	}
	return *ans.Text, nil
}

func TestAdhocHarnessTransitionCapturesHandoverAndSpawnsReplacementInSameWorkspace(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)

	// Wire a real transcripthost.Store with a structured assistant handover message.
	ts, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldID := uuid.MustParse(r.a.AgentID)
	const sessID = "sess-handover-1"
	r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) {
		a.SessionID = ptr(sessID)
		a.EntityID = ptr("qits-42")
		a.TicketID = ptr("qits-42")
	})
	if _, err := r.db.Exec(context.Background(), `update agent_worktree set admin_agent = true where id = $1`, oldID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.q.InsertStandingClaim(context.Background(), store.InsertStandingClaimParams{
		ID:          uuid.Must(uuid.NewV7()),
		AgentID:     oldID,
		EntityID:    ptr("qits-42"),
		QualifiedID: "qits-42",
		Archetype:   "TICKET",
		Title:       "Fix widget",
		ClaimedAt:   time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	const handoverBody = "## Handover\n- Task: qits-42\n- Branch: external/fox-widget\n- Next: run tests"
	jsonl := `{"type":"user","message":{"content":"handover prompt"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-12-30T10:00:00Z","message":{"content":[{"type":"text","text":"` +
		strings.ReplaceAll(handoverBody, "\n", `\n`) + `"}]}}` + "\n"
	if _, err := ts.Append(oldID, sessID, "main", 0, jsonl); err != nil {
		t.Fatal(err)
	}
	r.svc.Handovers = storeHandovers{reads: transcripthost.Reads{Queries: r.q, Store: ts}}

	// Start manual transition CLAUDE -> AGY.
	v, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "trying AGY", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusHandover ||
		v.Transition.TargetHarness != apigen.AgentHarnessAgy || v.Transition.Automatic {
		t.Fatalf("unexpected transition state: %+v", v.Transition)
	}

	// Pass delivers handover prompt.
	r.pass()
	turns := r.daemon.turns()
	if len(turns) != 1 || !strings.Contains(turns[0], "transitioning to a new agent on AGY") {
		t.Fatalf("handover prompt = %q", turns)
	}

	// Agent runs handover turn and finishes.
	r.works()
	r.pass()
	r.ends()
	r.pass()

	// Old agent is removed; workspace is STILL ACTIVE (replacement kept it alive!).
	oldRow := r.row(r.a.AgentID)
	if oldRow.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("old agent state = %s, want REMOVED", oldRow.State)
	}
	w := r.workspace(r.a.Workspace.ID)
	if w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("workspace status = %s, want ACTIVE", w.Status)
	}

	// Old agent's view still exposes COMPLETED transition with persisted handover and replacementAgentId.
	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.Transition == nil || oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.Handover != handoverBody || oldView.Transition.ReplacementAgentID == "" {
		t.Fatalf("old agent transition = %+v", oldView.Transition)
	}

	// Verify replacement agent in same workspace with AGY harness, admin flag, claims, and handover in PendingText.
	replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)
	replRow := r.row(replID.String())
	if replRow.State != apigen.AgentStateActive.String() || replRow.Harness != apigen.AgentHarnessAgy.String() ||
		replRow.WorkspaceID == nil || *replRow.WorkspaceID != r.a.Workspace.ID || !replRow.AdminAgent ||
		deref(replRow.ProjectSlug) != "qits" || deref(replRow.EntityID) != "qits-42" {
		t.Fatalf("unexpected replacement row: %+v", replRow)
	}
	// Verify replacement agent received the persisted handover (either still pending or already delivered to daemon).
	allTurns := r.daemon.turns()
	delivered := false
	for _, turn := range allTurns {
		if strings.Contains(turn, handoverBody) {
			delivered = true
			break
		}
	}
	if !delivered && !strings.Contains(deref(replRow.PendingText), handoverBody) {
		t.Fatalf("replacement did not receive handover %q; PendingText=%q, turns=%q", handoverBody, deref(replRow.PendingText), allTurns)
	}
	claims, err := r.q.ListOpenStandingClaimsByAgent(context.Background(), replID)
	if err != nil || len(claims) != 1 || claims[0].QualifiedID != "qits-42" {
		t.Fatalf("replacement claims = %+v, err = %v", claims, err)
	}
}

func TestAdhocHandoverOnlyDecommissionPreservesHandover(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Preserved handover summary for leader."}

	// Omit targetHarness (nil) -> handover-only decommission.
	v, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", nil, "all throttled", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || !v.Transition.TargetHarness.IsZero() {
		t.Fatalf("transition = %+v", v.Transition)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldID := uuid.MustParse(r.a.AgentID)
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("state = %s, want REMOVED", row.State)
	}
	// Workspace removed since it was the last agent, yet handover survives in Postgres.
	if w := r.workspace(r.a.Workspace.ID); w.Status != apigen.WorkspaceStatusAbandoned.String() {
		t.Fatalf("workspace status = %s, want ABANDONED", w.Status)
	}
	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.Transition == nil || oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.Handover != "Preserved handover summary for leader." || oldView.Transition.ReplacementAgentID != "" {
		t.Fatalf("transition = %+v", oldView.Transition)
	}
}

func TestAdhocInPlaceTransitionUsesWholeFalseAndDecommissionUsesWholeTrue(t *testing.T) {
	// 1. In-place harness transition (targetHarness != nil): daemon must receive whole=false
	// on both cleanup-check and DELETE so base clones / sibling dirs do not block replacement (qits-6030).
	r := newResolving(t)
	r.svc.Handovers = fakeHandovers{text: "Clean own worktree handover."}
	var checkQueries, deleteQueries []string
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case strings.HasSuffix(c.path, "/cleanup-check"):
			checkQueries = append(checkQueries, c.query)
			if c.query != "whole=false" {
				// Simulate dirty base clones / ../build dirs that would fail whole=true.
				return answer(200, leftCheck), nil
			}
			return answer(200, resolvedCheck), nil
		case c.method == http.MethodDelete && strings.HasPrefix(c.path, "agent-worktrees/"):
			deleteQueries = append(deleteQueries, c.query)
			if c.query != "whole=false" {
				return answer(409, leftCheck), nil
			}
			return answer(200, `{}`), nil
		case c.body["messageId"] != nil:
			return answer(200, r.message.Load().(string)), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(context.Background(), uuid.MustParse(r.a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if oldView.Transition == nil || oldView.Transition.Status != apigen.AgentTransitionStatusCompleted {
		t.Fatalf("in-place transition = %+v, want COMPLETED (checkQueries=%v, deleteQueries=%v)", oldView.Transition, checkQueries, deleteQueries)
	}
	if len(checkQueries) == 0 || checkQueries[0] != "whole=false" {
		t.Fatalf("cleanup-check queries = %v, want [whole=false]", checkQueries)
	}
	if len(deleteQueries) == 0 || deleteQueries[0] != "whole=false" {
		t.Fatalf("DELETE queries = %v, want [whole=false]", deleteQueries)
	}

	// 2. Handover-only decommission (targetHarness == nil, last agent in workspace):
	// daemon must still receive whole=true because the workspace ends with this agent.
	r2 := newResolving(t)
	r2.svc.Handovers = fakeHandovers{text: "Decommission handover."}
	var decommChecks []string
	r2.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case strings.HasSuffix(c.path, "/cleanup-check"):
			decommChecks = append(decommChecks, c.query)
			return answer(200, resolvedCheck), nil
		case c.body["messageId"] != nil:
			return answer(200, r2.message.Load().(string)), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})
	if _, err := r2.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", nil, "all throttled", "alice"); err != nil {
		t.Fatal(err)
	}
	r2.pass()
	r2.works()
	r2.ends()
	r2.pass()
	if len(decommChecks) == 0 || decommChecks[0] != "whole=true" {
		t.Fatalf("decommission cleanup-check queries = %v, want [whole=true]", decommChecks)
	}
}

func TestAdhocTransitionLeftoverWorkNudgesOnceThenCompletesOrFails(t *testing.T) {
	// Case 1: First handover turn ends with leftover work (e.g. interrupted mid-turn) -> nudged once;
	// agent cleans up on the retry turn and transition completes (qits-6030).
	r := newResolving(t)
	r.check.Store(leftCheck)
	r.svc.Handovers = fakeHandovers{text: "Final handover after cleanup."}

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	// Still HANDOVER (not FAILED), and a nudge turn naming the leftover work was queued/delivered.
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusHandover {
		t.Fatalf("after first leftover check: transition = %+v, want HANDOVER", v.Transition)
	}
	r.pass()
	turns := r.daemon.turns()
	if len(turns) < 2 || !strings.Contains(turns[len(turns)-1], "uncommitted changes") {
		t.Fatalf("expected leftover-work nudge turn, got turns=%q", turns)
	}

	// Agent finishes cleaning up on the nudge turn -> transition completes.
	r.works()
	r.check.Store(resolvedCheck)
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(context.Background(), uuid.MustParse(r.a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.Handover != "Final handover after cleanup." {
		t.Fatalf("after cleanup retry: state=%s transition=%+v", oldView.State, oldView.Transition)
	}

	// Case 2: Work is STILL left over after the nudge turn -> transition fails and agent stays ACTIVE.
	r2 := newResolving(t)
	r2.check.Store(leftCheck)

	if _, err := r2.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
		t.Fatal(err)
	}
	r2.pass()
	r2.works()
	r2.ends()
	r2.pass() // queues nudge
	r2.pass() // delivers nudge
	r2.works()
	r2.ends()
	r2.pass() // still dirty -> FAILED

	if row := r2.row(r2.a.AgentID); row.State != apigen.AgentStateActive.String() {
		t.Fatalf("agent should stay ACTIVE when work is left over after nudge")
	}
	v2 := r2.adhocOf(r2.a.AgentID)
	if v2.Transition == nil || v2.Transition.Status != apigen.AgentTransitionStatusFailed || !strings.Contains(v2.Transition.FailureReason, "uncommitted changes") {
		t.Fatalf("transition = %+v", v2.Transition)
	}
}

func TestAdhocTransitionCancelDuringHandover(t *testing.T) {
	r := newResolving(t)
	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
		t.Fatal(err)
	}
	// Cancel before prompt is even heard: prompt is withdrawn cleanly.
	v, err := r.svc.CancelAdhocTransition(context.Background(), agents.AdhocPerson(alice), "fox")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusCancelled {
		t.Fatalf("transition = %+v", v.Transition)
	}
	if row := r.row(r.a.AgentID); row.PendingText != nil && !strings.Contains(*row.PendingText, "The harness transition is called off") {
		t.Fatalf("unexpected PendingText after cancel: %q", *row.PendingText)
	}
	// Can start a new transition after cancellation.
	v2, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "retry", "alice")
	if err != nil || v2.Transition == nil || v2.Transition.Status != apigen.AgentTransitionStatusHandover {
		t.Fatalf("restart after cancel: v=%+v err=%v", v2, err)
	}
}

func TestWeeklyQuotaSweepTransitionsIdleAdhocAgentAndRespectsCancel(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Auto-handover from quota sweep."}

	var available atomic.Value
	available.Store(`{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[` +
		`{"harness":"CLAUDE","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":true,"authDetail":"","probeFailed":false,"probeDetail":""},` +
		`{"harness":"AGY","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":true,"authDetail":"","probeFailed":false,"probeDetail":""}]}`)
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case c.path == "agents/available":
			return answer(200, available.Load().(string)), nil
		case strings.HasSuffix(c.path, "/cleanup-check"):
			return answer(200, r.check.Load().(string)), nil
		case c.body["messageId"] != nil:
			return answer(200, r.message.Load().(string)), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	// Below threshold (97.0% exactly) -> no sweep trigger.
	if _, err := r.q.InsertProviderQuota(context.Background(), store.InsertProviderQuotaParams{
		Harness:     apigen.AgentHarnessClaude.String(),
		QuotaGroup:  "",
		QuotaWindow: apigen.QuotaWindowWeekly.String(),
		UsedPercent: 97.0,
		ResetsAt:    ptr(now.Add(5 * time.Hour)),
		ReportedAt:  now,
		SessionID:   "s1",
		AgentID:     uuid.MustParse(r.a.AgentID),
	}); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if v := r.adhocOf(r.a.AgentID); v.Transition != nil {
		t.Fatalf("triggered at 97.0%%: %+v", v.Transition)
	}

	// Above 97% (98%) but reset <= 1h away -> no sweep trigger.
	if err := r.q.UpdateProviderQuota(context.Background(), store.UpdateProviderQuotaParams{
		UsedPercent: 98.0,
		ResetsAt:    ptr(now.Add(45 * time.Minute)),
		ReportedAt:  now,
		SessionID:   "s1",
		AgentID:     uuid.MustParse(r.a.AgentID),
		Harness:     apigen.AgentHarnessClaude.String(),
		QuotaGroup:  "",
		QuotaWindow: apigen.QuotaWindowWeekly.String(),
	}); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if v := r.adhocOf(r.a.AgentID); v.Transition != nil {
		t.Fatalf("triggered with reset <1h away: %+v", v.Transition)
	}

	// Above 97% and reset > 1h away, but agent is BUSY -> no sweep trigger.
	if err := r.q.UpdateProviderQuota(context.Background(), store.UpdateProviderQuotaParams{
		UsedPercent: 98.5,
		ResetsAt:    ptr(now.Add(4 * time.Hour)),
		ReportedAt:  now,
		SessionID:   "s1",
		AgentID:     uuid.MustParse(r.a.AgentID),
		Harness:     apigen.AgentHarnessClaude.String(),
		QuotaGroup:  "",
		QuotaWindow: apigen.QuotaWindowWeekly.String(),
	}); err != nil {
		t.Fatal(err)
	}
	r.works()
	r.pass()
	if v := r.adhocOf(r.a.AgentID); v.Transition != nil {
		t.Fatalf("triggered while BUSY: %+v", v.Transition)
	}

	// Agent becomes idle -> sweep triggers automatic cancelable transition to AGY!
	r.ends()
	r.pass()
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || !v.Transition.Automatic || v.Transition.Status != apigen.AgentTransitionStatusHandover ||
		v.Transition.TargetHarness != apigen.AgentHarnessAgy {
		t.Fatalf("expected automatic transition to AGY, got %+v", v.Transition)
	}

	// Leader cancels the automatic transition -> subsequent passes do NOT re-trigger it!
	if _, err := r.svc.CancelAdhocTransition(context.Background(), agents.AdhocPerson(alice), "fox"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	v = r.adhocOf(r.a.AgentID)
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusCancelled {
		t.Fatalf("expected CANCELLED to stay cancelled, got %+v", v.Transition)
	}
}

func TestWeeklyQuotaSweepFallsBackToHandoverOnlyWhenAllHarnessesThrottled(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "All harnesses throttled handover."}

	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case c.path == "agents/available":
			// AGY is NOT authenticated.
			return answer(200, `{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[`+
				`{"harness":"CLAUDE","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":true,"authDetail":"","probeFailed":false,"probeDetail":""},`+
				`{"harness":"AGY","harnessVersion":"1","models":[],"modelsEnumerated":false,"effortSupported":false,"effortLevels":[],"authenticated":false,"authDetail":"not signed in","probeFailed":false,"probeDetail":""}]}`), nil
		case strings.HasSuffix(c.path, "/cleanup-check"):
			return answer(200, r.check.Load().(string)), nil
		case c.body["messageId"] != nil:
			return answer(200, r.message.Load().(string)), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})

	now := time.Now().UTC().Truncate(time.Microsecond)
	if _, err := r.q.InsertProviderQuota(context.Background(), store.InsertProviderQuotaParams{
		Harness:     apigen.AgentHarnessClaude.String(),
		QuotaGroup:  "",
		QuotaWindow: apigen.QuotaWindowWeekly.String(),
		UsedPercent: 98.2,
		ResetsAt:    ptr(now.Add(6 * time.Hour)),
		ReportedAt:  now,
		SessionID:   "s1",
		AgentID:     uuid.MustParse(r.a.AgentID),
	}); err != nil {
		t.Fatal(err)
	}

	r.pass()
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || !v.Transition.Automatic || !v.Transition.TargetHarness.IsZero() ||
		v.Transition.Status != apigen.AgentTransitionStatusHandover {
		t.Fatalf("expected automatic handover-only decommission, got %+v", v.Transition)
	}

	// Complete handover turn -> old agent removed, handover preserved!
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(context.Background(), uuid.MustParse(r.a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.Handover != "All harnesses throttled handover." ||
		oldView.Transition.ReplacementAgentID != "" {
		t.Fatalf("unexpected final state: %+v, transition=%+v", oldView.State, oldView.Transition)
	}
}

func TestAdhocTransitionWaitsForTranscriptToSettleBeforeCapturingHandover(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)

	now := time.Now().UTC().Add(time.Second).Truncate(time.Second)
	setClock := func(at time.Time) {
		r.svc.SetClock(func() time.Time { return at })
	}
	setClock(now)
	r.svc.HandoverSettle = 5 * time.Second

	ts, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	oldID := uuid.MustParse(r.a.AgentID)
	const sessID = "session-1"
	r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) {
		a.SessionID = ptr(sessID)
	})
	r.svc.Handovers = storeHandovers{reads: transcripthost.Reads{Queries: r.q, Store: ts}}

	// Initially only the intermediate message before the final tool call has been shipped.
	initial := `{"type":"user","message":{"content":"handover prompt"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-12-30T18:05:59Z","message":{"content":[{"type":"text","text":"Deleting the scratch copy."}]}}` + "\n"
	appended, err := ts.Append(oldID, sessID, "main", 0, initial)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	if turns := r.daemon.turns(); len(turns) != 1 || r.row(r.a.AgentID).PendingText != nil {
		t.Fatalf("after first pass: turns=%d PendingText=%v, want handover prompt delivered", len(turns), r.row(r.a.AgentID).PendingText)
	}
	r.works()
	r.ends()

	// First pass claims REPLACING, reads stale intermediate text, and waits for TranscriptShipper to settle.
	r.pass()
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusReplacing || v.Transition.Handover != "" {
		t.Fatalf("at t=0s: expected REPLACING with uncaptured handover, got %+v", v.Transition)
	}

	// At t=4s, TranscriptShipper flushes the final structured handover chunk!
	now = now.Add(4 * time.Second)
	setClock(now)
	const finalHandover = "## Handover\n1. Task: qits-6034\n2. Branch: external/fox-done"
	finalLine := `{"type":"assistant","timestamp":"2026-12-30T18:06:03Z","message":{"content":[{"type":"text","text":"` +
		strings.ReplaceAll(finalHandover, "\n", `\n`) + `"}]}}` + "\n"
	if _, err := ts.Append(oldID, sessID, "main", appended.Size, finalLine); err != nil {
		t.Fatal(err)
	}
	r.pass()
	// Still waiting for the 1.5s quiet window after the new chunk arrived at t=4s (ready at t=5.5s).
	if v := r.adhocOf(r.a.AgentID); v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusReplacing {
		t.Fatalf("at t=4s: expected REPLACING during quiet window, got %+v", v.Transition)
	}

	// At t=6s (past both minWait=5s and quietWait=1.5s after last chunk), capture completes!
	now = now.Add(2 * time.Second)
	setClock(now)
	r.pass()

	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted {
		t.Fatalf("at t=6s: state=%s transition=%+v", oldView.State, oldView.Transition)
	}
	if !strings.Contains(oldView.Transition.Handover, finalHandover) {
		t.Fatalf("captured handover = %q, want to contain %q", oldView.Transition.Handover, finalHandover)
	}

	// Replacement agent received both the complete final handover and the old agent/session transcript hint.
	replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)
	replRow := r.row(replID.String())
	allTurns := r.daemon.turns()
	var seed string
	for _, turn := range allTurns {
		if strings.Contains(turn, "You are replacing ad-hoc agent") {
			seed = turn
		}
	}
	if seed == "" {
		seed = deref(replRow.PendingText)
	}
	wantHint := "qits agents transcript " + oldID.String() + " " + sessID
	if !strings.Contains(seed, finalHandover) || !strings.Contains(seed, wantHint) {
		t.Fatalf("replacement seed = %q, want handover %q and hint %q", seed, finalHandover, wantHint)
	}
}

func TestAdhocTransitionReassignsOpenWorkItemsBeforeRemovingOldAgent(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Handover with open work items."}

	oldID := uuid.MustParse(r.a.AgentID)
	var oldStateAtReassign []apigen.AgentState
	r.projects.set(func(p *fakeProjects) {
		p.assigned = map[string][]agents.WorkItem{
			"fox": {
				{ID: uuid.NewString(), QualifiedID: "qits-7001", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
				{ID: uuid.NewString(), QualifiedID: "qits-7002", Status: "REPORTED", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox")}, // legacy name-only assignment
				{ID: uuid.NewString(), QualifiedID: "qits-7003", Status: "VERIFIED", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
				{ID: uuid.NewString(), QualifiedID: "qits-7004", Status: "DONE", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
				{ID: uuid.NewString(), QualifiedID: "qits-7005", Status: "DROPPED", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
			},
		}
		p.onReassign = func(c reassignCall) error {
			// Verify old agent is STILL ACTIVE in Postgres when reassignment happens (before AgentRemoved!).
			v, err := r.svc.Get(context.Background(), oldID)
			if err != nil {
				return err
			}
			oldStateAtReassign = append(oldStateAtReassign, v.State)
			return nil
		}
	})

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted {
		t.Fatalf("old state=%s transition=%+v", oldView.State, oldView.Transition)
	}
	replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)

	calls := r.projects.reassignments()
	if len(calls) != 2 {
		t.Fatalf("reassigned %d items (%+v), want 2 open items only", len(calls), calls)
	}
	if calls[0].ref != "qits-7001" || calls[0].fromAgentID != oldID || !calls[0].fromHasID || calls[0].toAgentID != replID {
		t.Fatalf("call[0] = %+v", calls[0])
	}
	if calls[1].ref != "qits-7002" || calls[1].fromName != "fox" || calls[1].fromHasID || calls[1].toAgentID != replID {
		t.Fatalf("call[1] = %+v", calls[1])
	}
	for i, st := range oldStateAtReassign {
		if st != apigen.AgentStateActive {
			t.Fatalf("old agent state at reassign[%d] = %s, want ACTIVE (must transfer before removing old)", i, st)
		}
	}
}

func TestAdhocTransitionRetriesTransientWorkTransferError(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Handover retry test."}

	oldID := uuid.MustParse(r.a.AgentID)
	r.projects.set(func(p *fakeProjects) {
		p.assigned = map[string][]agents.WorkItem{
			"fox": {
				{ID: uuid.NewString(), QualifiedID: "qits-7010", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
			},
		}
		p.reassignErr = errors.New("qits-projects answered 503: try again")
	})

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()

	// First finish pass creates replacement, fails transfer -> keeps old ACTIVE in REPLACING (does not remove!).
	r.pass()
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusReplacing || v.Transition.ReplacementAgentID == "" {
		t.Fatalf("after failed transfer: expected REPLACING with replacement created, got %+v", v.Transition)
	}
	firstReplID := v.Transition.ReplacementAgentID
	if oldView, err := r.svc.Get(context.Background(), oldID); err != nil || oldView.State != apigen.AgentStateActive {
		t.Fatalf("old agent should remain ACTIVE while transfer retries, got %+v (err=%v)", oldView.State, err)
	}

	// Clear transient error and run next pass -> transfers to SAME replacement and completes!
	r.projects.set(func(p *fakeProjects) { p.reassignErr = nil })
	r.pass()

	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.ReplacementAgentID != firstReplID {
		t.Fatalf("after retry: state=%s transition=%+v (want repl=%s)", oldView.State, oldView.Transition, firstReplID)
	}
	calls := r.projects.reassignments()
	if len(calls) != 1 || calls[0].ref != "qits-7010" || calls[0].toAgentID.String() != firstReplID {
		t.Fatalf("reassignments = %+v", calls)
	}
}

func TestAdhocHandoverOnlyDecommissionDoesNotReassignWork(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Handover-only decommission."}

	oldID := uuid.MustParse(r.a.AgentID)
	r.projects.set(func(p *fakeProjects) {
		p.assigned = map[string][]agents.WorkItem{
			"fox": {
				{ID: uuid.NewString(), QualifiedID: "qits-7020", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits",
					Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
			},
		}
	})

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", nil, "decommission", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(context.Background(), oldID)
	if err != nil {
		t.Fatal(err)
	}
	if oldView.State != apigen.AgentStateRemoved || oldView.Transition == nil ||
		oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
		oldView.Transition.ReplacementAgentID != "" {
		t.Fatalf("unexpected decommission result: state=%s transition=%+v", oldView.State, oldView.Transition)
	}
	if calls := r.projects.reassignments(); len(calls) != 0 {
		t.Fatalf("handover-only decommission should not reassign work, got %+v", calls)
	}
}
