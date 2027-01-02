package agents_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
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
	adminClaims := &auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: alice},
		Groups:           []string{auth.RoleAdmin},
	}
	v, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), adminClaims, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "trying AGY", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusHandover ||
		v.Transition.TargetHarness != apigen.AgentHarnessAgy ||
		v.Transition.TargetID != "harness:AGY" ||
		v.Transition.TargetLabel != "Antigravity" ||
		v.Transition.TargetKind != apigen.TransitionTargetKindHarness ||
		v.Transition.TargetAdmin == nil || !*v.Transition.TargetAdmin ||
		v.Transition.Automatic {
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

	// Omit target -> handover-only decommission.
	v, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.TransitionTargetRequest{}, "all throttled", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || !v.Transition.TargetHarness.IsZero() || v.Transition.TargetID != "" || v.Transition.TargetLabel != "" || !v.Transition.TargetKind.IsZero() || v.Transition.TargetAdmin != nil {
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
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
	if _, err := r2.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.TransitionTargetRequest{}, "all throttled", "alice"); err != nil {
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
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

	if _, err := r2.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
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
	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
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
	if row := r.row(r.a.AgentID); row.PendingText != nil && !strings.Contains(*row.PendingText, "The transition is called off") {
		t.Fatalf("unexpected PendingText after cancel: %q", *row.PendingText)
	}
	// Can start a new transition after cancellation.
	v2, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "retry", "alice")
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "quota", "alice"); err != nil {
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

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), nil, "fox", agents.TransitionTargetRequest{}, "decommission", "alice"); err != nil {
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

func personClaims(sub string, roles ...string) *auth.Claims {
	return &auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: sub},
		CredentialType:   "cli",
		Groups:           roles,
	}
}

func adminAgentClaims(sub string) *auth.Claims {
	return &auth.Claims{
		RegisteredClaims: jwt.RegisteredClaims{Subject: sub},
		ContextKind:      "workspace-admin",
		Groups:           []string{"qits:agent", "qits:admin-agent"},
	}
}

func targetIDs(targets []apigen.AgentTransitionTarget) []string {
	out := make([]string, len(targets))
	for i, tgt := range targets {
		out[i] = tgt.ID
	}
	return out
}

func assertRefusalCode(t *testing.T, err error, wantStatus int, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected refusal %d %s, got nil", wantStatus, wantCode)
	}
	r, ok := lifecycle.AsRefusal(err)
	if !ok || r.Status != wantStatus || r.Code != wantCode {
		t.Fatalf("err = %v, want refusal %d %s", err, wantStatus, wantCode)
	}
}

