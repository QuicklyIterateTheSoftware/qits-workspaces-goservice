package capture_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The Java CaptureResourceTest, case by case, and the desk binding.

type filing struct{ project, title, impetus string }

type uploaded struct {
	qualifiedID string
	attachment  capture.Attachment
}

type filer struct {
	mu          sync.Mutex
	all         []filing
	attachments []uploaded
	fail        error
	attachFail  error
}

func (f *filer) File(_ context.Context, project, title, impetus string) (capture.Filed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return capture.Filed{}, f.fail
	}
	f.all = append(f.all, filing{project, title, impetus})
	return capture.Filed{QualifiedID: "qits-1"}, nil
}

func (f *filer) Attach(_ context.Context, qualifiedID string, attachment capture.Attachment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attachFail != nil {
		return f.attachFail
	}
	f.attachments = append(f.attachments, uploaded{qualifiedID, attachment})
	return nil
}

func (f *filer) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.all) }

const noProjectRepo = "00000000-0000-4000-8000-0000000000aa"

type server struct {
	url   string
	idp   *testkit.Idp
	admin string
	filer *filer
	repos *lt.Repos
}

func start(t *testing.T, maxPayload int64) *server {
	t.Helper()
	s := &server{idp: testkit.NewIdp(t), filer: &filer{}, repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
		lt.RepoID:     {ID: lt.RepoID, Name: "invoices", ProjectID: lt.ProjectID, MainBranch: "master"},
		noProjectRepo: {ID: noProjectRepo, Name: "loose"},
	}}}
	in := &capture.Ingest{Repositories: s.repos, Filer: s.filer, MaxPayload: maxPayload,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return time.Date(2026, 7, 14, 14, 32, 20, 0, time.UTC) }}
	mux := http.NewServeMux()
	apigen.RegisterCaptureResource(mux, in, apitest.Gate(s.idp.Validator()), apitest.Failed)
	srv := httptest.NewServer(capture.CORS(mux))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.admin = s.idp.Mint(t, api.Admin)
	return s
}

func payload(repoID string) []byte {
	html := `<html style="color: black"><body>hello anna</body></html>`
	sel := `<app-greeting style="color: black"><button>Go</button></app-greeting>`
	raw, _ := json.Marshal(map[string]any{
		"capturedAt": "2026-07-14T14:32:11Z",
		"identity":   map[string]any{"qits.repository.id": repoID, "qits.workspace.id": "master"},
		"page": map[string]any{"url": "http://app.example:4200/greeting/anna", "appPath": "greeting/anna",
			"routePattern": "greeting/:name", "title": "Greeting"},
		"environment": map[string]any{"viewport": map[string]any{"width": 1440, "height": 900, "devicePixelRatio": 2},
			"userAgent": "Mozilla/5.0 (Test)", "prefersColorScheme": "dark"},
		"dom": map[string]any{"html": html, "truncated": false, "bytes": len(html)},
		"selection": map[string]any{"html": sel, "truncated": false, "bytes": len(sel), "selector": "#go", "tag": "button",
			"component": "app-greeting"},
		"state": map[string]any{"cart": map[string]any{"items": 2}},
	})
	return raw
}

func gz(t *testing.T, data []byte) []byte {
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	w.Close()
	return out.Bytes()
}

