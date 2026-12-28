package server_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// daemonCalls records what the service asked a fake daemon's API.
type daemonCalls struct {
	mu    sync.Mutex
	calls []string
	turns []string
}

func (c *daemonCalls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	c.mu.Lock()
	c.calls = append(c.calls, r.Method+" "+r.URL.Path)
	if strings.HasSuffix(r.URL.Path, "/turn") {
		var t struct{ Text string }
		_ = json.Unmarshal(body, &t)
		c.turns = append(c.turns, t.Text)
	}
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/agent-worktrees") {
		_, _ = io.WriteString(w, `{"commandId":"cmd-1","sessionId":"session-1","launched":true}`)
		return
	}
	_, _ = io.WriteString(w, `{}`)
}

func (c *daemonCalls) seen(prefix string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.ContainsFunc(c.calls, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func (c *daemonCalls) said(text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.turns, text)
}

// An agent's whole life through the real routes, the lifecycle and the daemon's control socket:
// a stored agent of one item gets a slot, which asks qits-system for a lease; the lease runs; the daemon dials
// home and provisions; the agent is placed and started with its instruction; it ends its turn;
// a prompt is said to it; it is stopped. Each step publishes its event.
func TestAnAgentIsPlacedPromptedAndStopped(t *testing.T) {
	env := lt.New(t, "")
	idp := testkit.NewIdp(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	pool := env.Service.DB.(*db.Pool)

	const workID = "01a250f3-0000-7000-8000-000000003344"
	projects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/api/work/"+workID:
			_ = json.NewEncoder(w).Encode(agents.WorkItem{ID: workID, QualifiedID: "qits-3344", Status: "IMPLEMENTING",
				Archetype: "TASK", ProjectID: lt.ProjectID})
		case r.Method == http.MethodGet && r.URL.Path == "/projects/api/projects":
			_, _ = io.WriteString(w, `{"entries":[{"project":{"id":"`+lt.ProjectID+`","slug":"qits","standingAgents":[]}}]}`)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(projects.Close)

	settings := config.AgentDefaults()
	settings.SweepInterval, settings.ActivitySweepInterval = 50*time.Millisecond, time.Hour
	a := agents.New(&agents.Service{Settings: settings, DB: pool, Lifecycle: env.Service, Repositories: env.Repos,
		Projects: &agents.ProjectsClient{URL: projects.URL, HTTP: projects.Client()}, Bus: env.Bus, Log: log})
	env.Service.Agents = a.Port()
	env.Service.AgentActivity = a.AgentActivity

	d := &app.Deps{Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken}, DB: pool,
		Auth: idp.Validator(), Bus: env.Bus, Log: log, Lifecycle: env.Service, Agents: a}
	d.Daemons = daemonhost.New(pool, d.Config.DaemonAPIToken, log)
	env.Service.UseDaemons(d.Daemons)
	a.Daemon = agents.DaemonHost{Host: d.Daemons}
	d.Daemons.Registry.Listen(a.Listener())
	a.Run(t.Context())
	t.Cleanup(a.Wait)
	var probes health.Registry
	srv := httptest.NewServer(server.New(d, &probes))
	t.Cleanup(srv.Close)

	person := idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)
	call := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var in io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			in = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, srv.URL+"/workspaces/api"+path, in)
		req.Header.Set("Authorization", "Bearer "+person)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, out
	}
	type agentView struct {
		AgentID        string  `json:"agentId"`
		WorkspaceRowID *int64  `json:"workspaceRowId"`
		RunState       string  `json:"runState"`
		SessionID      *string `json:"sessionId"`
		Activity       *string `json:"activity"`
	}
	get := func(id string) agentView {
		t.Helper()
		code, body := call(http.MethodGet, "/agents/"+id, nil)
		var v agentView
		if code != http.StatusOK || json.Unmarshal(body, &v) != nil {
			t.Fatalf("get: %d %s", code, body)
		}
		return v
	}
	published := func(name string) bool {
		for _, e := range env.Bus.Snapshot() {
			if e.Name == name {
				return true
			}
		}
		return false
	}

	stored, branch, instruction := uuid.Must(uuid.NewV7()), "ticket/qits-3344", "Build the agent API."
	refs, work, now := `["refs/heads/ticket/qits-3344"]`, workID, time.Now()
	if _, err := store.New(pool).InsertAgent(t.Context(), store.InsertAgentParams{ID: stored, RepositoryID: lt.RepoID, WorkID: &work,
		WrapperBranch: &branch, Harness: "CLAUDE", PendingText: &instruction, GitRefs: &refs, CreatedAt: now, QueuedAt: &now}); err != nil {
		t.Fatal(err)
	}
	a.Kick()
	eventually(t, "a slot for the agent", func() bool { return get(stored.String()).WorkspaceRowID != nil })
	agent := get(stored.String())
	if agent.RunState != "RUNNING" {
		t.Fatalf("placed: %+v", agent)
	}
	row := *agent.WorkspaceRowID
	id := strconv.FormatInt(row, 10)
	if !published(agents.EventPlaced) {
		t.Fatalf("no AgentPlaced: %v", env.Names())
	}

	eventually(t, "a lease asked for", func() bool { return env.System.Last().ID != "" })
	lease := env.System.Last()
	env.System.Set(lease.ID, leases.StateRunning, func(l *leases.Lease) { l.TargetID = uuid.NewString() })
	env.Service.ReconcileLeases(t.Context())

	daemonAPI := &daemonCalls{}
	daemon := &daemontest.Daemon{Base: srv.URL, WorkspaceID: id, Bearer: idp.MintSubject(t, "workspace-"+id, "qits:system"), API: daemonAPI}
	if code := daemon.Connect(t); code != http.StatusSwitchingProtocols {
		t.Fatalf("the daemon dialled home: %d", code)
	}
	daemon.Send(t, daemonproto.Provisioned{WorkspaceID: daemonproto.S("ws-" + id), Head: daemonproto.S("abc123")})

	eventually(t, "the agent started on the daemon", func() bool {
		return daemonAPI.seen("POST /workspaces/container/"+id+"/agent-worktrees") && published(agents.EventStarted)
	})
	if v := get(agent.AgentID); v.SessionID == nil || *v.SessionID != "session-1" {
		t.Fatalf("started: %+v", v)
	}

	// Its session takes the instruction, as a Claude session reports it.
	working := false
	daemon.Send(t, daemonproto.AgentActivity{CommandID: daemonproto.S("cmd-1"), SessionID: daemonproto.S("session-1"),
		State: daemonproto.S(apigen.AgentActivityStateBusy.String()), HookEvent: daemonproto.S("UserPromptSubmit"), At: time.Now().UnixMilli(),
		AgentID: daemonproto.S(agent.AgentID), AwaitingInput: &working})

	// It ends its turn and waits for input.
	waiting, at := true, time.Now().UnixMilli()
	daemon.Send(t, daemonproto.AgentActivity{CommandID: daemonproto.S("cmd-1"), SessionID: daemonproto.S("session-1"),
		State: daemonproto.S(apigen.AgentActivityStateWaiting.String()), HookEvent: daemonproto.S("Stop"), At: at,
		AgentID: daemonproto.S(agent.AgentID), AwaitingInput: &waiting})
	eventually(t, "WAITING", func() bool {
		v := get(agent.AgentID)
		return v.Activity != nil && *v.Activity == apigen.AgentActivityStateWaiting.String() && published(agents.EventActivityChanged)
	})

	code, body := call(http.MethodPost, "/agents/"+agent.AgentID+"/prompt", map[string]any{"text": "Add the tests."})
	if code != http.StatusOK {
		t.Fatalf("prompt: %d %s", code, body)
	}
	eventually(t, "the prompt said", func() bool { return daemonAPI.said("Add the tests.") })

	code, body = call(http.MethodPost, "/agents/"+agent.AgentID+"/stop", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"runState":"STOPPED"`) {
		t.Fatalf("stop: %d %s", code, body)
	}
	for _, name := range []string{agents.EventPlaced, agents.EventStarted, agents.EventActivityChanged, agents.EventStopped} {
		if !published(name) {
			t.Fatalf("no %s: %v", name, env.Names())
		}
	}
	code, body = call(http.MethodGet, "/workspaces/"+id+"/agents", nil)
	if code != http.StatusOK || !strings.Contains(string(body), agent.AgentID) {
		t.Fatalf("the workspace's agents: %d %s", code, body)
	}
}
