package config

import (
	"testing"
	"time"
)

func TestDurationOrZero(t *testing.T) {
	const name = "QITS_WORKSPACES_WAITS_LOOKBACK"
	for _, c := range []struct {
		in   string
		want time.Duration
		bad  bool
	}{
		{"", 5 * time.Minute, false},
		{"0", 0, false},
		{"PT15M", 15 * time.Minute, false},
		{"pt15m", 15 * time.Minute, false},
		{"15m", 15 * time.Minute, false},
		{"P7D", 7 * 24 * time.Hour, false},
		{"P0D", 0, false},
		{"-5m", 0, true},
		{"P-1D", 0, true},
		{"P3651D", 0, true},
		{"soon", 0, true},
		{"P1DT2H", 0, true},
	} {
		t.Setenv(name, c.in)
		got, err := durationOrZero(name, 5*time.Minute)
		switch {
		case c.bad && err == nil:
			t.Errorf("%q: %v, want an error", c.in, got)
		case !c.bad && (err != nil || got != c.want):
			t.Errorf("%q: %v, %v, want %v", c.in, got, err, c.want)
		}
	}
}

func TestLoadWaitsDefaults(t *testing.T) {
	for _, n := range []string{"QITS_WORKSPACES_WAITS_LOOKBACK", "QITS_WORKSPACES_WAITS_SUBJECT_RETRY_EVERY",
		"QITS_WORKSPACES_WAITS_FIELD_WITNESS_WINDOW", "QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR",
		"QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_GRACE", "QITS_WORKSPACES_ATTENTION_RUN_UNPREDICTED_AFTER",
		"QITS_CI_URL", "QITS_EVENTS_URL"} {
		t.Setenv(n, "")
	}
	w, err := loadWaits("example.test")
	if err != nil {
		t.Fatal(err)
	}
	want := Waits{Lookback: 15 * time.Minute, SubjectRetryEvery: time.Minute, FieldWitnessWindow: 7 * 24 * time.Hour,
		RunOverdueFactor: 2, RunOverdueGrace: 15 * time.Minute, RunUnpredictedAfter: 2 * time.Hour,
		CIURL: "https://ci.qits.example.test", EventsURL: "https://events.qits.example.test"}
	if w != want {
		t.Fatalf("%+v, want %+v", w, want)
	}
}

func TestLoadWaitsSettings(t *testing.T) {
	t.Setenv("QITS_WORKSPACES_WAITS_LOOKBACK", "0")
	t.Setenv("QITS_WORKSPACES_WAITS_FIELD_WITNESS_WINDOW", "P1D")
	t.Setenv("QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR", "1.5")
	t.Setenv("QITS_CI_URL", "http://ci.internal:8080/")
	t.Setenv("QITS_EVENTS_URL", "http://events.internal:8080")
	w, err := loadWaits("")
	if err != nil {
		t.Fatal(err)
	}
	if w.Lookback != 0 || w.FieldWitnessWindow != 24*time.Hour || w.RunOverdueFactor != 1.5 ||
		w.CIURL != "http://ci.internal:8080" || w.EventsURL != "http://events.internal:8080" {
		t.Fatalf("%+v", w)
	}
}

func TestLoadWaitsRefusesBadSettings(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_WORKSPACES_WAITS_LOOKBACK":               "two hours",
		"QITS_WORKSPACES_ATTENTION_RUN_OVERDUE_FACTOR": "0",
		"QITS_CI_URL": "ftp://ci",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QITS_EVENTS_URL", "http://events.internal")
			t.Setenv("QITS_CI_URL", "http://ci.internal")
			t.Setenv(name, value)
			if _, err := loadWaits("example.test"); err == nil {
				t.Fatalf("%s=%q is taken", name, value)
			}
		})
	}
	t.Setenv("QITS_EVENTS_URL", "")
	t.Setenv("QITS_CI_URL", "")
	if _, err := loadWaits(""); err == nil {
		t.Fatal("no origin and no domain is taken")
	}
}
