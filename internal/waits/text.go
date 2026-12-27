package waits

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

// The Java library's ways of writing values, so a turn, a label and a refusal
// read exactly as the Java service wrote them.

func ptr[T any](v T) *T { return &v }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// javaLen is Java's String.length: UTF-16 code units.
func javaLen(s string) int { return len(utf16.Encode([]rune(s))) }

// javaPrefix is Java's s.substring(0, n) over UTF-16 code units, never
// splitting a surrogate pair.
func javaPrefix(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// bounded is Java AgentWaits.bounded: text, or its first max-1 characters and
// an ellipsis.
func bounded(text string, max int) string {
	if javaLen(text) <= max {
		return text
	}
	return javaPrefix(text, max-1) + "…"
}

// quoted is Jackson's TextNode.toString: a JSON string literal, quotes,
// backslashes and control characters escaped, so a value stays one line. Unlike
// Jackson it escapes every line break and invisible character (unseen).
func quoted(text string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range text {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if unseen(r) {
				for _, u := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&b, `\u%04X`, u)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// unseen tells whether r breaks a line or does not show: a control, a line or
// paragraph separator, or a format character such as a change of direction.
func unseen(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) }

// oneLine is text on one line: each run of white space and unseen characters
// is one space.
func oneLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unseen(r) }), " ")
}

var plainName = regexp.MustCompile(`^[^\s\pC\pZ"\\(),:;<>]+$`)

// shown is a name or state as a turn says it: plain when it is one word, as
// ids, branches and states are, else a quoted value, so it cannot read as a
// sentence of the platform's.
func shown(text string) string {
	text = bounded(text, maxValueShown)
	if plainName.MatchString(text) {
		return text
	}
	return quoted(text)
}

// human is Java AgentWaits.human: seconds below a minute, minutes below two
// hours, hours below two days, else days.
func human(d time.Duration) string {
	m := int64(d / time.Minute)
	if m < 1 {
		return fmt.Sprintf("%ds", int64(d/time.Second))
	}
	if m < 120 {
		return fmt.Sprintf("%dm", m)
	}
	if h := int64(d / time.Hour); h < 48 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dd", int64(d/(24*time.Hour)))
}

// javaInstant is Java's Instant.toString: ISO-8601 in UTC, the fraction in
// groups of three digits, none when it is zero.
func javaInstant(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	n := t.Nanosecond()
	switch {
	case n == 0:
		return base + "Z"
	case n%1_000_000 == 0:
		return fmt.Sprintf("%s.%03dZ", base, n/1_000_000)
	case n%1_000 == 0:
		return fmt.Sprintf("%s.%06dZ", base, n/1_000)
	}
	return fmt.Sprintf("%s.%09dZ", base, n)
}

