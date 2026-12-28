package agents_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func (e *env) report(id, session, model string, limits ...apigen.ReportedLimit) {
	e.t.Helper()
	if err := e.svc.ReportQuota(context.Background(), deref(e.row(id).CommissionedTokenSubject),
		apigen.QuotaReport{SessionID: session, Model: &model, Limits: limits}); err != nil {
		e.t.Fatal(err)
	}
}

func limit(group, window string, used float64, resetsAt *time.Time) apigen.ReportedLimit {
	return apigen.ReportedLimit{Group: &group, Window: window, UsedPercent: used, ResetsAt: resetsAt}
}

func seen(ago time.Duration, l apigen.ReportedLimit) apigen.ReportedLimit {
	l.AgeSeconds = ptr(ago.Seconds())
	return l
}

func (e *env) quotas() apigen.Quotas {
	e.t.Helper()
	q, err := e.svc.Quotas(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return q
}

func (e *env) history(harness apigen.AgentHarness) []apigen.ProviderQuota {
	e.t.Helper()
	h, err := e.svc.QuotaHistory(context.Background(), harness, time.Now().Add(-24*time.Hour))
	if err != nil {
		e.t.Fatal(err)
	}
	return h.Entries
}

func TestTheAgentsReportTheLimitsOfTheirProvider(t *testing.T) {
	e := newWorkers(t)
	claude, _ := e.startedAs(apigen.AgentHarnessClaude)
	reset, week := time.Now().Add(2*time.Hour).Truncate(time.Second), time.Now().Add(50*time.Hour)
	e.report(claude, "s-1", "opus", limit("", "FIVE_HOUR", 44, &reset), limit("", "WEEKLY", 12.345, &week),
		limit("gemini", "WEEKLY", 99, &week), limit("", "MONTHLY", 99, &week), limit("", "FIVE_HOUR", 99, ptr(time.Now().Add(9*time.Hour))))
	e.report(claude, "s-2", "opus", limit("", "FIVE_HOUR", 43, &reset))
	e.report(claude, "s-2", "opus", limit("", "FIVE_HOUR", 44.6, &reset))
	q := e.quotas()
	if len(q.Quotas) != 2 || q.Quotas[0].UsedPercent != 44.6 || !q.Quotas[0].ResetsAt.Equal(reset) || q.Quotas[0].Group != nil ||
		q.Quotas[1].UsedPercent != 12.35 || q.Quotas[1].Window != apigen.QuotaWindowWeekly {
		t.Fatalf("%+v", q.Quotas)
	}
	if len(q.Harnesses) != 1 || q.Harnesses[0].Harness != apigen.AgentHarnessClaude || q.Harnesses[0].Group != nil {
		t.Fatalf("%+v", q.Harnesses)
	}
	if h := e.history(apigen.AgentHarnessClaude); len(h) != 2 {
		t.Fatalf("less than a point is history: %+v", h)
	}
	e.report(claude, "s-2", "opus", limit("", "FIVE_HOUR", 45.1, &reset))
	if h := e.history(apigen.AgentHarnessClaude); len(h) != 3 || h[2].UsedPercent != 45.1 || len(e.history(apigen.AgentHarnessAgy)) != 0 {
		t.Fatalf("%+v", h)
	}
}

// A provider gives quota back within a window: a lower value of another session counts, one that an idle session
// repeats does not, and neither does one from before a stop at the limit (qits-5705).
func TestALowerValueThatWasSeenLaterCounts(t *testing.T) {
	e := newWorkers(t)
	id, _ := e.startedAs(apigen.AgentHarnessClaude)
	week := time.Now().Add(50 * time.Hour)
	for _, step := range []struct {
		session   string
		ago       time.Duration
		used      float64
		want      float64
		wantedAgo time.Duration
	}{
		{"s-1", 10 * time.Minute, 91, 91, 10 * time.Minute},
		{"s-2", 5 * time.Minute, 60, 60, 5 * time.Minute},
		{"s-1", 10 * time.Minute, 91, 60, 5 * time.Minute},
		{"s-3", -time.Hour, 61, 61, 0}, // a clock that went back
		{"s-4", 1e6 * time.Hour, 99, 61, 0},
	} {
		e.report(id, step.session, "opus", seen(step.ago, limit("", "WEEKLY", step.used, &week)))
		q := e.quotas().Quotas[0]
		if off := time.Since(q.ReportedAt) - step.wantedAgo; q.UsedPercent != step.want || off < 0 || off > time.Minute {
			t.Errorf("%+v: %+v", step, q)
		}
	}
	if h := e.history(apigen.AgentHarnessClaude); len(h) != 3 {
		t.Errorf("%+v", h)
	}
}

// The group of agy is that of its workers, also when another agent reported later.
func TestTheGroupOfAgyIsItsWorkers(t *testing.T) {
	e := newWorkers(t)
	worker, _ := e.startedAs(apigen.AgentHarnessAgy)
	other, _ := e.placed("w-other", "go")
	e.setAgent(other, func(a *store.AgentWorktree) { a.Harness = "AGY" })
	e.report(other, "s-9", "Claude Sonnet", limit("3p", "WEEKLY", 10, nil))
	if q := e.quotas(); len(q.Harnesses) != 1 || deref(q.Harnesses[0].Group) != "3p" {
		t.Fatalf("%+v", q.Harnesses)
	}
	e.report(worker, "s-1", "gemini-4-neon", limit("gemini", "WEEKLY", 10, nil), limit("3p", "WEEKLY", 5, nil))
	e.report(other, "s-9", "Claude Sonnet", limit("3p", "WEEKLY", 11, nil))
	q := e.quotas()
	if len(q.Quotas) != 2 || len(q.Harnesses) != 1 || deref(q.Harnesses[0].Group) != "gemini" || deref(q.Quotas[0].Group) != "3p" || q.Quotas[0].UsedPercent != 11 {
		t.Fatalf("%+v", q)
	}
}

func TestReportsThatComeAtOnceKeepTheHighest(t *testing.T) {
	e := newWorkers(t)
	id, _ := e.startedAs(apigen.AgentHarnessClaude)
	reset := time.Now().Add(time.Hour)
	var all sync.WaitGroup
	for used := range 12 {
		all.Go(func() {
			e.report(id, "s-"+string(rune('a'+used)), "opus", limit("", "WEEKLY", float64(used), &reset), limit("", "FIVE_HOUR", float64(used), &reset))
		})
	}
	all.Wait()
	for _, q := range e.quotas().Quotas {
		if q.UsedPercent != 11 {
			t.Errorf("%s: %v", q.Window, q.UsedPercent)
		}
	}
}

func TestTheQuotaHistoryIsKeptFor90Days(t *testing.T) {
	e := newWorkers(t)
	id, _ := e.startedAs(apigen.AgentHarnessClaude)
	e.report(id, "s-1", "opus", limit("", "WEEKLY", 5, nil))
	for before, want := range map[time.Duration]int64{-90 * 24 * time.Hour: 0, time.Hour: 1} {
		if n, err := e.q.DeleteProviderQuotaHistory(context.Background(), time.Now().Add(before)); err != nil || n != want {
			t.Fatalf("%v: %d %v", before, n, err)
		}
	}
}
