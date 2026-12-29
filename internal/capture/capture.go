package capture

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// Path is the capture route.
const Path = "/workspaces/api/capture"

// DefaultMaxPayload caps a capture, decompressed (qits.capture.max-payload-bytes).
const DefaultMaxPayload = 10_485_760

// maxRepositoryID bounds the repository id a capture names.
const maxRepositoryID = 255

// Filed is the ticket qits-projects filed.
type Filed = apigen.CapturedWork

// Filer files a ticket in a project and uploads its attachments. *WorkFiler is one.
type Filer interface {
	File(ctx context.Context, projectID, title, impetus string) (Filed, error)
	Attach(ctx context.Context, qualifiedID string, attachment Attachment) error
}

// Ingest is the capture route.
type Ingest struct {
	Repositories lifecycle.Repositories
	Filer        Filer
	Renderer     Renderer
	// MaxPayload caps the decompressed body; DefaultMaxPayload when zero.
	MaxPayload int64
	Log        *slog.Logger
	Now        func() time.Time
}

// CORS opens exactly the capture path to every origin (Java
// CaptureCorsRoute): the capturing app posts from whatever origin it runs on.
// It answers the preflight itself, before any bearer is checked, and puts the
// origin header on every answer of the path, refusals included. Any other
// path passes untouched.
func CORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != Path {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding")
			w.Header().Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// request is the capture payload. Unknown fields are ignored.
type request struct {
	CapturedAt *string `json:"capturedAt"`
	Note       *string `json:"note"`
	Identity   *struct {
		RepositoryID *string `json:"qits.repository.id"`
		WorkspaceID  *string `json:"qits.workspace.id"`
	} `json:"identity"`
	Page        *Page `json:"page"`
	Environment *struct {
		Viewport *struct {
			Width            *int64   `json:"width"`
			Height           *int64   `json:"height"`
			DevicePixelRatio *float64 `json:"devicePixelRatio"`
		} `json:"viewport"`
		UserAgent          *string `json:"userAgent"`
		PrefersColorScheme *string `json:"prefersColorScheme"`
	} `json:"environment"`
	Screenshot *screenshotRequest `json:"screenshot"`
	DOM        *struct {
		HTML      *string `json:"html"`
		Truncated *bool   `json:"truncated"`
		Bytes     *int64  `json:"bytes"`
	} `json:"dom"`
	Selection *struct {
		HTML      *string `json:"html"`
		Truncated *bool   `json:"truncated"`
		Bytes     *int64  `json:"bytes"`
		Selector  *string `json:"selector"`
		Tag       *string `json:"tag"`
		Component *string `json:"component"`
	} `json:"selection"`
	State json.RawMessage `json:"state"`
}

// screenshotRequest accepts either an object ({ mimeType, dataBase64, width, height })
// or a plain data URL / base64 string.
type screenshotRequest struct {
	MimeType   *string `json:"mimeType"`
	DataBase64 *string `json:"dataBase64"`
	Width      *int64  `json:"width"`
	Height     *int64  `json:"height"`
}

func (s *screenshotRequest) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		var str string
		if err := json.Unmarshal(trimmed, &str); err != nil {
			return err
		}
		s.DataBase64 = &str
		return nil
	}
	type alias screenshotRequest
	var obj alias
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	*s = screenshotRequest(obj)
	return nil
}

