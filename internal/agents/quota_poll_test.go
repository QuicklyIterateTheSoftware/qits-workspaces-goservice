package agents_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
)

type fakeEgressQuotas struct {
	mu      sync.Mutex
	calls   []bool // refresh argument per call
	handler func(refresh bool) (egress.ClaudeQuotaStatus, error)
}

func (f *fakeEgressQuotas) ClaudeQuota(_ context.Context, refresh bool) (egress.ClaudeQuotaStatus, error) {
	f.mu.Lock()
	f.calls = append(f.calls, refresh)
	h := f.handler
	f.mu.Unlock()
	if h == nil {
		return egress.ClaudeQuotaStatus{}, nil
	}
	return h(refresh)
}

func (f *fakeEgressQuotas) recorded() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestEgressQuotaPollSyncsPassiveHeadersAndRefreshesStaleHighQuota(t *testing.T) {
	e := newWorkers(t)
	now := time.Now().UTC().Truncate(time.Second)
	e.svc.SetClock(func() time.Time { return now })

	resetWeek := now.Add(48 * time.Hour)
	reset5h := now.Add(3 * time.Hour)

	fake := &fakeEgressQuotas{}
	fake.handler = func(refresh bool) (egress.ClaudeQuotaStatus, error) {
		if refresh {
			return egress.ClaudeQuotaStatus{
				Limits: []egress.ClaudeQuotaLimit{
					{Window: "FIVE_HOUR", UsedPercent: 40, ResetsAt: &reset5h, ObservedAt: now},
					{Window: "WEEKLY", UsedPercent: 98, ResetsAt: &resetWeek, ObservedAt: now},
				},
			}, nil
		}
		return egress.ClaudeQuotaStatus{
			Limits: []egress.ClaudeQuotaLimit{
				{Window: "WEEKLY", UsedPercent: 96, ResetsAt: &resetWeek, ObservedAt: now},
			},
		}, nil
	}
	e.svc.EgressQuotas = fake

	// First pass: no stored quota yet -> passive sync (refresh=false) pulls 96%.
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 1 || calls[0] {
		t.Fatalf("expected one passive call (refresh=false), got %v", calls)
	}
	q := e.quotas()
	if len(q.Quotas) != 1 || q.Quotas[0].Window != apigen.QuotaWindowWeekly || q.Quotas[0].UsedPercent != 96 {
		t.Fatalf("expected passive weekly 96%%, got %+v", q.Quotas)
	}

	// Within 1 minute, neither passive sync nor refresh fires.
	now = now.Add(30 * time.Second)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 1 {
		t.Fatalf("expected throttled within 1m, got %v", calls)
	}

	// At 30 minutes (< 1h stale), passive sync runs (refresh=false), NOT active refresh.
	now = now.Add(30 * time.Minute)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 2 || calls[1] {
		t.Fatalf("expected passive call at 30m, got %v", calls)
	}

	// Now advance past 1h since last report while >= 95% (keep passive snapshot stale at old timestamp).
	staleAt := now
	fake.handler = func(refresh bool) (egress.ClaudeQuotaStatus, error) {
		if refresh {
			return egress.ClaudeQuotaStatus{
				Limits: []egress.ClaudeQuotaLimit{
					{Window: "FIVE_HOUR", UsedPercent: 40, ResetsAt: &reset5h, ObservedAt: now},
					{Window: "WEEKLY", UsedPercent: 98, ResetsAt: &resetWeek, ObservedAt: now},
				},
			}, nil
		}
		return egress.ClaudeQuotaStatus{
			Limits: []egress.ClaudeQuotaLimit{
				{Window: "WEEKLY", UsedPercent: 96, ResetsAt: &resetWeek, ObservedAt: staleAt},
			},
		}, nil
	}
	now = now.Add(65 * time.Minute)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 3 || !calls[2] {
		t.Fatalf("expected active refresh (refresh=true) when >=95%% and >1h stale, got %v", calls)
	}
	q = e.quotas()
	if len(q.Quotas) != 2 || q.Quotas[1].Window != apigen.QuotaWindowWeekly || q.Quotas[1].UsedPercent != 98 {
		t.Fatalf("expected refreshed weekly 98%%, got %+v", q.Quotas)
	}

	// Even if still >=95%, cooldown prevents another refresh=true within 1h.
	now = now.Add(30 * time.Minute)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 4 || calls[3] {
		t.Fatalf("expected cooldown to keep call passive, got %v", calls)
	}
}

