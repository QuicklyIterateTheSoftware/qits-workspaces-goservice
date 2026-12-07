package drain_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/drain"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

func TestMain(m *testing.M) {
	branchestest.IsolateGit()
	testkit.Main(m)
}

// The Java side of every test: ids the Java service owns.
const (
	javaWS    = "42"
	javaWork  = "java-work"
	javaProc  = "java-proc"
	javaNonce = "java-nonce"
	goNonce   = "go-nonce"
)

var javaAgent = uuid.MustParse("00000000-0000-4000-8000-00000000aaaa")

// fakeJava is the Java qits-workspaces-service: it records what it is asked and answers lists,
// a work item's agents, server-sent events and WebSockets.
type fakeJava struct {
	srv *httptest.Server

	mu     sync.Mutex
	hits   []string
	bodies map[string]string
	auth   map[string]string
	// refs are the states of the Java agents of work items.
	refs map[string]string
	// streamEnded hears each stream that ends; wsEnded each WebSocket.
	streamEnded chan struct{}
	wsEnded     chan struct{}
}

func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func newFakeJava(t *testing.T) *fakeJava {
	f := &fakeJava{bodies: map[string]string{}, auth: map[string]string{}, refs: map[string]string{javaWork: "ACTIVE"},
		streamEnded: make(chan struct{}, 100), wsEnded: make(chan struct{}, 100)}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeJava) hit(method, path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.hits {
		if h == method+" "+path {
			return true
		}
	}
	return false
}

func (f *fakeJava) body(path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[path]
}

func (f *fakeJava) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.hits = append(f.hits, r.Method+" "+r.URL.Path)
	f.bodies[r.URL.Path] = string(body)
	f.auth[r.URL.Path] = r.Header.Get("Authorization")
	f.mu.Unlock()
	w.Header().Set("X-Java-Authorization", r.Header.Get("Authorization"))
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		f.echo(w, r)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/workspaces/api")
	answer := func(v string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, v)
	}
	switch {
	case strings.HasSuffix(p, "/events"):
		f.stream(w, r)
	case p == "/agent-dispatches/references":
		var entries []string
		for _, work := range r.URL.Query()["workId"] {
			if state, ok := f.refs[work]; ok {
				entries = append(entries, `{"agent":{"agentId":"`+javaAgent.String()+`","workId":"`+work+`","state":"`+state+`"}}`)
			}
		}
		answer(`{"entries":[` + strings.Join(entries, ",") + `]}`)
	case r.Method == http.MethodGet && p == "/workspaces":
		answer(`{"entries":[{"workspace":{"id":42,"workspaceId":"ws-42"}}]}`)
	case r.Method == http.MethodGet && p == "/agents":
		answer(`{"agents":[{"agentId":"` + javaAgent.String() + `"}]}`)
	case p == "/pins":
		answer(`{"generatedAt":"2026-01-01T00:00:00Z","pins":[{"image":"qits/workspace","version":"1","launches":"workspace"},` +
			`{"image":"qits/workspace","version":"0.9","launches":"workspace"}]}`)
	case p == "/branches/resolution":
		answer(`{"resolved":true,"agentIds":["` + javaAgent.String() + `"]}`)
	case r.Method == http.MethodGet:
		answer(`{"entries":[{"java":true}]}`)
	default:
		answer(`{"answeredBy":"java"}`)
	}
}

// stream answers server-sent events until the subscriber goes: java-hint, then a tick every
// 20 ms; a technical process ends after three frames.
func (f *fakeJava) stream(w http.ResponseWriter, r *http.Request) {
	defer signal(f.streamEnded)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flush := func(s string) bool {
		if _, err := io.WriteString(w, s); err != nil {
			return false
		}
		http.NewResponseController(w).Flush()
		return true
	}
	if !flush("data:java-hint\n\n") {
		return
	}
	for i := 0; ; i++ {
		if strings.Contains(r.URL.Path, "technical-processes") && i == 2 {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(20 * time.Millisecond):
			if !flush("data:java-tick\n\n") {
				return
			}
		}
	}
}

