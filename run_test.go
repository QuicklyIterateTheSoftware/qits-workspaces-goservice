package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// schema makes a fresh schema on the package's Postgres and returns a
// database URL that uses it. Each statement in setup runs in it first.
func schema(t *testing.T, setup ...string) string {
	t.Helper()
	dsn := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+name+" cascade")
		admin.Close()
	})
	if _, err := admin.Exec(ctx, "create schema "+name); err != nil {
		t.Fatal(err)
	}
	for _, s := range setup {
		if _, err := admin.Exec(ctx, "set search_path = "+name+"; "+s); err != nil {
			t.Fatal(err)
		}
	}
	return dsn + "&currentSchema=" + name
}

// otlp is a telemetry endpoint that counts what it receives per path.
type otlp struct {
	mu    sync.Mutex
	paths map[string]int
}

func (o *otlp) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	o.mu.Lock()
	o.paths[r.URL.Path]++
	o.mu.Unlock()
}

func (o *otlp) got(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.paths[path]
}

// environment sets everything run reads for a working service.
func environment(t *testing.T) (*testkit.Idp, *otlp) {
	t.Helper()
	mainDB, esDB := schema(t), schema(t) // before QITS_DOMAIN goes: pgtest may read it
	idp := testkit.NewIdp(t)
	sink := &otlp{paths: map[string]int{}}
	telemetry := httptest.NewServer(sink)
	t.Cleanup(telemetry.Close)
	// The githost holds one repository row (qits-3839); qits-system is not there, which the
	// sweeps only log.
	githost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/githost/api/repository-records/"+repositoryID {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"repository":{"id":"`+repositoryID+`","name":"invoices","projectId":"`+repositoryID+`","mainBranch":"main"}}`)
	}))
	t.Cleanup(githost.Close)
	for k, v := range map[string]string{
		"QITS_DOMAIN":                     "",
		"QITS_TELEMETRY_ENDPOINT":         telemetry.URL,
		"QITS_RESOURCE_IDP_URL":           idp.URL,
		"QITS_RESOURCE_IDP_CLIENT_ID":     "dev-qits-workspaces-goservice",
		"QITS_RESOURCE_IDP_CLIENT_SECRET": "secret",
		"QITS_RESOURCE_DB_URL":            mainDB,
		"QITS_RESOURCE_EVENTSTREAM_URL":   esDB,
		"QITS_HTTP_ADDR":                  "127.0.0.1:0",
		"QITS_EVENTSTREAM_ENABLED":        "false",
		"QITS_PROJECTS_URL":               githost.URL,
		"QITS_WORKSPACES_RELEASE_URL":     "http://127.0.0.1:1",
		"QITS_WORKSPACES_NODES_URL":       "http://127.0.0.1:1",
		"QITS_EGRESS_URL":                 "http://127.0.0.1:1",
		"QITS_GITHOST_URL":                githost.URL,
		"QITS_CI_URL":                     "http://127.0.0.1:1",
		"QITS_EVENTS_URL":                 "http://127.0.0.1:1",
		"QITS_WORKSPACES_DATA_DIR":        t.TempDir(),
		"QITS_WORKSPACES_GIT_CACHE_DIR":   t.TempDir(),
	} {
		t.Setenv(k, v)
	}
	return idp, sink
}

// repositoryID is the one repository row the fake githost holds.
const repositoryID = "00000000-0000-4000-8000-000000000013"

// serve runs the service until the test ends and returns its address.
func serve(t *testing.T) (string, func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addr := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(a, _ net.Addr) { addr <- a }) }()
	stop := func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(time.Minute):
			t.Fatal("run did not stop")
			return nil
		}
	}
	select {
	case a := <-addr:
		return "http://" + a.String(), stop
	case err := <-done:
		cancel()
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		cancel()
		t.Fatal("run did not start")
	}
	return "", nil
}

func call(t *testing.T, method, url, bearer string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(raw)
}