// UnmarshalJSON reads Page's fields by their wire names.
func (p *Page) UnmarshalJSON(raw []byte) error {
	var v struct {
		URL          *string `json:"url"`
		AppPath      *string `json:"appPath"`
		RoutePattern *string `json:"routePattern"`
		Title        *string `json:"title"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	*p = Page{URL: v.URL, AppPath: v.AppPath, RoutePattern: v.RoutePattern, Title: v.Title}
	return nil
}

type refusal struct {
	status  int
	message string
}

func (r *refusal) Error() string { return r.message }

// CaptureWork answers POST /workspaces/api/capture. Its CORS is CORS.
func (i *Ingest) CaptureWork(w http.ResponseWriter, r *http.Request) {
	work, err := i.capture(w, r)
	if err != nil {
		var ref *refusal
		if !errors.As(err, &ref) {
			level := slog.LevelError
			if httpx.CallerGone(r, err) {
				level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
			}
			i.log().Log(r.Context(), level, "a capture failed", "error", err)
			ref = &refusal{http.StatusInternalServerError, "The capture could not be filed."}
		}
		calls.Write(w, ref.status, apigen.APIError{Message: ref.message})
		return
	}
	calls.Write(w, http.StatusCreated, apigen.Captured{Work: work})
}

// capture files the ticket. Its error is a *refusal, or why it failed.
func (i *Ingest) capture(w http.ResponseWriter, r *http.Request) (Filed, error) {
	limit := i.MaxPayload
	if limit <= 0 {
		limit = DefaultMaxPayload
	}
	body, ref := readBounded(w, r, limit)
	if ref != nil {
		return Filed{}, ref
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		return Filed{}, &refusal{http.StatusBadRequest, "Malformed capture payload"}
	}
	content, ref := toContent(req)
	if ref != nil {
		return Filed{}, ref
	}
	repoID := ""
	if req.Identity != nil && req.Identity.RepositoryID != nil {
		repoID = *req.Identity.RepositoryID
	}
	if strings.TrimSpace(repoID) == "" {
		return Filed{}, &refusal{http.StatusNotFound, "Capture payload names no repository"}
	}
	if len(repoID) > maxRepositoryID || strings.ContainsAny(repoID, "/\\") {
		return Filed{}, &refusal{http.StatusNotFound, "Repository not found: " + echo(repoID)}
	}
	if !desk.MayUse(r.Context(), i.Repositories, repoID) {
		return Filed{}, &refusal{http.StatusForbidden, desk.OwnProject}
	}
	repo, found, err := i.Repositories.FindWithProject(r.Context(), repoID)
	if err != nil {
		return Filed{}, err
	}
	if !found {
		return Filed{}, &refusal{http.StatusNotFound, "Repository not found: " + echo(repoID)}
	}
	if strings.TrimSpace(repo.ProjectID) == "" {
		return Filed{}, &refusal{http.StatusNotFound, "Repository " + echo(repoID) + " belongs to no project"}
	}
	if i.Filer == nil {
		return Filed{}, errors.New("no ticket filer is configured")
	}
	now := time.Now
	if i.Now != nil {
		now = i.Now
	}
	filed, err := i.Filer.File(r.Context(), repo.ProjectID, TitleOf(content), i.Renderer.Render(content, now()))
	if err != nil {
		return Filed{}, err
	}
	for _, att := range AttachmentsOf(content) {
		if err := i.Filer.Attach(r.Context(), filed.QualifiedID, att); err != nil {
			return Filed{}, err
		}
	}
	return filed, nil
}

// readBounded is the body as JSON: as it came, or inflated when it is gzip
// (JSON never starts with the gzip magic). The size is counted while it
// inflates, so a gzip bomb never grows past limit.
func readBounded(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *refusal) {
	tooLarge := &refusal{http.StatusRequestEntityTooLarge, fmt.Sprintf("Capture payload exceeds %d bytes decompressed", limit)}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, tooLarge
		}
		return nil, &refusal{http.StatusBadRequest, "Malformed capture payload"}
	}
	if len(raw) < 2 || raw[0] != 0x1f || raw[1] != 0x8b {
		return raw, nil
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, &refusal{http.StatusBadRequest, "Malformed gzip payload"}
	}
	defer gz.Close()
	out, err := io.ReadAll(io.LimitReader(gz, limit+1))
	if err != nil {
		return nil, &refusal{http.StatusBadRequest, "Malformed gzip payload"}
	}
	if int64(len(out)) > limit {
		return nil, tooLarge
	}
	return out, nil
}

func toContent(req request) (Content, *refusal) {
	c := Content{CapturedAt: req.CapturedAt, Note: req.Note, Page: req.Page}
	if req.Identity != nil {
		c.SourceWorkspaceID = req.Identity.WorkspaceID
	}
	if e := req.Environment; e != nil {
		env := &Environment{UserAgent: e.UserAgent, PrefersColorScheme: e.PrefersColorScheme}
		if e.Viewport != nil {
			env.ViewportWidth, env.ViewportHeight, env.DevicePixelRatio = e.Viewport.Width, e.Viewport.Height, e.Viewport.DevicePixelRatio
		}
		c.Environment = env
	}
	if sc := req.Screenshot; sc != nil && sc.DataBase64 != nil {
		shot, ref := decodeScreenshot(sc)
		if ref != nil {
			return Content{}, ref
		}
		c.Screenshot = shot
	}
	if d := req.DOM; d != nil && d.HTML != nil {
		c.DOM = &Fragment{HTML: *d.HTML, ClientTruncated: d.Truncated != nil && *d.Truncated, Bytes: sizeOf(d.Bytes, *d.HTML)}
	}
	if s := req.Selection; s != nil && (s.HTML != nil || s.Selector != nil || s.Tag != nil || s.Component != nil) {
		var frag Fragment
		if s.HTML != nil {
			frag = Fragment{HTML: *s.HTML, ClientTruncated: s.Truncated != nil && *s.Truncated, Bytes: sizeOf(s.Bytes, *s.HTML)}
		}
		c.Selection = &Selection{Fragment: frag, Selector: s.Selector, Tag: s.Tag, Component: s.Component}
	}
	if len(req.State) > 0 && string(bytes.TrimSpace(req.State)) != "null" {
		state, err := PrettyJSON(req.State)
		if err != nil {
			return Content{}, &refusal{http.StatusBadRequest, "Malformed capture state"}
		}
		c.StateJSON = &state
	}
	return c, nil
}

func decodeScreenshot(sc *screenshotRequest) (*Screenshot, *refusal) {
	raw := strings.TrimSpace(*sc.DataBase64)
	if raw == "" {
		return nil, nil
	}
	mime := ""
	if sc.MimeType != nil {
		mime = strings.TrimSpace(*sc.MimeType)
	}
	if strings.HasPrefix(raw, "data:") {
		header, payload, ok := strings.Cut(raw[len("data:"):], ",")
		if !ok || !strings.HasSuffix(strings.ToLower(header), ";base64") {
			return nil, &refusal{http.StatusBadRequest, "Malformed capture screenshot"}
		}
		if mime == "" {
			mime = strings.TrimSpace(header[:len(header)-len(";base64")])
		}
		raw = strings.TrimSpace(payload)
	}
	if raw == "" {
		return nil, nil
	}
	clean := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, raw)
	data, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(clean)
		if err != nil {
			return nil, &refusal{http.StatusBadRequest, "Malformed capture screenshot"}
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	if mime == "" {
		mime = "image/png"
	}
	return &Screenshot{MimeType: mime, Data: data, Width: sc.Width, Height: sc.Height}, nil
}

// sizeOf is the client's measure, else the string's length in UTF-16 units
// as Java counts it.
func sizeOf(bytes *int64, html string) int64 {
	if bytes != nil {
		return *bytes
	}
	n := int64(0)
	for _, r := range html {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// TitleOf is the ticket's title, at most 200 characters: the first non-empty
// line of the user's note when present, else the route/path and picked
// component/tag, falling back to page title or "a page".
func TitleOf(c Content) string {
	if c.Note != nil {
		for _, line := range strings.Split(*c.Note, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				return capTitle(t)
			}
		}
	}
	route := ""
	if p := c.Page; p != nil {
		for _, v := range []*string{p.RoutePattern, p.AppPath} {
			if v != nil && strings.TrimSpace(*v) != "" {
				route = strings.TrimSpace(*v)
				break
			}
		}
	}
	picked := ""
	if s := c.Selection; s != nil {
		for _, v := range []*string{s.Component, s.Tag} {
			if v != nil && strings.TrimSpace(*v) != "" {
				picked = strings.TrimSpace(*v)
				break
			}
		}
	}
	where := ""
	switch {
	case route != "" && picked != "":
		where = route + " (" + picked + ")"
	case route != "":
		where = route
	case picked != "":
		where = picked
	case c.Page != nil && c.Page.Title != nil && strings.TrimSpace(*c.Page.Title) != "":
		where = strings.TrimSpace(*c.Page.Title)
	default:
		where = "a page"
	}
	return capTitle(where)
}

func capTitle(where string) string {
	prefix := "Captured: "
	if strings.HasPrefix(where, prefix) {
		prefix = ""
	}
	title := []rune(prefix + where)
	if len(title) > 200 {
		title = title[:200]
	}
	return string(title)
}

func (i *Ingest) log() *slog.Logger {
	if i.Log != nil {
		return i.Log
	}
	return slog.Default()
}

func echo(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}
