package waits

import (
	"strings"
	"testing"
	"time"
)

// Java's String, Instant, Duration and Jackson behaviour the turns rely on.

func TestJavaInstantIsInstantToString(t *testing.T) {
	base := time.Date(2026, 10, 10, 10, 0, 0, 0, time.UTC)
	for in, want := range map[time.Time]string{
		base:                                 "2026-10-10T10:00:00Z",
		base.Add(500 * time.Millisecond):     "2026-10-10T10:00:00.500Z",
		base.Add(123456 * time.Microsecond):  "2026-10-10T10:00:00.123456Z",
		base.Add(time.Nanosecond):            "2026-10-10T10:00:00.000000001Z",
		base.In(time.FixedZone("CET", 3600)): "2026-10-10T10:00:00Z",
		time.Unix(0, 0):                      "1970-01-01T00:00:00Z",
	} {
		pEq(t, javaInstant(in), want)
	}
}

func TestDurationStringIsJavaDurationToString(t *testing.T) {
	for in, want := range map[string]string{
		"PT2H": "PT2H", "P1D": "PT24H", "PT0S": "PT0S", "-PT1H": "PT-1H", "PT0.5S": "PT0.5S",
		"PT24H": "PT24H", "P99999D": "PT2399976H", "PT1H30M": "PT1H30M", "PT90M": "PT1H30M",
		"PT-0.5S": "PT-0.5S", "-PT1.5S": "PT-1.5S", "PT1.250S": "PT1.25S", "pt15m": "PT15M",
		"PT1,5S": "PT1.5S", "P1DT2H": "PT26H", "PT61S": "PT1M1S", "PT0.000000001S": "PT0.000000001S",
		"PT-1H30M": "PT-30M", "+PT5M": "PT5M",
	} {
		j, ok := parseISODuration(in)
		if !ok {
			t.Errorf("%s was refused", in)
			continue
		}
		pEq(t, j.String(), want)
	}
}

func TestBadDurationsAreRefused(t *testing.T) {
	for _, in := range []string{"", "P", "PT", "P1H", "2h", "PT1.5M", "P1W", "P1DT", "PT1H ", " PT1H", "PTH",
		"PT9223372036854775807H", "P106751991167301D", "PT1.0000000001S", "PT1S1M"} {
		if j, ok := parseISODuration(in); ok {
			t.Errorf("%q read as %s", in, j)
		}
	}
}

func TestADurationKeepsWhatTimeDurationCannot(t *testing.T) {
	j, _ := parseISODuration("P99999D")
	max := fromDuration(MaxTimeout)
	if j.cmp(max) <= 0 || !j.positive() {
		t.Fatal(j)
	}
	zero, _ := parseISODuration("PT0S")
	neg, _ := parseISODuration("-PT1S")
	if zero.positive() || neg.positive() || neg.cmp(zero) >= 0 || zero.cmp(zero) != 0 {
		t.Fatal()
	}
	pEq(t, fromDuration(-1500*time.Millisecond).String(), "PT-1.5S")
	pEq(t, fromDuration(90*time.Minute).duration(), 90*time.Minute)
}

func TestHumanIsJavaHuman(t *testing.T) {
	for in, want := range map[time.Duration]string{
		0: "0s", 59 * time.Second: "59s", time.Minute: "1m", 119 * time.Minute: "119m",
		120 * time.Minute: "2h", 47 * time.Hour: "47h", 48 * time.Hour: "2d", 8 * time.Hour: "8h", 24 * time.Hour: "24h",
	} {
		pEq(t, human(in), want)
	}
}

func TestBoundedCutsByUTF16Units(t *testing.T) {
	pEq(t, bounded("abc", 3), "abc")
	pEq(t, bounded("abcd", 3), "ab…")
	pEq(t, javaLen("a😀"), 3)
	pEq(t, bounded("ab😀", 3), "ab…")
	pEq(t, bounded("a😀", 3), "a😀")
	// Java would cut the pair in half; we keep whole characters.
	pEq(t, bounded("a😀bc", 3), "a…")
	pEq(t, javaPrefix("😀😀", 3), "😀")
}

func TestQuotedIsJacksonTextNodeToString(t *testing.T) {
	pEq(t, quoted("say \"hi\" \\ ok"), `"say \"hi\" \\ ok"`)
	pEq(t, quoted("a\nb\r\tc\b\f"), `"a\nb\r\tc\b\f"`)
	pEq(t, quoted("\x01\x1f"), `"\u0001\u001F"`)
	pEq(t, quoted("ü😀/<>"), `"ü😀/<>"`)
}

func TestJavaStringChecks(t *testing.T) {
	pEq(t, javaTrim("\x00 a b \t\n"), "a b")
	pEq(t, javaTrim(" a"), " a")
	if !javaBlank(" \t \x1c") || javaBlank(" ") || javaBlank("x") {
		t.Fatal()
	}
	if !strings.HasPrefix(deref(ptr("x")), "x") || deref(nil) != "" {
		t.Fatal()
	}
}
