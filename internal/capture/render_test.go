package capture

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// The Java CaptureGoalRendererTest, case by case.

var received = time.Date(2026, 7, 14, 12, 0, 11, 0, time.UTC)

func s(v string) *string   { return &v }
func n(v int64) *int64     { return &v }
func f(v float64) *float64 { return &v }

func fullContent() Content {
	return Content{
		CapturedAt:        s("2026-07-14T11:59:58Z"),
		SourceWorkspaceID: s("main"),
		Page: &Page{URL: s("http://app.example/greeting/anna"), AppPath: s("greeting/anna"),
			RoutePattern: s("greeting/:name"), Title: s("Greeting")},
		Environment: &Environment{ViewportWidth: n(1440), ViewportHeight: n(900), DevicePixelRatio: f(2.0),
			UserAgent: s("Mozilla/5.0"), PrefersColorScheme: s("dark")},
		DOM: &Fragment{HTML: "<html><body>hello</body></html>", Bytes: 31},
		Selection: &Selection{Fragment: Fragment{HTML: "<app-greeting><button>Go</button></app-greeting>", Bytes: 48},
			Selector: s("#go"), Tag: s("button"), Component: s("app-greeting")},
		StateJSON: s("{\n  \"cart\" : { }\n}"),
	}
}

func contains(t *testing.T, goal string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(goal, w) {
			t.Fatalf("no %q in\n%s", w, goal)
		}
	}
}

func lacks(t *testing.T, goal string, want ...string) {
	t.Helper()
	for _, w := range want {
		if strings.Contains(goal, w) {
			t.Fatalf("%q in\n%s", w, goal)
		}
	}
}

func TestRendersFullTemplate(t *testing.T) {
	goal := Renderer{}.Render(fullContent(), received)
	if !strings.HasPrefix(goal, "# Captured from the running app — 2026-07-14 12:00 UTC\n") {
		t.Fatalf("header: %s", goal)
	}
	contains(t, goal, "**Where**: `greeting/anna` (route `greeting/:name`)", "http://app.example/greeting/anna",
		"**Source workspace**: `main`", "**Viewport**: 1440×900 @2x, dark", "**Captured**: 2026-07-14T11:59:58Z",
		"## App state at capture", "```json\n{\n  \"cart\" : { }\n}\n```", "## Selected component (style-frozen)",
		"**Picked**: `button` in `app-greeting` — `#go`", "<app-greeting><button>Go</button></app-greeting>",
		"## Rendered DOM (style-frozen)", "<details><summary>", "<html><body>hello</body></html>", "</details>")
	if strings.Index(goal, "## Selected component") > strings.Index(goal, "## Rendered DOM (style-frozen)") {
		t.Fatal("the selected component renders after the DOM")
	}
	lacks(t, goal, "truncated at")
	// The provenance line, whole.
	contains(t, goal, "**Where**: `greeting/anna` (route `greeting/:name`) — http://app.example/greeting/anna\n"+
		"**Source workspace**: `main` · **Viewport**: 1440×900 @2x, dark · **Captured**: 2026-07-14T11:59:58Z\n")
}

func TestOmitsSelectionSectionWhenAbsent(t *testing.T) {
	goal := Renderer{}.Render(Content{DOM: &Fragment{HTML: "<html/>", Bytes: 7}}, received)
	lacks(t, goal, "## Selected component")
}

func TestSelectionProvenanceOmitsComponentWhenNoAppAncestor(t *testing.T) {
	goal := Renderer{}.Render(Content{Selection: &Selection{Fragment: Fragment{HTML: "<p>x</p>", Bytes: 8},
		Selector: s("#p"), Tag: s("p")}}, received)
	contains(t, goal, "## Selected component (style-frozen)", "**Picked**: `p` — `#p`")
	lacks(t, goal, " in `")
}

func TestOmitsStateSectionWhenAbsent(t *testing.T) {
	goal := Renderer{}.Render(Content{DOM: &Fragment{HTML: "<html/>", Bytes: 7}}, received)
	lacks(t, goal, "## App state at capture")
	contains(t, goal, "**Source workspace**: —")
}

func TestToleratesFullySparsePayload(t *testing.T) {
	goal := Renderer{}.Render(Content{}, received)
	contains(t, goal, "# Captured from the running app — 2026-07-14 12:00 UTC", "*No DOM captured.*")
	lacks(t, goal, "**Where**")
}

func TestTruncatesDomAtByteCapWithMarker(t *testing.T) {
	dom := "<html>" + strings.Repeat("x", 500) + "</html>"
	goal := Renderer{DOMMaxBytes: 64}.Render(Content{DOM: &Fragment{HTML: dom, Bytes: int64(len(dom))}}, received)
	contains(t, goal, "truncated at 0 kB",
		"*Truncated at 64 bytes (DOM was 513 bytes; config `qits.capture.goal-dom-max-bytes`).*", "</details>")
	bodies := fencedBodies(t, goal)
	if len(bodies) == 0 || len(bodies[0]) > 64 {
		t.Fatalf("bodies %q", bodies)
	}
}