// The whole service starts from its environment, migrates both databases,
// checks callers, serves and stops cleanly, flushing its telemetry on the
// way out.
func TestRunServesAndStops(t *testing.T) {
	idp, sink := environment(t)
	// A transcript an earlier version stored: its numbers are counted beside the running service.
	// Any legacy mirrors/ or worktrees/ left under the data dir are removed on startup without touching transcripts (qits-6000).
	dataDir := os.Getenv("QITS_WORKSPACES_DATA_DIR")
	agent := filepath.Join(dataDir, "transcripts", repositoryID)
	legacyMirror := filepath.Join(dataDir, "mirrors", "legacy.git")
	legacyWorktree := filepath.Join(dataDir, "worktrees", "legacy")
	if err := errors.Join(
		os.MkdirAll(agent, 0o750),
		os.WriteFile(filepath.Join(agent, "s-1.jsonl"), []byte("{}\n"), 0o640),
		os.MkdirAll(legacyMirror, 0o750),
		os.MkdirAll(legacyWorktree, 0o750),
	); err != nil {
		t.Fatal(err)
	}
	url, stop := serve(t)
	for _, legacy := range []string{filepath.Join(dataDir, "mirrors"), filepath.Join(dataDir, "worktrees")} {
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			t.Fatalf("expected legacy %s to be removed on startup, err = %v", legacy, err)
		}
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(agent, ".s-1.numbers")); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the held transcript was not counted")
		}
	}
	for _, probe := range []string{"live", "ready", "started"} {
		if code, body := call(t, "GET", url+"/workspaces/q/health/"+probe, ""); code != http.StatusOK {
			t.Fatalf("%s: %d %s", probe, code, body)
		}
	}
	if code, body := call(t, "GET", url+"/workspaces/q/openapi", ""); code != http.StatusOK || !strings.Contains(body, "listWorkspaces") {
		t.Fatalf("openapi: %d", code)
	}
	if code, _ := call(t, "GET", url+"/workspaces/api/workspaces", ""); code != http.StatusUnauthorized {
		t.Fatalf("an anonymous list: %d", code)
	}
	if code, _ := call(t, "GET", url+"/workspaces/api/workspaces", idp.Mint(t, "qits:ci-run")); code != http.StatusForbidden {
		t.Fatalf("a list with the wrong role: %d", code)
	}
	code, body := call(t, "GET", url+"/workspaces/api/workspaces?repositoryId="+repositoryID, idp.Mint(t, auth.RoleSystem))
	if code != http.StatusOK || body != `{"entries":[]}`+"\n" {
		t.Fatalf("a list: %d %q", code, body)
	}
	if code, body := call(t, "GET", url+"/workspaces/api/agents", idp.Mint(t, auth.RoleSystem)); code != http.StatusOK || body != `{"agents":[]}`+"\n" {
		t.Fatalf("the agent list (qits-3344): %d %s", code, body)
	}
	if err := stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if sink.got("/v1/logs") == 0 {
		t.Fatalf("no logs exported: %v", sink.paths)
	}
	if _, err := http.Get(url + "/workspaces/q/health/live"); err == nil {
		t.Fatal("still serving after the stop")
	}
}