func TestListAdhocTransitionTargets(t *testing.T) {
	ctx := context.Background()
	adminPerson := personClaims(alice, auth.RoleAdmin)
	normalPerson := personClaims(alice, "qits:desk")

	t.Run("normal and admin local agents with person and admin-agent callers", func(t *testing.T) {
		r := newResolving(t)

		// Normal local agent + qits:admin person -> harness:AGY, bearer:ADMIN.
		targets, err := r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 2 || got[0] != "harness:AGY" || got[1] != "bearer:ADMIN" {
			t.Fatalf("normal local + admin person = %v", got)
		}
		if targets[0].Label != "Antigravity" || targets[0].Kind != apigen.TransitionTargetKindHarness ||
			targets[1].Label != "Admin" || targets[1].Kind != apigen.TransitionTargetKindBearer {
			t.Fatalf("unexpected target metadata: %+v", targets)
		}

		// Normal local agent + non-admin person -> harness:AGY only (no bearer:ADMIN).
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), normalPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "harness:AGY" {
			t.Fatalf("normal local + non-admin person = %v", got)
		}

		// Create a sibling admin agent in the same workspace.
		boss, err := r.svc.CreateAdhoc(ctx, agents.AdhocRequest{
			Caller:    agents.AdhocPerson(alice),
			By:        "alice",
			ProjectID: "qits",
			Name:      "boss",
			Workspace: r.a.Workspace.WorkspaceID,
			Harness:   apigen.AgentHarnessAgy.String(),
			Admin:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		bossCaller := adminCallerOf(t, r.env, boss)
		bossClaims := adminAgentClaims(*r.row(boss.AgentID).CommissionedTokenSubject)

		// Admin local agent + qits:admin person -> harness:CLAUDE, bearer:NORMAL.
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "boss")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 2 || got[0] != "harness:CLAUDE" || got[1] != "bearer:NORMAL" {
			t.Fatalf("admin local + admin person = %v", got)
		}

		// Admin local agent + demoted non-admin person -> empty slice [].
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), normalPerson, "boss")
		if err != nil {
			t.Fatal(err)
		}
		if targets == nil || len(targets) != 0 {
			t.Fatalf("admin local + demoted person = %#v, want non-nil empty slice", targets)
		}

		// Admin agent querying sibling normal agent -> harness:AGY only (never bearer:ADMIN).
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, bossCaller, bossClaims, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "harness:AGY" {
			t.Fatalf("admin agent on sibling normal = %v", got)
		}

		// Admin agent querying itself -> empty slice [].
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, bossCaller, bossClaims, "boss")
		if err != nil {
			t.Fatal(err)
		}
		if targets == nil || len(targets) != 0 {
			t.Fatalf("admin agent on itself = %#v, want empty", targets)
		}

		// Create another admin sibling so boss can query a sibling admin agent -> gets bearer:NORMAL.
		siblingAdmin, err := r.svc.CreateAdhoc(ctx, agents.AdhocRequest{
			Caller:    agents.AdhocPerson(alice),
			By:        "alice",
			ProjectID: "qits",
			Name:      "chief",
			Workspace: r.a.Workspace.WorkspaceID,
			Harness:   apigen.AgentHarnessClaude.String(),
			Admin:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, bossCaller, bossClaims, siblingAdmin.AgentID)
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 2 || got[0] != "harness:AGY" || got[1] != "bearer:NORMAL" {
			t.Fatalf("admin agent on sibling admin = %v", got)
		}
	})

	t.Run("node-hosted agent never offers bearer:ADMIN", func(t *testing.T) {
		r := newResolving(t)
		if _, err := r.db.Exec(ctx, `update workspace set home = 'nodes' where id = $1`, r.a.Workspace.ID); err != nil {
			t.Fatal(err)
		}
		targets, err := r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "harness:AGY" {
			t.Fatalf("node-hosted targets = %v, want [harness:AGY]", got)
		}
	})

	t.Run("daemon capabilities and AGY terms filter targets", func(t *testing.T) {
		r := newResolving(t)
		var avail atomic.Value
		// AGY signed out -> omitted.
		avail.Store(`{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[` +
			`{"harness":"CLAUDE","authenticated":true,"probeFailed":false},` +
			`{"harness":"AGY","authenticated":false,"probeFailed":false}]}`)
		r.daemon.on(func(c call) (*daemonhostAnswer, error) {
			if c.path == "agents/available" {
				return answer(200, avail.Load().(string)), nil
			}
			return answer(200, `{"harnessRunning":true}`), nil
		})
		targets, err := r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "bearer:ADMIN" {
			t.Fatalf("signed-out AGY targets = %v, want [bearer:ADMIN]", got)
		}

		// AGY probeFailed -> omitted.
		avail.Store(`{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[` +
			`{"harness":"CLAUDE","authenticated":true,"probeFailed":false},` +
			`{"harness":"AGY","authenticated":true,"probeFailed":true}]}`)
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "bearer:ADMIN" {
			t.Fatalf("probe-failed AGY targets = %v, want [bearer:ADMIN]", got)
		}

		// AGY healthy on daemon, but AgyTermsAccepted returns false -> omitted.
		avail.Store(`{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[` +
			`{"harness":"CLAUDE","authenticated":true,"probeFailed":false},` +
			`{"harness":"AGY","authenticated":true,"probeFailed":false}]}`)
		r.svc.AgyTermsAccepted = func(context.Context) bool { return false }
		targets, err = r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil {
			t.Fatal(err)
		}
		if got := targetIDs(targets); len(got) != 1 || got[0] != "bearer:ADMIN" {
			t.Fatalf("unaccepted AGY terms targets = %v, want [bearer:ADMIN]", got)
		}
	})

	t.Run("non-transitionable states return empty slice", func(t *testing.T) {
		// Stopped agent.
		r := newResolving(t)
		r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() })
		targets, err := r.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil || targets == nil || len(targets) != 0 {
			t.Fatalf("stopped: targets=%#v err=%v", targets, err)
		}

		// Waiting for quota.
		r2 := newResolving(t)
		if _, err := r2.db.Exec(ctx, `update agent_worktree set usage_limit_since = now() where id = $1`, r2.a.AgentID); err != nil {
			t.Fatal(err)
		}
		targets, err = r2.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil || targets == nil || len(targets) != 0 {
			t.Fatalf("quota-waiting: targets=%#v err=%v", targets, err)
		}

		// Resolving removal.
		r3 := newResolving(t)
		r3.ask()
		targets, err = r3.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil || targets == nil || len(targets) != 0 {
			t.Fatalf("resolving removal: targets=%#v err=%v", targets, err)
		}

		// Already transitioning.
		r4 := newResolving(t)
		if _, err := r4.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(true), "", "alice"); err != nil {
			t.Fatal(err)
		}
		targets, err = r4.svc.ListAdhocTransitionTargets(ctx, agents.AdhocPerson(alice), adminPerson, "fox")
		if err != nil || targets == nil || len(targets) != 0 {
			t.Fatalf("active transition: targets=%#v err=%v", targets, err)
		}
	})
}

