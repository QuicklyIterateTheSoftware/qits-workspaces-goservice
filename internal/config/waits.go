package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Waits is what the declared waits read (qits-3346), with the Java defaults
// of qits.workspaces.waits.* and qits.workspaces.attention.run-*.
type Waits struct {
	// Lookback is how far before its declaration a wait looks for a matching
	// event; 0 turns it off (QITS_WORKSPACES_WAITS_LOOKBACK, 15m).
	Lookback time.Duration
	// SubjectRetryEvery is how long a failed subject lookup is not asked again
	// (QITS_WORKSPACES_WAITS_SUBJECT_RETRY_EVERY, 1m).
	SubjectRetryEvery time.Duration
	// FieldWitnessWindow is how far back a refused condition looks for an event
	// that carries its path; 0 turns it off
	// (QITS_WORKSPACES_WAITS_FIELD_WITNESS_WINDOW, 7d).
	FieldWitnessWindow time.Duration
	// RunOverdueFactor, RunOverdueGrace and RunUnpredictedAfter say when a CI
	// run should have finished (QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR 2,
	// _RUN_OVERDUE_GRACE 15m, _RUN_UNPREDICTED_AFTER 2h).
	RunOverdueFactor    float64
	RunOverdueGrace     time.Duration
	RunUnpredictedAfter time.Duration
	// CIURL is qits-ci's origin (QITS_CI_URL, else https://ci.qits.$QITS_DOMAIN).
	CIURL string
	// EventsURL is qits-events' origin (QITS_EVENTS_URL, else
	// https://events.qits.$QITS_DOMAIN).
	EventsURL string
}

func loadWaits(domain string) (Waits, error) {
	w := Waits{}
	var err error
	for _, d := range []struct {
		to   *time.Duration
		name string
		def  time.Duration
	}{
		{&w.Lookback, "QITS_WORKSPACES_WAITS_LOOKBACK", 15 * time.Minute},
		{&w.SubjectRetryEvery, "QITS_WORKSPACES_WAITS_SUBJECT_RETRY_EVERY", time.Minute},
		{&w.FieldWitnessWindow, "QITS_WORKSPACES_WAITS_FIELD_WITNESS_WINDOW", 7 * 24 * time.Hour},
		{&w.RunOverdueGrace, "QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_GRACE", 15 * time.Minute},
		{&w.RunUnpredictedAfter, "QITS_WORKSPACES_ATTENTION_RUN_UNPREDICTED_AFTER", 2 * time.Hour},
	} {
		if *d.to, err = durationOrZero(d.name, d.def); err != nil {
			return w, err
		}
	}
	w.RunOverdueFactor = 2
	if v := get("QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR", ""); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f <= 0 {
			return w, fmt.Errorf("QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR: %q is not a positive number", v)
		}
		w.RunOverdueFactor = f
	}
	if w.CIURL, err = origin("QITS_CI_URL", "ci", domain); err != nil {
		return w, err
	}
	if w.EventsURL, err = origin("QITS_EVENTS_URL", "events", domain); err != nil {
		return w, err
	}
	return w, nil
}

// durationOrZero is a duration that may be 0: 15m, PT15M, 15M, P7D or 0.
func durationOrZero(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	if v == "0" {
		return 0, nil
	}
	lower := strings.ToLower(v)
	if strings.HasPrefix(lower, "p") && strings.HasSuffix(lower, "d") && !strings.Contains(lower, "t") {
		n, err := strconv.Atoi(lower[1 : len(lower)-1])
		if err != nil || n < 0 || n > 3650 {
			return def, fmt.Errorf("%s: %q is not a duration such as 15m, PT15M or P7D", name, v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(strings.TrimPrefix(lower, "pt"))
	if err != nil || d < 0 {
		return def, fmt.Errorf("%s: %q is not a duration such as 15m, PT15M or P7D", name, v)
	}
	return d, nil
}