func TestEgressQuotaPollSkipsRefreshBelow95AndHonorsRateLimitBackoff(t *testing.T) {
	e := newWorkers(t)
	now := time.Now().UTC().Truncate(time.Second)
	e.svc.SetClock(func() time.Time { return now })

	resetWeek := now.Add(48 * time.Hour)
	claude, _ := e.startedAs(apigen.AgentHarnessClaude)
	// Seed 94% weekly (below 95% threshold).
	e.report(claude, "s-1", "opus", limit("", "WEEKLY", 94, &resetWeek))

	fake := &fakeEgressQuotas{}
	e.svc.EgressQuotas = fake

	// 2 hours later: still below 95%, so must NOT trigger refresh=true.
	now = now.Add(2 * time.Hour)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 1 || calls[0] {
		t.Fatalf("expected passive-only below 95%%, got %v", calls)
	}

	// Bump to 97% and let it go >1h stale; egress answers with RateLimitedUntil.
	e.report(claude, "s-1", "opus", limit("", "WEEKLY", 97, &resetWeek))
	now = now.Add(2 * time.Hour)
	backoffUntil := now.Add(90 * time.Minute)
	fake.handler = func(refresh bool) (egress.ClaudeQuotaStatus, error) {
		msg := "upstream usage endpoint rate limited"
		return egress.ClaudeQuotaStatus{
			RateLimitedUntil: &backoffUntil,
			RefreshError:     &msg,
		}, nil
	}
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 2 || !calls[1] {
		t.Fatalf("expected active refresh when >=95%% and >1h stale, got %v", calls)
	}

	// 70 minutes later (past normal 1h cooldown, but STILL inside 90m RateLimitedUntil backoff):
	// must NOT trigger refresh=true.
	now = now.Add(70 * time.Minute)
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 3 || calls[2] {
		t.Fatalf("expected RateLimitedUntil backoff to suppress refresh=true, got %v", calls)
	}

	// After RateLimitedUntil expires: refresh=true fires again.
	now = now.Add(25 * time.Minute)
	fake.handler = func(refresh bool) (egress.ClaudeQuotaStatus, error) {
		return egress.ClaudeQuotaStatus{
			Limits: []egress.ClaudeQuotaLimit{
				{Window: "WEEKLY", UsedPercent: 98, ResetsAt: &resetWeek, ObservedAt: now},
			},
		}, nil
	}
	e.svc.Reconcile(context.Background())
	if calls := fake.recorded(); len(calls) != 4 || !calls[3] {
		t.Fatalf("expected active refresh after backoff expired, got %v", calls)
	}
	q := e.quotas()
	if len(q.Quotas) != 1 || q.Quotas[0].UsedPercent != 98 {
		t.Fatalf("expected updated weekly 98%%, got %+v", q.Quotas)
	}
}

// A newer WEEKLY-only egress snapshot prunes an older FIVE_HOUR row past quotaClose,
// while preserving provider_quota_history and leaving newer windows intact (qits-5978).
func TestEgressQuotaPollPrunesOmittedOlderWindow(t *testing.T) {
	e := newWorkers(t)
	now := time.Now().UTC().Truncate(time.Second)
	e.svc.SetClock(func() time.Time { return now })

	reset5h := now.Add(3 * time.Hour)
	resetWeek := now.Add(48 * time.Hour)
	claude, _ := e.startedAs(apigen.AgentHarnessClaude)
	seededAt := now
	e.report(claude, "s-1", "opus",
		seen(0, limit("", "FIVE_HOUR", 80, &reset5h)),
		seen(0, limit("", "WEEKLY", 97, &resetWeek)))
	if q := e.quotas().Quotas; len(q) != 2 {
		t.Fatalf("expected 2 seeded quotas, got %+v", q)
	}

	var observed time.Time
	fake := &fakeEgressQuotas{
		handler: func(bool) (egress.ClaudeQuotaStatus, error) {
			return egress.ClaudeQuotaStatus{
				Limits: []egress.ClaudeQuotaLimit{
					{Window: "WEEKLY", UsedPercent: 97, ResetsAt: &resetWeek, ObservedAt: observed},
				},
			}, nil
		},
	}
	e.svc.EgressQuotas = fake

	// Within quotaClose (5s) of seeded FIVE_HOUR: FIVE_HOUR must be kept.
	now = now.Add(3 * time.Second)
	observed = now
	e.svc.Reconcile(context.Background())
	if q := e.quotas().Quotas; len(q) != 2 {
		t.Fatalf("egress snapshot within quotaClose cleared a window: %+v", q)
	}

	// Older WEEKLY-only snapshot must NOT prune a newer FIVE_HOUR row.
	now = now.Add(2 * time.Minute)
	observed = seededAt.Add(-time.Minute)
	e.svc.Reconcile(context.Background())
	if q := e.quotas().Quotas; len(q) != 2 {
		t.Fatalf("older egress snapshot cleared a newer window: %+v", q)
	}

	// Newer WEEKLY-only snapshot past quotaClose prunes FIVE_HOUR while keeping history.
	now = now.Add(2 * time.Minute)
	observed = now
	e.svc.Reconcile(context.Background())
	q := e.quotas().Quotas
	if len(q) != 1 || q[0].Window != apigen.QuotaWindowWeekly || q[0].UsedPercent != 97 {
		t.Fatalf("expected only WEEKLY after egress pruning, got %+v", q)
	}
	var sawFiveHour bool
	for _, h := range e.history(apigen.AgentHarnessClaude) {
		if h.Window == apigen.QuotaWindowFiveHour {
			sawFiveHour = true
		}
	}
	if !sawFiveHour {
		t.Fatalf("expected FIVE_HOUR to remain in provider_quota_history")
	}
}