func TestAdhocBearerTransitionsEndToEnd(t *testing.T) {
	ctx := context.Background()
	adminPerson := personClaims(alice, auth.RoleAdmin)

	for _, tc := range []struct {
		name           string
		startAdmin     bool
		targetAdmin    bool
		wantTargetID   string
		wantLabel      string
		wantPromptSub  string
		wantSeedChange string
	}{
		{
			name:           "Normal to Admin",
			startAdmin:     false,
			targetAdmin:    true,
			wantTargetID:   "bearer:ADMIN",
			wantLabel:      "Admin",
			wantPromptSub:  "transitioning to a new Admin agent (qits:admin-agent) on CLAUDE in this same workspace",
			wantSeedChange: "Normal -> Admin",
		},
		{
			name:           "Admin to Normal",
			startAdmin:     true,
			targetAdmin:    false,
			wantTargetID:   "bearer:NORMAL",
			wantLabel:      "Normal",
			wantPromptSub:  "transitioning to a new Normal agent (qits:agent) on CLAUDE in this same workspace",
			wantSeedChange: "Admin -> Normal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newResolving(t)
			r.check.Store(resolvedCheck)
			const handoverBody = "## Bearer handover\n- Carry on with qits-6212"
			r.svc.Handovers = fakeHandovers{text: handoverBody}
			oldID := uuid.MustParse(r.a.AgentID)

			if _, err := r.db.Exec(ctx, `update agent_worktree set admin_agent = $2 where id = $1`, oldID, tc.startAdmin); err != nil {
				t.Fatal(err)
			}
			if _, err := r.q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{
				ID:          uuid.Must(uuid.NewV7()),
				AgentID:     oldID,
				EntityID:    ptr("qits-6212"),
				QualifiedID: "qits-6212",
				Archetype:   "TICKET",
				Title:       "Transition targets",
				ClaimedAt:   time.Now().Add(-time.Minute),
			}); err != nil {
				t.Fatal(err)
			}
			r.projects.set(func(p *fakeProjects) {
				p.assigned = map[string][]agents.WorkItem{
					"fox": {
						{ID: uuid.NewString(), QualifiedID: "qits-6212", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits",
							Assignee: ptr("fox"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(oldID.String())},
					},
				}
			})

			v, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(tc.targetAdmin), "permission change", "alice")
			if err != nil {
				t.Fatal(err)
			}
			if v.Transition == nil ||
				v.Transition.Status != apigen.AgentTransitionStatusHandover ||
				v.Transition.TargetHarness != apigen.AgentHarnessClaude ||
				v.Transition.TargetID != tc.wantTargetID ||
				v.Transition.TargetLabel != tc.wantLabel ||
				v.Transition.TargetKind != apigen.TransitionTargetKindBearer ||
				v.Transition.TargetAdmin == nil || *v.Transition.TargetAdmin != tc.targetAdmin {
				t.Fatalf("unexpected transition view: %+v", v.Transition)
			}

			r.pass()
			turns := r.daemon.turns()
			if len(turns) != 1 || !strings.Contains(turns[0], tc.wantPromptSub) {
				t.Fatalf("handover prompt = %q, want substring %q", turns, tc.wantPromptSub)
			}

			r.works()
			r.ends()
			r.pass()

			// Old agent removed, workspace kept ACTIVE.
			if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
				t.Fatalf("old state = %s, want REMOVED", row.State)
			}
			if w := r.workspace(r.a.Workspace.ID); w.Status != apigen.WorkspaceStatusActive.String() {
				t.Fatalf("workspace status = %s, want ACTIVE", w.Status)
			}

			oldView, err := r.svc.Get(ctx, oldID)
			if err != nil {
				t.Fatal(err)
			}
			if oldView.Transition == nil || oldView.Transition.Status != apigen.AgentTransitionStatusCompleted ||
				oldView.Transition.ReplacementAgentID == "" ||
				oldView.Transition.TargetID != tc.wantTargetID ||
				oldView.Transition.TargetLabel != tc.wantLabel ||
				oldView.Transition.TargetKind != apigen.TransitionTargetKindBearer ||
				oldView.Transition.TargetAdmin == nil || *oldView.Transition.TargetAdmin != tc.targetAdmin {
				t.Fatalf("completed transition = %+v", oldView.Transition)
			}

			replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)
			replRow := r.row(replID.String())
			if replRow.State != apigen.AgentStateActive.String() ||
				replRow.Harness != apigen.AgentHarnessClaude.String() ||
				replRow.AdminAgent != tc.targetAdmin ||
				replRow.WorkspaceID == nil || *replRow.WorkspaceID != r.a.Workspace.ID {
				t.Fatalf("unexpected replacement row: %+v", replRow)
			}
			// Verify minted token matches targetAdmin (workspace-admin vs workspace).
			r.tokens.mu.Lock()
			mintedAdmin, mintedOK := r.tokens.admin[replID.String()]
			r.tokens.mu.Unlock()
			if !mintedOK || mintedAdmin != tc.targetAdmin {
				t.Fatalf("minted token admin=%v (ok=%v), want %v", mintedAdmin, mintedOK, tc.targetAdmin)
			}
			// Verify handover seed mentions the bearer change.
			var seed string
			for _, turn := range r.daemon.turns() {
				if strings.Contains(turn, "You are replacing ad-hoc agent") {
					seed = turn
				}
			}
			if seed == "" {
				seed = deref(replRow.PendingText)
			}
			if !strings.Contains(seed, tc.wantSeedChange) || !strings.Contains(seed, handoverBody) {
				t.Fatalf("replacement seed = %q, want %q and %q", seed, tc.wantSeedChange, handoverBody)
			}
			// Claims and assigned work transferred.
			claims, err := r.q.ListOpenStandingClaimsByAgent(ctx, replID)
			if err != nil || len(claims) != 1 || claims[0].QualifiedID != "qits-6212" {
				t.Fatalf("replacement claims = %+v, err=%v", claims, err)
			}
			if calls := r.projects.reassignments(); len(calls) != 1 || calls[0].toAgentID != replID {
				t.Fatalf("reassignments = %+v", calls)
			}
		})
	}
}