// Without a telemetry endpoint the service runs, exporting nothing.
func TestRunWithoutTelemetry(t *testing.T) {
	environment(t)
	t.Setenv("QITS_TELEMETRY_ENDPOINT", "")
	url, stop := serve(t)
	if code, _ := call(t, "GET", url+"/workspaces/q/health/live", ""); code != http.StatusOK {
		t.Fatalf("live: %d", code)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

// Each thing run needs and cannot have stops it at start with an error
// that names it. There is no setting that lets it start without them.
func TestRunRefusesToStart(t *testing.T) {
	cases := []struct {
		name  string
		unset string
		set   func(t *testing.T) map[string]string
		want  string
	}{
		{name: "no database", unset: "QITS_RESOURCE_DB_URL", want: "QITS_RESOURCE_DB_URL"},
		{name: "no eventstream database", unset: "QITS_RESOURCE_EVENTSTREAM_URL", want: "QITS_RESOURCE_EVENTSTREAM_URL"},
		{name: "no idp client", unset: "QITS_RESOURCE_IDP_CLIENT_ID", want: "QITS_RESOURCE_IDP_CLIENT_ID"},
		{name: "no idp secret", unset: "QITS_RESOURCE_IDP_CLIENT_SECRET", want: "QITS_RESOURCE_IDP_CLIENT_SECRET"},
		{name: "no idp address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_IDP_URL": "", "QITS_DOMAIN": ""}
		}, want: auth.ErrNotConfigured.Error()},
		{name: "a bad retry deadline", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_WORKSPACES_DB_RETRY_DEADLINE": "soon"}
		}, want: "QITS_WORKSPACES_DB_RETRY_DEADLINE"},
		{name: "a database that will not migrate", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_DB_URL": schema(t, "create table schema_migrations (x int)")}
		}, want: "read history"},
		{name: "no qits-events address", set: func(*testing.T) map[string]string {
			// The waits' look-back (qits-3346) asks for the address before the eventstream does.
			return map[string]string{"QITS_EVENTSTREAM_ENABLED": "", "QITS_EVENTS_URL": ""}
		}, want: "QITS_EVENTS_URL: no address"},
		{name: "an eventstream database that is not there", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": otherDatabase(t, pgtest.DSN(t), "no_such_db")}
		}, want: "no_such_db"},
		{name: "an eventstream database that will not migrate", set: func(t *testing.T) map[string]string {
			return map[string]string{"QITS_RESOURCE_EVENTSTREAM_URL": schema(t, "create table outbox_event (x int)")}
		}, want: "outbox_event"},
		{name: "no nodes-control address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_WORKSPACES_NODES_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_WORKSPACES_NODES_URL"},
		{name: "no qits-projects address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_PROJECTS_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_PROJECTS_URL"},
		{name: "no qits-release address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_WORKSPACES_RELEASE_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_WORKSPACES_RELEASE_URL"},
		{name: "no qits-egress address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_EGRESS_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_EGRESS_URL"},
		{name: "no git host address", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_GITHOST_URL": "", "QITS_DOMAIN": ""}
		}, want: "QITS_GITHOST_URL"},
		{name: "an address that cannot be listened on", set: func(*testing.T) map[string]string {
			return map[string]string{"QITS_HTTP_ADDR": "127.0.0.1:not-a-port"}
		}, want: "not-a-port"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			environment(t)
			if c.unset != "" {
				t.Setenv(c.unset, "")
			}
			if c.set != nil {
				for k, v := range c.set(t) {
					t.Setenv(k, v)
				}
			}
			var called atomic.Bool
			err := run(context.Background(), func(_, _ net.Addr) { called.Store(true) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if called.Load() {
				t.Fatal("it listened")
			}
		})
	}
}

// A start failure is exit code 1; a clean stop on SIGTERM is 0.
func TestStartExitCodes(t *testing.T) {
	environment(t)
	t.Setenv("QITS_RESOURCE_DB_URL", "")
	if code := start(nil); code != 1 {
		t.Fatalf("a refused start: %d", code)
	}
	environment(t)
	listening := make(chan string, 1)
	done := make(chan int, 1)
	go func() { done <- start(func(plain, _ net.Addr) { listening <- plain.String() }) }()
	var addr string
	select {
	case addr = <-listening:
	case code := <-done:
		t.Fatalf("stopped early: %d", code)
	case <-time.After(time.Minute):
		t.Fatal("never served")
	}
	res, err := http.Get("http://" + addr + "/workspaces/q/health/live")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("the health path answered %d, want 200", res.StatusCode)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("stop: %d", code)
		}
	case <-time.After(time.Minute):
		t.Fatal("SIGTERM did not stop it")
	}
}

// otherDatabase is dsn naming the database name instead. It swaps the URL's
// path rather than a "/postgres" substring, so it holds whatever database
// pgtest hands out.
func otherDatabase(t *testing.T, dsn, name string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}
