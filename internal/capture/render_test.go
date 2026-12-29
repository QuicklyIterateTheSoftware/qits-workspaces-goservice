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
		Note:              s("Save button overlaps the footer\nHappens at 1440px width."),
		Page: &Page{URL: s("http://app.example/greeting/anna"), AppPath: s("greeting/anna"),
			RoutePattern: s("greeting/:name"), Title: s("The qits platform")},
		Environment: &Environment{ViewportWidth: n(1440), ViewportHeight: n(900), DevicePixelRatio: f(2.0),
			UserAgent: s("Mozilla/5.0"), PrefersColorScheme: s("dark")},
		Screenshot: &Screenshot{MimeType: "image/png", Data: []byte("\x89PNG\r\n\x1a\nfake"), Width: n(1440), Height: n(900)},
		DOM:        &Fragment{HTML: "<html><body>hello</body></html>", Bytes: 31},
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

func TestRendersShortImpetusWithoutFrozenHTML(t *testing.T) {
	goal := Renderer{}.Render(fullContent(), received)
	if !strings.HasPrefix(goal, "# Captured from the running app — 2026-07-14 12:00 UTC\n") {
		t.Fatalf("header: %s", goal)
	}
	contains(t, goal,
		"## Note\n\nSave button overlaps the footer\nHappens at 1440px width.",
		"**Where**: `greeting/anna` (route `greeting/:name`) — http://app.example/greeting/anna",
		"**Picked**: `button` in `app-greeting` — `#go`",
		"**Source workspace**: `main` · **Viewport**: 1440×900 @2x, dark · **Captured**: 2026-07-14T11:59:58Z",
		"## Attachments",
		"- `screenshot.png` (`image/png`, 12 B, 1440×900)",
		"- `capture.html` (`text/html`,",
		"## App state at capture", "```json\n{\n  \"cart\" : { }\n}\n```")
	lacks(t, goal, "<html><body>hello</body></html>", "<app-greeting>", "<details>")
}

func TestImpetusStaysShortEvenWithHugeFrozenDOM(t *testing.T) {
	hugeDOM := "<html><body>" + strings.Repeat("<div>content</div>", 10_000) + "</body></html>"
	goal := Renderer{}.Render(Content{
		Page: &Page{URL: s("http://app.example/work/qits-1"), AppPath: s("work/qits-1"), RoutePattern: s("work/:id")},
		DOM:  &Fragment{HTML: hugeDOM, Bytes: int64(len(hugeDOM)), ClientTruncated: true},
	}, received)
	if len(goal) > 2048 {
		t.Fatalf("impetus too large: %d bytes", len(goal))
	}
	contains(t, goal, "`capture.html`", "truncated client-side")
	lacks(t, goal, "<div>content</div>")
}

func TestLargeStateIsAttachedInsteadOfInlined(t *testing.T) {
	bigState := `{"blob":"` + strings.Repeat("a", StateInlineMaxBytes+100) + `"}`
	c := Content{
		DOM:       &Fragment{HTML: "<html/>", Bytes: 7},
		StateJSON: &bigState,
	}
	goal := Renderer{}.Render(c, received)
	lacks(t, goal, "## App state at capture", strings.Repeat("a", 50))
	contains(t, goal, "`state.json` (`application/json`")

	atts := AttachmentsOf(c)
	if len(atts) != 2 || atts[0].Filename != "capture.html" || atts[1].Filename != "state.json" {
		t.Fatalf("attachments: %+v", atts)
	}
	if string(atts[1].Data) != bigState {
		t.Fatalf("state.json content mismatch")
	}
}

func TestAttachmentsOfHandlesPickedFirstAndLegacyHTML(t *testing.T) {
	pickedFirst := `<html data-qits-picked="true"><body>picked first</body></html>`
	atts := AttachmentsOf(Content{
		DOM:       &Fragment{HTML: pickedFirst, Bytes: int64(len(pickedFirst))},
		Selection: &Selection{Fragment: Fragment{HTML: "<button>x</button>", Bytes: 18}},
	})
	if len(atts) != 1 || atts[0].Filename != "capture.html" || string(atts[0].Data) != pickedFirst {
		t.Fatalf("picked-first html should not duplicate selection: %+v", atts)
	}

	legacy := AttachmentsOf(Content{
		DOM:       &Fragment{HTML: "<html><body>page</body></html>", Bytes: 30},
		Selection: &Selection{Fragment: Fragment{HTML: "<app-x/>", Bytes: 8}},
	})
	if len(legacy) != 1 || !strings.HasPrefix(string(legacy[0].Data), "<!-- Selected component -->\n<app-x/>") {
		t.Fatalf("legacy html should place selection first: %q", string(legacy[0].Data))
	}
}

func TestOmitsSelectionWhenAbsent(t *testing.T) {
	goal := Renderer{}.Render(Content{DOM: &Fragment{HTML: "<html/>", Bytes: 7}}, received)
	lacks(t, goal, "**Picked**:")
}

func TestSelectionProvenanceOmitsComponentWhenNoAppAncestor(t *testing.T) {
	goal := Renderer{}.Render(Content{Selection: &Selection{Fragment: Fragment{HTML: "<p>x</p>", Bytes: 8},
		Selector: s("#p"), Tag: s("p")}}, received)
	contains(t, goal, "**Picked**: `p` — `#p`")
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
	lacks(t, goal, "**Where**", "## Attachments")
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
	goal := Renderer{}.Render(Content{DOM: &Fragment{HTML: "<html/>", Bytes: 7},
		StateJSON: s("{\"snippet\": \"````\"}")}, received)
	bodies := fencedBodies(t, goal)
	if len(bodies) != 1 || !strings.Contains(bodies[0], "````") {
		t.Fatalf("state block must survive as a single fence: %q", bodies)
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

func TestTheTitleNamesTheCapture(t *testing.T) {
	for _, c := range []struct {
		content Content
		want    string
	}{
		{Content{Note: s("  \nButton clips on mobile\nMore context"), Page: &Page{Title: s("The qits platform"), RoutePattern: s("work/:id")}},
			"Captured: Button clips on mobile"},
		{Content{Page: &Page{Title: s("The qits platform"), RoutePattern: s("work/:id"), AppPath: s("work/qits-1")},
			Selection: &Selection{Component: s("app-work-detail"), Tag: s("button")}},
			"Captured: work/:id (app-work-detail)"},
		{Content{Page: &Page{Title: s("The qits platform"), AppPath: s("greeting/anna")},
			Selection: &Selection{Tag: s("button")}},
			"Captured: greeting/anna (button)"},
		{Content{Page: &Page{Title: s("The qits platform"), RoutePattern: s("greeting/:name")}},
			"Captured: greeting/:name"},
		{Content{Page: &Page{AppPath: s("greeting/anna")}},
			"Captured: greeting/anna"},
		{Content{Page: &Page{Title: s("Greeting")}},
			"Captured: Greeting"},
		{Content{},
			"Captured: a page"},
		{Content{Note: s(strings.Repeat("é", 300))},
			"Captured: " + strings.Repeat("é", 190)},
	} {
		if got := TitleOf(c.content); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}