func (s *server) post(t *testing.T, bearer string, body []byte, header map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.url+capture.Path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func message(t *testing.T, res *http.Response) string {
	t.Helper()
	var p struct{ Message string }
	raw, _ := io.ReadAll(res.Body)
	_ = json.Unmarshal(raw, &p)
	return p.Message
}

func TestCaptureFilesATicketAndCreatesNoWorkspace(t *testing.T) {
	s := start(t, 0)
	res := s.post(t, s.admin, payload(lt.RepoID), map[string]string{"Origin": "http://app.example:4200"})
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusCreated ||
		string(bytes.TrimSpace(raw)) != `{"work":{"qualifiedId":"qits-1"}}` {
		t.Fatalf("%d %s", res.StatusCode, raw)
	}
	f := s.filer.all[0]
	if f.project != lt.ProjectID || f.title != "Captured: greeting/:name (app-greeting)" {
		t.Fatalf("%+v", f)
	}
	for _, want := range []string{"greeting/:name", "http://app.example:4200/greeting/anna", "## App state at capture",
		"**Picked**: `button` in `app-greeting` — `#go`", "## Attachments", "`capture.html`",
		"# Captured from the running app — 2026-07-14 14:32 UTC", "\"cart\" : {\n    \"items\" : 2\n  }",
		"**Viewport**: 1440×900 @2x, dark"} {
		if !strings.Contains(f.impetus, want) {
			t.Fatalf("no %q in\n%s", want, f.impetus)
		}
	}
	if strings.Contains(f.impetus, "hello anna") {
		t.Fatalf("frozen HTML must not be embedded in impetus:\n%s", f.impetus)
	}
	if len(s.filer.attachments) != 1 || s.filer.attachments[0].qualifiedID != "qits-1" ||
		s.filer.attachments[0].attachment.Filename != "capture.html" ||
		!strings.Contains(string(s.filer.attachments[0].attachment.Data), "hello anna") {
		t.Fatalf("attachments: %+v", s.filer.attachments)
	}
}

func TestCaptureWithNoteScreenshotAndLargeStateUploadsAttachments(t *testing.T) {
	s := start(t, 0)
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	html := `<html data-qits-picked="true"><body>picked element first</body></html>`
	bigState := map[string]any{"items": strings.Repeat("x", capture.StateInlineMaxBytes+200)}
	body, _ := json.Marshal(map[string]any{
		"capturedAt": "2026-07-14T14:32:11Z",
		"note":       "Header overlaps table\nSeen on Firefox.",
		"identity":   map[string]any{"qits.repository.id": lt.RepoID, "qits.workspace.id": "main"},
		"page": map[string]any{"url": "http://app.example/work/qits-1", "appPath": "work/qits-1",
			"routePattern": "work/:id", "title": "The qits platform"},
		"environment": map[string]any{"viewport": map[string]any{"width": 1280, "height": 720}},
		"screenshot": map[string]any{
			"mimeType":   "image/png",
			"dataBase64": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
			"width":      1280,
			"height":     720,
		},
		"dom":       map[string]any{"html": html, "truncated": false, "bytes": len(html)},
		"selection": map[string]any{"selector": "table.list", "tag": "table", "component": "app-work-list"},
		"state":     bigState,
	})
	res := s.post(t, s.admin, body, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("%d", res.StatusCode)
	}
	f := s.filer.all[0]
	if f.title != "Captured: Header overlaps table" {
		t.Fatalf("title: %q", f.title)
	}
	if len(f.impetus) > 2048 {
		t.Fatalf("impetus too large: %d bytes", len(f.impetus))
	}
	if !strings.Contains(f.impetus, "Header overlaps table") ||
		!strings.Contains(f.impetus, "`screenshot.png`") ||
		!strings.Contains(f.impetus, "`capture.html`") ||
		!strings.Contains(f.impetus, "`state.json`") {
		t.Fatalf("impetus missing expected parts:\n%s", f.impetus)
	}
	if strings.Contains(f.impetus, "picked element first") || strings.Contains(f.impetus, "## App state at capture") {
		t.Fatalf("impetus should not inline HTML or large state:\n%s", f.impetus)
	}
	if len(s.filer.attachments) != 3 {
		t.Fatalf("want 3 attachments, got %d: %+v", len(s.filer.attachments), s.filer.attachments)
	}
	if s.filer.attachments[0].attachment.Filename != "screenshot.png" || !bytes.Equal(s.filer.attachments[0].attachment.Data, pngBytes) {
		t.Fatalf("screenshot attachment: %+v", s.filer.attachments[0])
	}
	if s.filer.attachments[1].attachment.Filename != "capture.html" || string(s.filer.attachments[1].attachment.Data) != html {
		t.Fatalf("html attachment: %+v", s.filer.attachments[1])
	}
	if s.filer.attachments[2].attachment.Filename != "state.json" || s.filer.attachments[2].attachment.MimeType != "application/json" {
		t.Fatalf("state attachment: %+v", s.filer.attachments[2])
	}
}

func TestCaptureAcceptsScreenshotAsDataURLString(t *testing.T) {
	s := start(t, 0)
	pngBytes := []byte("\x89PNG\r\n\x1a\nstring-shot")
	body, _ := json.Marshal(map[string]any{
		"identity":   map[string]any{"qits.repository.id": lt.RepoID},
		"screenshot": "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes),
	})
	res := s.post(t, s.admin, body, nil)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("%d", res.StatusCode)
	}
	if len(s.filer.attachments) != 1 || s.filer.attachments[0].attachment.Filename != "screenshot.png" ||
		!bytes.Equal(s.filer.attachments[0].attachment.Data, pngBytes) {
		t.Fatalf("attachments: %+v", s.filer.attachments)
	}
}