func TestTruncationNeverSplitsMultiByteCharacters(t *testing.T) {
	dom := strings.Repeat("é", 100)
	if got := UTF8Truncate(dom, 63); got != strings.Repeat("é", 31) {
		t.Fatalf("%q", got)
	}
	if got := UTF8Truncate("a"+strings.Repeat("🙂", 5), 12); got != "a"+strings.Repeat("🙂", 2) {
		t.Fatalf("%q", got)
	}
	if got := UTF8Truncate(dom, 200); got != dom {
		t.Fatalf("%q", got)
	}
}

func TestFencesOutgrowBacktickRunsInBody(t *testing.T) {
	dom := "<code>``` ````` `</code>"
	goal := Renderer{}.Render(Content{DOM: &Fragment{HTML: dom, Bytes: int64(len(dom))},
		StateJSON: s("{\"snippet\": \"````\"}")}, received)
	bodies := fencedBodies(t, goal)
	if len(bodies) != 2 {
		t.Fatalf("state and DOM blocks must both survive as single fences: %q", bodies)
	}
	if !strings.Contains(bodies[0]+bodies[1], dom) {
		t.Fatalf("the DOM is not in a block: %q", bodies)
	}
}

func TestTruncationInsideBacktickRunKeepsFencesBalanced(t *testing.T) {
	dom := strings.Repeat("x", 60) + strings.Repeat("`", 20)
	goal := Renderer{DOMMaxBytes: 70}.Render(Content{DOM: &Fragment{HTML: dom, Bytes: int64(len(dom))}}, received)
	if bodies := fencedBodies(t, goal); len(bodies) != 1 {
		t.Fatalf("%q", bodies)
	}
}

// A value holding a backtick is written bare rather than breaking its span.
func TestACodeSpanFallsBackToTheBareValue(t *testing.T) {
	goal := Renderer{}.Render(Content{SourceWorkspaceID: s("a`b")}, received)
	contains(t, goal, "**Source workspace**: a`b")
}

// A device pixel ratio that is not whole prints as Java prints a double.
func TestAFractionalPixelRatio(t *testing.T) {
	goal := Renderer{}.Render(Content{Environment: &Environment{ViewportWidth: n(390), ViewportHeight: n(844),
		DevicePixelRatio: f(2.625)}}, received)
	contains(t, goal, "**Viewport**: 390×844 @2.625x")
	lacks(t, goal, "2.625x,")
}

var opener = regexp.MustCompile("(?m)^(`{3,})(\\w*)$")

// fencedBodies extracts the fenced blocks' bodies, failing on an opener
// with no closer of the same length.
func fencedBodies(t *testing.T, md string) []string {
	t.Helper()
	var bodies []string
	from := 0
	for {
		loc := opener.FindStringSubmatchIndex(md[from:])
		if loc == nil {
			return bodies
		}
		fence := md[from+loc[2] : from+loc[3]]
		bodyStart := from + loc[1] + 1
		end := strings.Index(md[bodyStart-1:], "\n"+fence+"\n")
		if end < 0 {
			t.Fatalf("unclosed fence at %d", from+loc[0])
		}
		closeAt := bodyStart - 1 + end
		bodies = append(bodies, strings.TrimRight(md[bodyStart:closeAt+1], " \n\t"))
		from = closeAt + len(fence) + 2
	}
}

// The state prints as Jackson's default pretty printer prints it.
func TestPrettyJSONIsJacksonsDefaultPrettyPrinter(t *testing.T) {
	for in, want := range map[string]string{
		`{"cart":{"items":2}}`:            "{\n  \"cart\" : {\n    \"items\" : 2\n  }\n}",
		`{"cart":{}}`:                     "{\n  \"cart\" : { }\n}",
		`{"a":[1,"x",{"b":null}],"e":[]}`: "{\n  \"a\" : [ 1, \"x\", {\n    \"b\" : null\n  } ],\n  \"e\" : [ ]\n}",
		`{"z":1,"a":true}`:                "{\n  \"z\" : 1,\n  \"a\" : true\n}",
		`"<b>&"`:                          `"<b>&"`,
		`1.50`:                            `1.50`,
	} {
		got, err := PrettyJSON([]byte(in))
		if err != nil || got != want {
			t.Errorf("%s:\n%s\nwant\n%s (%v)", in, got, want, err)
		}
	}
	for _, bad := range []string{`{`, `{"a":1}{}`, strings.Repeat("[", 300) + strings.Repeat("]", 300)} {
		if _, err := PrettyJSON([]byte(bad)); err == nil {
			t.Errorf("%.20s: no error", bad)
		}
	}
}

func TestTheTitleNamesThePage(t *testing.T) {
	for _, c := range []struct {
		page *Page
		want string
	}{
		{&Page{Title: s("Greeting"), RoutePattern: s("greeting/:name")}, "Captured: Greeting"},
		{&Page{Title: s("  "), RoutePattern: s("greeting/:name")}, "Captured: greeting/:name"},
		{&Page{AppPath: s("greeting/anna")}, "Captured: greeting/anna"},
		{nil, "Captured: a page"},
		{&Page{Title: s(strings.Repeat("é", 300))}, "Captured: " + strings.Repeat("é", 190)},
	} {
		if got := TitleOf(Content{Page: c.page}); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}