// micros is an instant as the database keeps it: whole microseconds.
func micros(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

// jduration is a Java Duration: seconds and a nanosecond adjustment in
// [0, 1e9). It holds what a time.Duration cannot (P99999D).
type jduration struct {
	sec  int64
	nano int64
}

func fromDuration(d time.Duration) jduration {
	sec, nano := int64(d/time.Second), int64(d%time.Second)
	if nano < 0 {
		sec, nano = sec-1, nano+1e9
	}
	return jduration{sec, nano}
}

func (j jduration) positive() bool { return j.sec > 0 || (j.sec == 0 && j.nano > 0) }

func (j jduration) cmp(o jduration) int {
	switch {
	case j.sec != o.sec:
		if j.sec < o.sec {
			return -1
		}
		return 1
	case j.nano != o.nano:
		if j.nano < o.nano {
			return -1
		}
		return 1
	}
	return 0
}

// duration is the time.Duration of j; call it only within MaxTimeout.
func (j jduration) duration() time.Duration {
	return time.Duration(j.sec)*time.Second + time.Duration(j.nano)
}

// String is Java's Duration.toString: PT8H, PT1H30M, PT0.5S, PT-1H, PT0S.
func (j jduration) String() string {
	if j.sec == 0 && j.nano == 0 {
		return "PT0S"
	}
	total := j.sec
	if total < 0 && j.nano > 0 {
		total++
	}
	hours := total / 3600
	minutes := (total % 3600) / 60
	secs := total % 60
	var b strings.Builder
	b.WriteString("PT")
	if hours != 0 {
		fmt.Fprintf(&b, "%dH", hours)
	}
	if minutes != 0 {
		fmt.Fprintf(&b, "%dM", minutes)
	}
	if secs == 0 && j.nano == 0 && b.Len() > 2 {
		return b.String()
	}
	if j.sec < 0 && j.nano > 0 && secs == 0 {
		b.WriteString("-0")
	} else {
		b.WriteString(strconv.FormatInt(secs, 10))
	}
	if j.nano > 0 {
		var frac int64
		if j.sec < 0 {
			frac = 2*1e9 - j.nano
		} else {
			frac = j.nano + 1e9
		}
		f := strings.TrimRight(strconv.FormatInt(frac, 10), "0")
		b.WriteString("." + f[1:])
	}
	b.WriteByte('S')
	return b.String()
}

var isoDuration = regexp.MustCompile(`(?i)^([-+]?)P(?:([-+]?[0-9]+)D)?(T(?:([-+]?[0-9]+)H)?(?:([-+]?[0-9]+)M)?(?:([-+]?[0-9]+)(?:[.,]([0-9]{0,9}))?S)?)?$`)

// parseISODuration is Java's Duration.parse: PnDTnHnMn.nS, each part signed.
func parseISODuration(text string) (jduration, bool) {
	m := isoDuration.FindStringSubmatch(text)
	if m == nil || strings.EqualFold(m[3], "T") {
		return jduration{}, false
	}
	if m[2] == "" && m[4] == "" && m[5] == "" && m[6] == "" {
		return jduration{}, false
	}
	part := func(s string, unit int64) (int64, bool) {
		if s == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || (n != 0 && (n > math.MaxInt64/unit || n < math.MinInt64/unit)) {
			return 0, false
		}
		return n * unit, true
	}
	days, ok1 := part(m[2], 86400)
	hours, ok2 := part(m[4], 3600)
	mins, ok3 := part(m[5], 60)
	secs, ok4 := part(m[6], 1)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return jduration{}, false
	}
	var nanos int64
	if m[7] != "" {
		f := (m[7] + "000000000")[:9]
		nanos, _ = strconv.ParseInt(f, 10, 64)
		if strings.HasPrefix(m[6], "-") {
			nanos = -nanos
		}
	}
	sum := days
	for _, p := range []int64{hours, mins, secs} {
		if (p > 0 && sum > math.MaxInt64-p) || (p < 0 && sum < math.MinInt64-p) {
			return jduration{}, false
		}
		sum += p
	}
	sec, nano := sum, nanos
	if nano < 0 {
		sec, nano = sec-1, nano+1e9
	}
	j := jduration{sec, nano}
	if m[1] == "-" {
		j = jduration{-j.sec, -j.nano}
		if j.nano < 0 {
			j.sec, j.nano = j.sec-1, j.nano+1e9
		}
	}
	return j, true
}

// javaWhitespace is Java's Character.isWhitespace.
func javaWhitespace(r rune) bool {
	switch r {
	case 0xa0, 0x2007, 0x202f, 0x85:
		return false
	case 0x1c, 0x1d, 0x1e, 0x1f:
		return true
	}
	return unicode.IsSpace(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Zs)
}

// javaTrim is Java's String.trim: every character up to the space removed
// from both ends.
func javaTrim(s string) string { return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' }) }

// javaBlank is Java's String.isBlank.
func javaBlank(s string) bool { return strings.TrimFunc(s, javaWhitespace) == "" }