// echo answers every WebSocket message with "java:" before it, until the peer closes.
func (f *fakeJava) echo(w http.ResponseWriter, r *http.Request) {
	defer signal(f.wsEnded)
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	for {
		typ, msg, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if err := c.Write(r.Context(), typ, append([]byte("java:"), msg...)); err != nil {
			return
		}
	}
}

// fakeToggles is qits-toggles: answers the toggle's value, or 500.
type fakeToggles struct {
	mu    sync.Mutex
	value string
	auth  string
	srv   *httptest.Server
}

func (f *fakeToggles) set(v string) {
	f.mu.Lock()
	f.value = v
	f.mu.Unlock()
}

func (f *fakeToggles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	v := f.value
	f.auth = r.Header.Get("Authorization")
	f.mu.Unlock()
	if r.URL.Path != "/toggles/api/toggle/"+drain.ToggleSlug+"/boolean" || v == "broken" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, v)
}

// env is the Go service with the drain in front of a fake Java service, and Go-owned rows: a
// workspace, an agent on it, a desk's wait and a technical process.
type env struct {
	url     string
	java    *fakeJava
	toggles *fakeToggles
	life    *lt.Env
	hub     *events.Hub
	token   string

	goWS     string
	goAgent  uuid.UUID
	goWork   string
	goBranch string
	goWait   uuid.UUID
	goProc   string
}

func quiet() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// start runs the service; with noJava the drain has no Java URL.
func start(t *testing.T, noJava bool) *env {
	t.Helper()
	e := &env{java: newFakeJava(t), toggles: &fakeToggles{value: "false"}, life: lt.New(t, "")}
	e.toggles.srv = httptest.NewServer(e.toggles)
	t.Cleanup(e.toggles.srv.Close)
	log := quiet()
	pool := e.life.Service.DB.(*db.Pool)
	ctx := context.Background()
	// The ids as shipped (testkit.Database starts them at 1 for the golden masters).
	if _, err := pool.Exec(ctx, "alter table workspace alter column id restart with 1000000"); err != nil {
		t.Fatal(err)
	}
	q := store.New(pool)
	slot, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	e.goWS = "1000000"
	if slot.ID != drain.GoIDStart {
		t.Fatalf("the Go slot is row %d", slot.ID)
	}
	e.goAgent = e.life.Agent(t, uuid.New(), slot.ID, "qits-1", true)
	a, err := q.GetAgent(ctx, e.goAgent)
	if err != nil {
		t.Fatal(err)
	}
	e.goWork, e.goBranch = a.WorkID, a.WrapperBranch
	e.goWait = uuid.New()
	e.restore(t)

	projects := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(projects.Close)
	ag := agents.New(&agents.Service{Settings: config.AgentDefaults(), DB: pool, Lifecycle: e.life.Service,
		Repositories: e.life.Repos, Projects: &agents.ProjectsClient{URL: projects.URL, HTTP: projects.Client()},
		Bus: e.life.Bus, Log: log})
	t.Cleanup(ag.Wait)
	e.hub = events.NewHub()
	e.hub.Debounce = time.Millisecond
	e.hub.Heartbeat = time.Hour
	idp := testkit.NewIdp(t)
	d := &app.Deps{Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken}, DB: pool, Auth: idp.Validator(),
		Bus: e.life.Bus, Log: log, Lifecycle: e.life.Service, Agents: ag, Hints: e.hub,
		Reads: &readapi.Reads{DB: pool, Repositories: e.life.Repos, ImageRepo: "qits/workspace", ImageVersion: "1", Log: log}}
	wp := &waits.ProjectsClient{URL: projects.URL, HTTP: projects.Client()}
	d.Waits = waits.New(&waits.Service{DB: pool, Bus: e.life.Bus, Hints: e.hub, Repositories: e.life.Repos, Agents: ag,
		Reporter: wp, WorkItems: wp, Twins: wp, Settings: waits.Settings{SweepInterval: time.Hour}, Log: log})
	d.Branches = &branches.Service{DB: pool, Mirrors: branchestest.Mirrors(t, &branchestest.Bares{}),
		Repositories: e.life.Repos, Bus: e.life.Bus, Log: log}
	d.Daemons = daemonhost.New(pool, d.Config.DaemonAPIToken, log)
	e.life.Service.UseDaemons(d.Daemons)
	javaURL := e.java.srv.URL
	if noJava {
		javaURL = ""
	}
	d.Drain, err = drain.New(drain.Options{JavaURL: javaURL, TogglesURL: e.toggles.srv.URL, DB: pool, Log: log,
		Tokens:      serviceToken{},
		ToggleCache: time.Nanosecond,
		Processes: func(id string) bool {
			_, ok := e.life.Service.Processes.Find(id)
			return ok
		},
		Nonces: func(n string) bool { return n == goNonce || d.Daemons.Tunnels.Holds(n) }})
	if err != nil {
		t.Fatal(err)
	}
	if noJava != (d.Drain == nil) {
		t.Fatalf("drain %v without a Java URL %v", d.Drain, noJava)
	}
	var probes health.Registry
	srv := httptest.NewServer(server.New(d, &probes, api.Tables...))
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.token = idp.MintWith(t, map[string]any{"preferred_username": "alice"},
		api.Admin, api.AdminAgent, api.DeskAdmin, api.System, api.Agent)
	return e
}

