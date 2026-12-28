package agents

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Of reports that do not say when their session saw the value, the higher one counts within one window (qits-5705).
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
		got, _ := nextQuota(c.stored, quotaValue{c.report, false}, now)
		if got.UsedPercent != c.used || got.SessionID != c.by || !sameTime(got.ResetsAt, c.resets) {
			t.Errorf("%s: %v by %s until %v", name, got.UsedPercent, got.SessionID, got.ResetsAt)
		}
	}
}

// The value that a session saw last counts, whatever its height and whenever its report comes.
func TestTheValueThatWasSeenLastCounts(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := func(d time.Duration) *time.Time { at := now.Add(d); return &at }
	value := func(session string, used float64, resets *time.Time, ago time.Duration) store.ProviderQuota {
		return store.ProviderQuota{Harness: "AGY", QuotaGroup: "gemini", QuotaWindow: "FIVE_HOUR", SessionID: session, UsedPercent: used,
			ResetsAt: resets, ReportedAt: now.Add(-ago)}
	}
	two := reset(2 * time.Hour)
	for name, c := range map[string]struct {
		stored, report store.ProviderQuota
		used           float64
		by             string
		resets         *time.Time
		ago            time.Duration
	}{
		"lower, of another session":            {value("a", 91, two, 68*time.Second), value("b", 40, two, 0), 40, "b", two, 0},
		"lower, seen before":                   {value("a", 91, two, time.Minute), value("b", 40, two, time.Hour), 91, "a", two, time.Minute},
		"higher, seen before":                  {value("a", 40, two, time.Minute), value("b", 91, two, time.Hour), 40, "a", two, time.Minute},
		"the same, seen before":                {value("a", 40, two, time.Minute), value("b", 40, two, time.Hour), 40, "a", two, time.Minute},
		"a stop, and its session's old value":  {value("a", 100, two, time.Minute), value("a", 97, two, 2*time.Minute), 100, "a", two, time.Minute},
		"a stop, and a value just before it":   {value("a", 100, two, time.Minute), value("a", 97, two, 63*time.Second), 100, "a", two, time.Minute},
		"a stop, and what was given back":      {value("a", 100, two, time.Minute), value("b", 20, two, 0), 20, "b", two, 0},
		"at once, lower":                       {value("a", 41, two, 3*time.Second), value("b", 40, two, 0), 41, "a", two, 3 * time.Second},
		"at once, higher and a little before":  {value("a", 40, two, 0), value("b", 41, two, 3*time.Second), 41, "b", two, 0},
		"at once, lower, of the same session":  {value("a", 41, two, 3*time.Second), value("a", 40, two, 0), 40, "a", two, 0},
		"an earlier reset, seen last":          {value("a", 80, reset(4*time.Hour), time.Minute), value("b", 5, two, 0), 5, "b", two, 0},
		"a later reset, seen before":           {value("a", 5, two, time.Minute), value("b", 80, reset(4*time.Hour), time.Hour), 5, "a", two, time.Minute},
		"a new window":                         {value("a", 80, reset(-time.Minute), time.Hour), value("b", 1, reset(4*time.Hour), 10*time.Minute), 1, "b", reset(4 * time.Hour), 10 * time.Minute},
		"a window that is over":                {value("a", 1, reset(4*time.Hour), time.Minute), value("b", 80, reset(-time.Second), 0), 1, "a", reset(4 * time.Hour), time.Minute},
		"no reset, seen a window ago":          {value("a", 80, reset(-time.Second), 6*time.Hour), value("b", 95, nil, 5*time.Hour), 80, "a", reset(-time.Second), 6 * time.Hour},
		"lower without a reset":                {value("a", 95, two, time.Minute), value("b", 92, nil, 0), 92, "b", two, 0},
		"not used, without a reset":            {value("a", 95, two, time.Minute), value("b", 0, nil, 0), 0, "b", nil, 0},
		"seen before, but it knows the reset":  {value("a", 95, nil, time.Minute), value("b", 90, two, time.Hour), 95, "a", two, time.Minute},
		"higher before, and it knows the time": {value("a", 5, nil, time.Minute), value("b", 90, two, time.Hour), 5, "a", nil, time.Minute},
	} {
		got, _ := nextQuota(c.stored, quotaValue{c.report, true}, now)
		if got.UsedPercent != c.used || got.SessionID != c.by || !sameTime(got.ResetsAt, c.resets) || !got.ReportedAt.Equal(now.Add(-c.ago)) {
			t.Errorf("%s: %v by %s until %v, seen %v", name, got.UsedPercent, got.SessionID, got.ResetsAt, got.ReportedAt)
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
