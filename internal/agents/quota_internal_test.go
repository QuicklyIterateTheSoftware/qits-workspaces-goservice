package agents

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Within one window the use only grows; the reports of idle sessions are older than they look (qits-5705).
func TestWhichQuotaIsTheNewest(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := func(d time.Duration) *time.Time { at := now.Add(d); return &at }
	value := func(session string, used float64, resets *time.Time, ago time.Duration) store.ProviderQuota {
		return store.ProviderQuota{Harness: "CLAUDE", QuotaWindow: "FIVE_HOUR", SessionID: session, UsedPercent: used,
			ResetsAt: resets, ReportedAt: now.Add(-ago)}
	}
	for name, c := range map[string]struct {
		stored, report store.ProviderQuota
		used           float64
		by             string
		resets         *time.Time
	}{
		"higher, of another session":          {value("a", 43, reset(2*time.Hour), time.Minute), value("b", 44, reset(2*time.Hour), 0), 44, "b", reset(2 * time.Hour)},
		"lower, of another session":           {value("a", 44, reset(2*time.Hour), time.Minute), value("b", 43, reset(2*time.Hour), 0), 44, "a", reset(2 * time.Hour)},
		"lower, of the same session":          {value("a", 44, reset(2*time.Hour), time.Minute), value("a", 20, reset(2*time.Hour), 0), 20, "a", reset(2 * time.Hour)},
		"a reset a little later is the same":  {value("a", 44, reset(2*time.Hour), time.Minute), value("b", 10, reset(2*time.Hour+4*time.Minute), 0), 44, "a", reset(2 * time.Hour)},
		"a new window":                        {value("a", 80, reset(time.Minute), time.Hour), value("b", 1, reset(4*time.Hour), 0), 1, "b", reset(4 * time.Hour)},
		"a late report of an earlier window":  {value("a", 1, reset(4*time.Hour), time.Minute), value("b", 80, reset(time.Hour), 0), 1, "a", reset(4 * time.Hour)},
		"a report of a window that is over":   {value("a", 1, reset(4*time.Hour), time.Minute), value("b", 80, reset(-time.Second), 0), 1, "a", reset(4 * time.Hour)},
		"the last window, said again":         {value("a", 80, reset(-time.Hour), 2*time.Hour), value("a", 80, reset(-time.Hour), 0), 80, "a", reset(-time.Hour)},
		"after the reset, without one":        {value("a", 80, reset(-time.Hour), 2*time.Hour), value("b", 0, nil, 0), 0, "b", nil},
		"after the reset, with a later one":   {value("a", 80, reset(-time.Hour), 2*time.Hour), value("b", 3, reset(time.Hour), 0), 3, "b", reset(time.Hour)},
		"higher, without a reset":             {value("a", 40, reset(time.Hour), time.Minute), value("b", 41, nil, 0), 41, "b", reset(time.Hour)},
		"lower, without a reset":              {value("a", 40, reset(time.Hour), time.Minute), value("b", 0, nil, 0), 40, "a", reset(time.Hour)},
		"stored without a reset, lower":       {value("a", 40, nil, time.Minute), value("b", 0, nil, 0), 40, "a", nil},
		"stored without a reset, a time ago":  {value("a", 95, nil, 5*time.Hour), value("b", 0, nil, 0), 0, "b", nil},
		"the reset gets known":                {value("a", 95, nil, time.Minute), value("b", 90, reset(time.Hour), 0), 95, "a", reset(time.Hour)},
		"the window began after what is kept": {value("a", 95, nil, 3*time.Hour), value("b", 2, reset(4*time.Hour), 0), 2, "b", reset(4 * time.Hour)},
	} {
		got, _ := nextQuota(c.stored, c.report)
		if got.UsedPercent != c.used || got.SessionID != c.by || !sameTime(got.ResetsAt, c.resets) {
			t.Errorf("%s: %v by %s until %v", name, got.UsedPercent, got.SessionID, got.ResetsAt)
		}
	}
}

func TestTheGroupOfAModel(t *testing.T) {
	for model, want := range map[string]string{"gemini-4-neon": "gemini", "Gemini 4 Pro": "gemini", "claude-sonnet": "3p", "gpt-6": "3p"} {
		if got, ok := quotaGroupOf("AGY", model); !ok || got != want {
			t.Errorf("%s: %q %v", model, got, ok)
		}
	}
	if _, ok := quotaGroupOf("AGY", ""); ok {
		t.Error("no model has a group")
	}
	if got, ok := quotaGroupOf("CLAUDE", ""); !ok || got != "" {
		t.Errorf("Claude Code: %q %v", got, ok)
	}
}