func TestUnknownOrMissingRepositoryIs404AndCreatesNothing(t *testing.T) {
	s := start(t, 0)
	for body, want := range map[string]string{
		`{"identity":{"qits.repository.id":"00000000-0000-4000-8000-0000000000bb"}}`: "Repository not found: 00000000-0000-4000-8000-0000000000bb",
		`{}`: "Capture payload names no repository",
		`{"identity":{"qits.repository.id":"  "}}`:                    "Capture payload names no repository",
		`{"identity":{"qits.repository.id":"../../etc"}}`:             "Repository not found: ../../etc",
		`{"identity":{"qits.repository.id":"` + noProjectRepo + `"}}`: "Repository " + noProjectRepo + " belongs to no project",
	} {
		res := s.post(t, s.admin, []byte(body), nil)
		if got := message(t, res); res.StatusCode != http.StatusNotFound || got != want {
			t.Fatalf("%s: %d %q", body, res.StatusCode, got)
		}
	}
	if s.filer.count() != 0 {
		t.Fatal("a refused capture filed a ticket")
	}
}

func TestOversizedPayloadIs413AndCreatesNothing(t *testing.T) {
	s := start(t, 8192)
	big, _ := json.Marshal(map[string]any{"identity": map[string]any{"qits.repository.id": lt.RepoID},
		"dom": map[string]any{"html": strings.Repeat("x", 10_000), "truncated": false, "bytes": 10_000}})
	res := s.post(t, s.admin, big, nil)
	if got := message(t, res); res.StatusCode != http.StatusRequestEntityTooLarge || got != "Capture payload exceeds 8192 bytes decompressed" {
		t.Fatalf("identity: %d %q", res.StatusCode, got)
	}
	// A gzip bomb: about 1 MB inflated from a few hundred bytes. The cap trips while it inflates.
	bomb, _ := json.Marshal(map[string]any{"identity": map[string]any{"qits.repository.id": lt.RepoID},
		"dom": map[string]any{"html": strings.Repeat("a", 1_000_000), "truncated": false, "bytes": 1_000_000}})
	wire := gz(t, bomb)
	if len(wire) > 8192 {
		t.Fatalf("the bomb is %d bytes on the wire", len(wire))
	}
	res = s.post(t, s.admin, wire, map[string]string{"Content-Encoding": "gzip"})
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("gzip: %d", res.StatusCode)
	}
	if s.filer.count() != 0 {
		t.Fatal("an oversized capture filed a ticket")
	}
}

func TestGzipAndIdentityEncodingsBothAccepted(t *testing.T) {
	s := start(t, 0)
	if res := s.post(t, s.admin, payload(lt.RepoID), nil); res.StatusCode != http.StatusCreated {
		t.Fatalf("identity: %d", res.StatusCode)
	}
	if res := s.post(t, s.admin, gz(t, payload(lt.RepoID)), map[string]string{"Content-Encoding": "gzip"}); res.StatusCode != http.StatusCreated {
		t.Fatalf("gzip: %d", res.StatusCode)
	}
	if s.filer.count() != 2 || s.filer.all[0].impetus != s.filer.all[1].impetus {
		t.Fatal("the two encodings filed different tickets")
	}
}

func TestMalformedPayloadsAre400(t *testing.T) {
	s := start(t, 0)
	for name, c := range map[string]struct {
		body []byte
		want string
	}{
		"not JSON":       {[]byte(`{"identity":`), "Malformed capture payload"},
		"a wrong type":   {[]byte(`{"identity":"x"}`), "Malformed capture payload"},
		"a broken gzip":  {append([]byte{0x1f, 0x8b}, []byte("not gzip at all")...), "Malformed gzip payload"},
		"a cut gzip":     {gz(t, payload(lt.RepoID))[:40], "Malformed gzip payload"},
		"a broken state":      {[]byte(`{"identity":{"qits.repository.id":"` + lt.RepoID + `"},"state":` + strings.Repeat("[", 300) + strings.Repeat("]", 300) + `}`), "Malformed capture state"},
		"a broken screenshot": {[]byte(`{"identity":{"qits.repository.id":"` + lt.RepoID + `"},"screenshot":{"dataBase64":"!!!not-base64!!!"}}`), "Malformed capture screenshot"},
	} {
		res := s.post(t, s.admin, c.body, nil)
		if got := message(t, res); res.StatusCode != http.StatusBadRequest || got != c.want {
			t.Fatalf("%s: %d %q", name, res.StatusCode, got)
		}
	}
	if s.filer.count() != 0 {
		t.Fatal("a malformed capture filed a ticket")
	}
}

