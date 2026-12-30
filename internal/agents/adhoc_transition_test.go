package agents_test

import (
	"context"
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

func TestAdhocTransitionLeftoverWorkFailsAndStays(t *testing.T) {
	r := newResolving(t)
	r.check.Store(leftCheck)

	if _, err := r.svc.TransitionAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", ptr(apigen.AgentHarnessAgy.String()), "", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.works()
	r.ends()
	r.pass()

	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateActive.String() {
		t.Fatalf("agent should stay ACTIVE when work is left over")
	}
	v := r.adhocOf(r.a.AgentID)
	if v.Transition == nil || v.Transition.Status != apigen.AgentTransitionStatusFailed || !strings.Contains(v.Transition.FailureReason, "uncommitted changes") {
		t.Fatalf("transition = %+v", v.Transition)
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
