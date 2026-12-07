// Package capture is the capture ingest (qits-3347): a running app's browser
// posts a snapshot of its page, and the service files a ticket in
// qits-projects with the rendered snapshot as its impetus (qits-1152, D25). No
// workspace, no branch and no agent. It is the Java CaptureResource,
// CaptureCorsRoute, CaptureService, CaptureGoalRenderer and HttpWorkFiler.
package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Content is a capture's content (Java CaptureContent). Every field may be
// absent.
type Content struct {
	CapturedAt        *string
	SourceWorkspaceID *string
	Page              *Page
	Environment       *Environment
	DOM               *Fragment
	Selection         *Selection
	// StateJSON is the app's state, pretty-printed.
	StateJSON *string
}

// Page is where the capture was taken.
type Page struct {
	URL, AppPath, RoutePattern, Title *string
}

// Environment is the capturing browser.
type Environment struct {
	ViewportWidth, ViewportHeight *int64
	DevicePixelRatio              *float64
	UserAgent, PrefersColorScheme *string
}

// Fragment is a style-frozen HTML fragment.
type Fragment struct {
	HTML            string
	ClientTruncated bool
	// Bytes is its size as the client measured it.
	Bytes int64
}

// Selection is the picked component's fragment and the pick.
type Selection struct {
	Fragment
	Selector, Tag, Component *string
}

// DefaultDOMMaxBytes caps each fragment in the goal (qits.capture.goal-dom-max-bytes).
const DefaultDOMMaxBytes = 262_144

// Renderer renders a capture into the ticket's markdown.
type Renderer struct {
	// DOMMaxBytes caps each embedded fragment, in UTF-8 bytes.
	DOMMaxBytes int
}

// Render is the goal: a header with the receive time, where and how the page
// was captured, the app's state as fenced JSON, and the frozen fragments in
// collapsed blocks. It stays well-formed markdown whatever the payload holds:
// a fence is longer than any backtick run in its body, and a fragment is cut
// before its closing fence is written.
func (r Renderer) Render(c Content, receivedAt time.Time) string {
	var goal strings.Builder
	goal.WriteString("# Captured from the running app — " + receivedAt.UTC().Format("2006-01-02 15:04") + " UTC\n\n")
	if line, ok := whereLine(c.Page); ok {
		goal.WriteString(line + "\n")
	}
	goal.WriteString(provenanceLine(c) + "\n")
	if c.StateJSON != nil {
		goal.WriteString("\n## App state at capture\n\n" + FencedBlock("json", *c.StateJSON) + "\n")
	}
	if c.Selection != nil {
		goal.WriteString("\n## Selected component (style-frozen)\n\n" + selectionProvenance(*c.Selection) + "\n\n" +
			r.frozenSection(c.Selection.Fragment, "selection"))
	}
	goal.WriteString("\n## Rendered DOM (style-frozen)\n\n")
	if c.DOM == nil {
		goal.WriteString("*No DOM captured.*\n")
	} else {
		goal.WriteString(r.frozenSection(*c.DOM, "DOM"))
	}
	return goal.String()
}

func selectionProvenance(s Selection) string {
	line := "**Picked**: "
	if s.Tag == nil {
		line += "—"
	} else {
		line += codeSpan(*s.Tag)
	}
	if s.Component != nil {
		line += " in " + codeSpan(*s.Component)
	}
	if s.Selector != nil {
		line += " — " + codeSpan(*s.Selector)
	}
	return line
}

func whereLine(p *Page) (string, bool) {
	if p == nil {
		return "", false
	}
	var parts []string
	if p.AppPath != nil {
		parts = append(parts, codeSpan(*p.AppPath))
	}
	if p.RoutePattern != nil {
		parts = append(parts, "(route "+codeSpan(*p.RoutePattern)+")")
	}
	line := "**Where**: "
	if len(parts) == 0 {
		line += "—"
	} else {
		line += strings.Join(parts, " ")
	}
	if p.URL != nil {
		line += " — " + *p.URL
	}
	return line, true
}

func provenanceLine(c Content) string {
	source := "—"
	if c.SourceWorkspaceID != nil {
		source = codeSpan(*c.SourceWorkspaceID)
	}
	segments := []string{"**Source workspace**: " + source}
	if v, ok := viewportSegment(c.Environment); ok {
		segments = append(segments, v)
	}
	if c.CapturedAt != nil {
		segments = append(segments, "**Captured**: "+*c.CapturedAt)
	}
	return strings.Join(segments, " · ")
}

func viewportSegment(e *Environment) (string, bool) {
	if e == nil || e.ViewportWidth == nil || e.ViewportHeight == nil {
		return "", false
	}
	s := fmt.Sprintf("**Viewport**: %d×%d", *e.ViewportWidth, *e.ViewportHeight)
	if e.DevicePixelRatio != nil {
		s += " @" + compactNumber(*e.DevicePixelRatio) + "x"
	}
	if e.PrefersColorScheme != nil {
		s += ", " + *e.PrefersColorScheme
	}
	return s, true
}

func (r Renderer) maxBytes() int {
	if r.DOMMaxBytes <= 0 {
		return DefaultDOMMaxBytes
	}
	return r.DOMMaxBytes
}