func TestCorsIsOpenOnCapturePathOnly(t *testing.T) {
	s := start(t, 0)
	req, _ := http.NewRequest(http.MethodOptions, s.url+capture.Path, nil)
	req.Header.Set("Origin", "http://foreign.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	h := res.Header
	if res.StatusCode != http.StatusNoContent || h.Get("Access-Control-Allow-Origin") != "*" ||
		!strings.Contains(h.Get("Access-Control-Allow-Methods"), "POST") ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Content-Type") ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Content-Encoding") || h.Get("Access-Control-Max-Age") != "86400" {
		t.Fatalf("preflight: %d %v", res.StatusCode, h)
	}
	origin := map[string]string{"Origin": "http://foreign.example"}
	if res := s.post(t, s.admin, payload(lt.RepoID), origin); res.StatusCode != http.StatusCreated ||
		res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("a capture: %d %v", res.StatusCode, res.Header)
	}
	unknown := []byte(`{"identity":{"qits.repository.id":"00000000-0000-4000-8000-0000000000bb"}}`)
	if res := s.post(t, s.admin, unknown, origin); res.StatusCode != http.StatusNotFound ||
		res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("a refusal: %d %v", res.StatusCode, res.Header)
	}
	// The guard's refusals too: a browser reads a cross-origin status only with the header.
	if res := s.post(t, "", payload(lt.RepoID), origin); res.StatusCode != http.StatusUnauthorized ||
		res.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("no bearer: %d %v", res.StatusCode, res.Header)
	}
	// Provably scoped: a sibling path gets none of it.
	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		req, _ := http.NewRequest(method, s.url+"/workspaces/api/pins", nil)
		req.Header.Set("Origin", "http://foreign.example")
		req.Header.Set("Access-Control-Request-Method", "POST")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s on another path: %v", method, res.Header)
		}
	}
}

// A desk captures only for its own project's repositories (DeskBinding).
func TestCaptureBindsTheDesk(t *testing.T) {
	s := start(t, 0)
	other := s.idp.MintWith(t, map[string]any{"project": "00000000-0000-4000-8000-0000000000ff"}, api.Desk)
	if res := s.post(t, other, payload(lt.RepoID), nil); res.StatusCode != http.StatusForbidden ||
		message(t, res) != "The delivery desk may act only within its own project." {
		t.Fatalf("another project's desk: %d", res.StatusCode)
	}
	own := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Desk)
	if res := s.post(t, own, payload("00000000-0000-4000-8000-0000000000bb"), nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("an unknown repository, for a desk: %d", res.StatusCode)
	}
	if res := s.post(t, own, payload(lt.RepoID), nil); res.StatusCode != http.StatusCreated {
		t.Fatalf("its own desk: %d", res.StatusCode)
	}
	s.repos.ProjectsDown = true
	if res := s.post(t, own, payload(lt.RepoID), nil); res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a project whose UUID cannot be told, for a desk: %d", res.StatusCode)
	}
	if res := s.post(t, s.admin, payload(lt.RepoID), nil); res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a project that cannot be told, for a person: %d", res.StatusCode)
	}
	s.repos.Down = true
	if res := s.post(t, own, payload(lt.RepoID), nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("a registry that does not answer, for a desk: %d", res.StatusCode)
	}
	if res := s.post(t, s.admin, payload(lt.RepoID), nil); res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a registry that does not answer, for a person: %d", res.StatusCode)
	}
	if res := s.post(t, s.idp.Mint(t, api.Agent), payload(lt.RepoID), nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("an agent: %d", res.StatusCode)
	}
}

// A ticket qits-projects did not file (or attach to) is a 500 that names no detail.
func TestAFilerThatFailsIs500(t *testing.T) {
	s := start(t, 0)
	s.filer.fail = errors.New("qits-projects answered 503 with a secret")
	res := s.post(t, s.admin, payload(lt.RepoID), nil)
	if got := message(t, res); res.StatusCode != http.StatusInternalServerError || got != "The capture could not be filed." {
		t.Fatalf("%d %q", res.StatusCode, got)
	}
	s.filer.fail = nil
	s.filer.attachFail = errors.New("qits-projects answered 503 on attach")
	res = s.post(t, s.admin, payload(lt.RepoID), nil)
	if got := message(t, res); res.StatusCode != http.StatusInternalServerError || got != "The capture could not be filed." {
		t.Fatalf("attach failure: %d %q", res.StatusCode, got)
	}
}