// answer is what a call answered.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// call sends a request with the env's bearer. A server-sent event stream is read only up to its
// headers.
func (e *env) call(t *testing.T, method, path, body string) answer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.url+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	a := answer{status: res.StatusCode, header: res.Header}
	if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		a.body, _ = io.ReadAll(res.Body)
	}
	return a
}

// events reads the data lines of a stream until want are all seen or the time is up.
func readEvents(t *testing.T, body io.Reader, want ...string) {
	t.Helper()
	seen := map[string]bool{}
	lines := make(chan string)
	go func() {
		in := bufio.NewScanner(body)
		for in.Scan() {
			lines <- in.Text()
		}
		close(lines)
	}()
	deadline := time.After(10 * time.Second)
	for {
		missing := false
		for _, w := range want {
			if !seen[w] {
				missing = true
			}
		}
		if !missing {
			return
		}
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("the stream ended; seen %v, want %v", seen, want)
			}
			for _, w := range want {
				if strings.Contains(l, w) {
					seen[w] = true
				}
			}
		case <-deadline:
			t.Fatalf("seen %v, want %v", seen, want)
		}
	}
}

func decode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
}

func httptestServer(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// warnCounter is a logger that counts its warnings.
func warnCounter(n *int) *slog.Logger {
	return slog.New(&counting{n: n})
}

type counting struct {
	mu sync.Mutex
	n  *int
}

func (c *counting) Enabled(context.Context, slog.Level) bool { return true }

func (c *counting) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		c.mu.Lock()
		*c.n++
		c.mu.Unlock()
	}
	return nil
}

func (c *counting) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *counting) WithGroup(string) slog.Handler      { return c }

// restore puts the Go-owned rows back as start made them, after a call changed them: the agent
// ACTIVE, the wait there, the process running.
func (e *env) restore(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	pool := e.life.Service.DB
	if _, err := pool.Exec(ctx, "update agent_worktree set state = 'ACTIVE', removed_at = null, obsolete_at = null where id = $1",
		e.goAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "insert into agent_wait (id, desk_project_id, label, created_at) values ($1, $2, 'go', now())"+
		" on conflict do nothing", e.goWait, uuid.MustParse(lt.ProjectID)); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.life.Service.Processes.Find(e.goProc); !ok {
		e.goProc = e.life.Service.Processes.Begin(drain.GoIDStart).ID
	}
}

// serviceToken is the service's own bearer in the tests.
type serviceToken struct{}

func (serviceToken) Token(context.Context) (string, error) { return "service-token", nil }