// frozenSection is a fragment in a collapsed <details> block, cut to the cap
// before its fence closes.
func (r Renderer) frozenSection(f Fragment, noun string) string {
	limit := r.maxBytes()
	embedded := UTF8Truncate(f.HTML, limit)
	truncatedHere := len(embedded) < len(f.HTML)
	summary := "~" + strconv.FormatInt(kiB(int64(len(embedded))), 10) + " kB"
	if truncatedHere {
		summary += ", truncated at " + strconv.FormatInt(kiB(int64(limit)), 10) + " kB"
	}
	if f.ClientTruncated {
		summary += " (already truncated client-side)"
	}
	var section strings.Builder
	section.WriteString("<details><summary>" + summary + "</summary>\n\n" + FencedBlock("html", embedded) + "\n")
	if truncatedHere {
		section.WriteString(fmt.Sprintf("\n*Truncated at %d bytes (%s was %d bytes; config `qits.capture.goal-dom-max-bytes`).*\n",
			limit, noun, f.Bytes))
	}
	section.WriteString("</details>\n")
	return section.String()
}

// FencedBlock fences body with more backticks than its longest backtick run,
// so the body cannot close the block early.
func FencedBlock(info, body string) string {
	fence := strings.Repeat("`", max(3, longestBacktickRun(body)+1))
	return fence + info + "\n" + body + "\n" + fence + "\n"
}

func longestBacktickRun(s string) int {
	longest, run := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// UTF8Truncate cuts s to at most maxBytes UTF-8 bytes without splitting a
// character.
func UTF8Truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i, r := range s {
		size := utf8.RuneLen(r)
		if size < 0 {
			size = 3 // an invalid byte becomes U+FFFD
		}
		if n+size > maxBytes {
			return s[:i]
		}
		n += size
	}
	return s
}

// codeSpan is an inline code span, or the bare value when it holds a
// backtick.
func codeSpan(s string) string {
	if strings.Contains(s, "`") {
		return s
	}
	return "`" + s + "`"
}

// compactNumber prints 2.0 as 2 and 1.5 as 1.5, as Java does.
func compactNumber(d float64) string {
	if d == math.Trunc(d) && !math.IsInf(d, 0) && math.Abs(d) < 1e18 {
		return strconv.FormatInt(int64(d), 10)
	}
	return javaDouble(d)
}

// javaDouble is Java's Double.toString for the values a viewport carries.
func javaDouble(d float64) string {
	abs := math.Abs(d)
	if abs >= 1e-3 && abs < 1e7 {
		s := strconv.FormatFloat(d, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	s := strconv.FormatFloat(d, 'E', -1, 64)
	mant, exp, _ := strings.Cut(s, "E")
	if !strings.Contains(mant, ".") {
		mant += ".0"
	}
	return mant + "E" + strings.TrimPrefix(strings.TrimPrefix(exp, "+"), "0")
}

func kiB(bytes int64) int64 { return int64(math.Round(float64(bytes) / 1024.0)) }

// --- the state, printed as Jackson's default pretty printer does ---

// PrettyJSON prints a JSON value as Jackson's writerWithDefaultPrettyPrinter:
// objects one field per line indented by two, "key" : value, arrays on one
// line ([ 1, 2 ]), empty ones as { } and [ ]. Keys keep their order.
func PrettyJSON(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out strings.Builder
	if err := pretty(dec, &out, 0, 0); err != nil {
		return "", err
	}
	if _, err := dec.Token(); err == nil {
		return "", fmt.Errorf("more than one JSON value")
	}
	return out.String(), nil
}

// maxNesting bounds how deep a state nests, objects and arrays together.
const maxNesting = 200

// pretty prints one value. depth is the indent; nest counts every enclosing
// object and array.
func pretty(dec *json.Decoder, out *strings.Builder, depth, nest int) error {
	if nest > maxNesting {
		return fmt.Errorf("the state nests too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			if !dec.More() {
				_, err := dec.Token()
				out.WriteString("{ }")
				return err
			}
			out.WriteString("{")
			first := true
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				if !first {
					out.WriteString(",")
				}
				first = false
				out.WriteString("\n" + strings.Repeat("  ", depth+1) + quote(k.(string)) + " : ")
				if err := pretty(dec, out, depth+1, nest+1); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			out.WriteString("\n" + strings.Repeat("  ", depth) + "}")
		case '[':
			if !dec.More() {
				_, err := dec.Token()
				out.WriteString("[ ]")
				return err
			}
			out.WriteString("[ ")
			first := true
			for dec.More() {
				if !first {
					out.WriteString(", ")
				}
				first = false
				if err := pretty(dec, out, depth, nest+1); err != nil {
					return err
				}
			}
			if _, err := dec.Token(); err != nil {
				return err
			}
			out.WriteString(" ]")
		}
	case string:
		out.WriteString(quote(t))
	case json.Number:
		out.WriteString(t.String())
	case bool:
		out.WriteString(strconv.FormatBool(t))
	case nil:
		out.WriteString("null")
	}
	return nil
}

// quote is a JSON string as Jackson writes it: no HTML escaping.
func quote(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