func TestAdhocHarnessTransitionPreservesNormalAdminFlag(t *testing.T) {
	ctx := context.Background()
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	r.svc.Handovers = fakeHandovers{text: "Normal harness switch handover."}

	v, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), personClaims(alice, "qits:desk"), "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "switch", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || v.Transition.TargetAdmin == nil || *v.Transition.TargetAdmin != false ||
		v.Transition.TargetID != "harness:AGY" || v.Transition.TargetKind != apigen.TransitionTargetKindHarness {
		t.Fatalf("transition = %+v", v.Transition)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	oldView, err := r.svc.Get(ctx, uuid.MustParse(r.a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	replID := uuid.MustParse(oldView.Transition.ReplacementAgentID)
	if replRow := r.row(replID.String()); replRow.AdminAgent || replRow.Harness != apigen.AgentHarnessAgy.String() {
		t.Fatalf("replacement row = %+v, want normal AGY", replRow)
	}
	r.tokens.mu.Lock()
	mintedAdmin := r.tokens.admin[replID.String()]
	r.tokens.mu.Unlock()
	if mintedAdmin {
		t.Fatal("expected normal (non-admin) token to be minted")
	}
}

func TestAdhocBearerTransitionCancelDuringHandover(t *testing.T) {
	ctx := context.Background()
	adminPerson := personClaims(alice, auth.RoleAdmin)
	r := newResolving(t)

	if _, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(true), "escalate", "alice"); err != nil {
		t.Fatal(err)
	}
	// Deliver prompt so agent hears it, then cancel.
	r.pass()
	v, err := r.svc.CancelAdhocTransition(ctx, agents.AdhocPerson(alice), "fox")
	if err != nil {
		t.Fatal(err)
	}
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusCancelled {
		t.Fatalf("transition = %+v", v.Transition)
	}
	if row := r.row(r.a.AgentID); row.PendingText == nil || !strings.Contains(*row.PendingText, "The transition is called off") {
		t.Fatalf("PendingText after cancel = %v, want neutral cancel notice", row.PendingText)
	}
}

func TestAdhocTransitionRefusals(t *testing.T) {
	ctx := context.Background()
	adminPerson := personClaims(alice, auth.RoleAdmin)
	normalPerson := personClaims(alice, "qits:desk")

	t.Run("same harness and same bearer", func(t *testing.T) {
		r := newResolving(t)
		_, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessClaude.String()), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocSameHarness)

		_, err = r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(false), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocSameBearer)

		if _, err := r.db.Exec(ctx, `update agent_worktree set admin_agent = true where id = $1`, r.a.AgentID); err != nil {
			t.Fatal(err)
		}
		_, err = r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(true), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocSameBearer)
	})

	t.Run("admin-only refusals", func(t *testing.T) {
		// Non-admin person escalating normal -> admin.
		r := newResolving(t)
		_, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), normalPerson, "fox", agents.BearerTransitionTarget(true), "", "alice")
		assertRefusalCode(t, err, http.StatusForbidden, agents.CodeAdhocAdminOnly)

		// Admin agent caller escalating sibling normal -> admin.
		boss, err := r.svc.CreateAdhoc(ctx, agents.AdhocRequest{
			Caller:    agents.AdhocPerson(alice),
			By:        "alice",
			ProjectID: "qits",
			Name:      "boss",
			Workspace: r.a.Workspace.WorkspaceID,
			Harness:   apigen.AgentHarnessClaude.String(),
			Admin:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		bossCaller := adminCallerOf(t, r.env, boss)
		bossClaims := adminAgentClaims(*r.row(boss.AgentID).CommissionedTokenSubject)
		_, err = r.svc.TransitionAdhoc(ctx, bossCaller, bossClaims, "fox", agents.BearerTransitionTarget(true), "", "boss")
		assertRefusalCode(t, err, http.StatusForbidden, agents.CodeAdhocAdminOnly)

		// Admin agent targeting itself -> 409 ADHOC_ITSELF.
		_, err = r.svc.TransitionAdhoc(ctx, bossCaller, bossClaims, "boss", agents.BearerTransitionTarget(false), "", "boss")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocItself)

		// Demoted leader (lost qits:admin) on admin agent: replacement refused, decommission allowed.
		_, err = r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), normalPerson, "boss", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice")
		assertRefusalCode(t, err, http.StatusForbidden, agents.CodeAdhocAdminOnly)
		_, err = r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), normalPerson, "boss", agents.BearerTransitionTarget(false), "", "alice")
		assertRefusalCode(t, err, http.StatusForbidden, agents.CodeAdhocAdminOnly)

		// Node-hosted escalation refused even for qits:admin person.
		rNode := newResolving(t)
		if _, err := rNode.db.Exec(ctx, `update workspace set home = 'nodes' where id = $1`, rNode.a.Workspace.ID); err != nil {
			t.Fatal(err)
		}
		_, err = rNode.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(true), "", "alice")
		assertRefusalCode(t, err, http.StatusForbidden, agents.CodeAdhocAdminOnly)
	})

	t.Run("cannot transition when harness unavailable or terms unaccepted or stopped", func(t *testing.T) {
		r := newResolving(t)
		// Signed-out AGY on daemon refused on POST.
		r.daemon.on(func(c call) (*daemonhostAnswer, error) {
			if c.path == "agents/available" {
				return answer(200, `{"agents":["CLAUDE","AGY"],"defaultAgent":"CLAUDE","imageVersion":"1","reportedBy":"daemon","capabilities":[`+
					`{"harness":"CLAUDE","authenticated":true,"probeFailed":false},`+
					`{"harness":"AGY","authenticated":false,"probeFailed":false}]}`), nil
			}
			return answer(200, `{"harnessRunning":true}`), nil
		})
		_, err := r.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocCannotTransition)

		// Unaccepted AGY terms refused on POST.
		r2 := newResolving(t)
		r2.svc.AgyTermsAccepted = func(context.Context) bool { return false }
		_, err = r2.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.HarnessTransitionTarget(apigen.AgentHarnessAgy.String()), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocCannotTransition)

		// Stopped agent refused on POST.
		r3 := newResolving(t)
		r3.setAgent(r3.a.AgentID, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() })
		_, err = r3.svc.TransitionAdhoc(ctx, agents.AdhocPerson(alice), adminPerson, "fox", agents.BearerTransitionTarget(true), "", "alice")
		assertRefusalCode(t, err, http.StatusConflict, agents.CodeAdhocCannotTransition)
	})

	t.Run("pre-migration row derives target fields cleanly", func(t *testing.T) {
		r := newResolving(t)
		if _, err := r.db.Exec(ctx, `insert into agent_transition (source_agent_id, target_harness, requested_by, status, prompt, requested_at)
			values ($1, 'AGY', 'alice', 'COMPLETED', 'old prompt', now())`, r.a.AgentID); err != nil {
			t.Fatal(err)
		}
		v, err := r.svc.Get(ctx, uuid.MustParse(r.a.AgentID))
		if err != nil {
			t.Fatal(err)
		}
		if v.Transition == nil ||
			v.Transition.TargetHarness != apigen.AgentHarnessAgy ||
			v.Transition.TargetID != "harness:AGY" ||
			v.Transition.TargetLabel != "Antigravity" ||
			v.Transition.TargetKind != apigen.TransitionTargetKindHarness ||
			v.Transition.TargetAdmin != nil {
			t.Fatalf("pre-migration transition view = %+v", v.Transition)
		}
	})
}
