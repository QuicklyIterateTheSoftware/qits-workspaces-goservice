package server_test

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/sessionapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workspaceapi"
)

// cancelledPool is a database whose every call is cancelled beneath its
// caller. hangUp runs first.
func cancelledPool(t *testing.T, hangUp func()) *db.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://nobody@127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error { hangUp(); return context.Canceled }
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &db.Pool{Pool: pool}
}

// serveHangingUp sends one request to h and returns the answer and the log.
// Its call beneath, on the pool or by beneath, is cancelled; the caller has left by then when
// leaves is set, else it waits.
func serveHangingUp(t *testing.T, leaves bool, method, path, bearer, body string, build func(func() error, *db.Pool, *slog.Logger) http.Handler) (*httptest.ResponseRecorder, string) {
	t.Helper()
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	hangUp := leave
	if !leaves {
		hangUp = func() {}
	}
	var logs bytes.Buffer
	call := func() error { hangUp(); return context.Canceled }
	h := build(call, cancelledPool(t, hangUp), slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if leaves != (ctx.Err() != nil) {
		t.Fatalf("%s %s never made its call: %d %s", method, path, rec.Code, rec.Body)
	}
	return rec, logs.String()
}

// beneath is every service the doors ask that is not the database, each
// answering with the cancellation it holds.
type beneath func() error

func (b beneath) Find(context.Context, string) (lifecycle.Repository, bool, error) {
	return lifecycle.Repository{}, false, b()
}
func (b beneath) File(context.Context, string, string, string) (capture.Filed, error) {
	return capture.Filed{}, b()
}
func (b beneath) FetchURL(context.Context, string) (string, error) { return "", b() }
func (b beneath) PushURL(context.Context, string) (string, error)  { return "", b() }
func (b beneath) Bearer(context.Context) (string, error)           { return "", b() }
func (b beneath) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	return nil, b()
}
func (b beneath) Repositories(context.Context, string) ([]lifecycle.Repository, error) {
	return nil, b()
}
func (b beneath) WorkItem(context.Context, string) (agents.WorkItem, bool, error) {
	return agents.WorkItem{}, false, b()
}

// A request its own caller cancelled is no ERROR; a call beneath that is
// cancelled while the caller waits is one, and is answered (qits-4800).
func TestOnlyACallerWhoLeftIsNoError(t *testing.T) {
	idp := testkit.NewIdp(t)
	admin := idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)
	held := &lt.Repos{Byid: map[string]lifecycle.Repository{
		lt.RepoID: {ID: lt.RepoID, Name: "invoices", ProjectID: lt.ProjectID, MainBranch: "master"}}}
	build := func(known *lt.Repos) func(func() error, *db.Pool, *slog.Logger) http.Handler {
		return func(call func() error, pool *db.Pool, log *slog.Logger) http.Handler {
			var repos lifecycle.Repositories = beneath(call)
			if known != nil {
				repos = known
			}
			mirrors, err := gitmirror.New(gitmirror.Options{Root: t.TempDir(), Remotes: beneath(call)})
			if err != nil {
				t.Fatal(err)
			}
			h := workspaceapi.Handlers(lifecycle.New(&lifecycle.Service{DB: pool, Repositories: repos, Log: log}), log)
			maps.Copy(h, agentapi.Handlers(agents.New(&agents.Service{DB: pool, Repositories: repos, Log: log}), log))
			maps.Copy(h, branches.Handlers(&branches.Service{DB: pool, Mirrors: mirrors, Repositories: repos, Log: log}))
			maps.Copy(h, readapi.Handlers(&readapi.Reads{DB: pool, Repositories: repos, Log: log}))
			maps.Copy(h, capture.Handlers(&capture.Ingest{Repositories: repos, Filer: beneath(call), MaxPayload: 1 << 20, Log: log}))
			maps.Copy(h, events.Handlers(events.NewHub(), store.New(pool), nil, repos, log))
			maps.Copy(h, sessionapi.Handlers(sessionapi.Options{DB: pool, Repositories: repos, Log: log}))
			maps.Copy(h, waits.New(&waits.Service{DB: pool, Repositories: repos, Log: log}).Handlers())
			ids := &refs.Resolver{Queries: store.New(pool), Projects: beneath(call), Log: log}
			for pattern, handler := range h {
				h[pattern] = ids.Wrap(pattern, handler)
			}
			mux := http.NewServeMux()
			api.Register(mux, idp.Validator(), h, api.Tables...)
			return mux
		}
	}
	agent := "/agents/" + uuid.NewString()
	merge := `{"source":"work","target":"other"}`
	for _, c := range []struct {
		name, method, path, body, msg string
		repos                         *lt.Repos // nil: their read is the call that is cancelled
	}{
		{"workspaceapi", "GET", "/workspaces?repositoryId=" + lt.RepoID, "", "a workspace request failed", held},
		{"agentapi", "GET", "/agents", "", "an agent request failed", held},
		{"branches, a read", "POST", "/branches/merge?repositoryId=" + lt.RepoID, merge, "a branch request failed", nil},
		{"branches, the git host", "POST", "/branches/merge?repositoryId=" + lt.RepoID, merge, "a branch request failed", held},
		{"readapi", "GET", "/history?repositoryId=" + lt.RepoID, "", "a read failed", held},
		{"capture, the repository", "POST", "/capture", `{"identity":{"qits.repository.id":"` + lt.RepoID + `"}}`, "a capture failed", nil},
		{"capture, the ticket", "POST", "/capture", `{"identity":{"qits.repository.id":"` + lt.RepoID + `"}}`, "a capture failed", held},
		{"events", "GET", "/workspaces/1/events", "", "could not read a workspace for its event stream", held},
		{"sessionapi", "GET", agent + "/sessions", "", "a session or prompt request failed", held},
		{"waits", "GET", agent + "/waits", "", "a wait request failed", held},
		{"refs", "GET", "/agents/qits-1", "", "an id could not be resolved", held},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, logs := serveHangingUp(t, true, c.method, "/workspaces/api"+c.path, admin, c.body, build(c.repos)); strings.Contains(logs, "level=ERROR") {
				t.Errorf("the caller left, and it is an ERROR: %s", logs)
			}
			rec, logs := serveHangingUp(t, false, c.method, "/workspaces/api"+c.path, admin, c.body, build(c.repos))
			if rec.Code != http.StatusInternalServerError || !strings.Contains(logs, `level=ERROR msg="`+c.msg) {
				t.Errorf("the caller waits: %d %q, want 500 and the ERROR %q: %s", rec.Code, rec.Body, c.msg, logs)
			}
		})
	}
}
