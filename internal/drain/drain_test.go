package drain_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/drain"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// Every route of the route table has its rule, and no rule names a route that is not there.
func TestEveryRouteHasARule(t *testing.T) {
	n := 0
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			n++
			if !drain.HasRule(r.Pattern()) {
				t.Errorf("%s has no drain rule", r.Pattern())
			}
		}
	}
	if drain.Rules() != n {
		t.Errorf("%d rules for %d routes", drain.Rules(), n)
	}
}

// Who answers a request: the kinds of the ownership table.
const (
	owner   = "owner"   // the owner of the id or the work item: Java for a Java one, Go for a Go one
	merged  = "merged"  // both: the Go part answers, and Java was asked too
	toggled = "toggled" // the toggle: on Go, off Java
	java    = "java"    // always Java
)

// ownership is every route: a request naming a thing ({ws}, {agent}, {wait}, {proc}, {nonce} in
// the path; {work}, {branch} in the body), and the kind of rule.
var ownership = []struct {
	pattern, path, body, kind string
}{
	{"GET /workspaces/api/workspaces", "/workspaces/api/workspaces?repositoryId=" + lt.RepoID, "", merged},
	{"GET /workspaces/api/workspaces/{id}", "/workspaces/api/workspaces/{ws}", "", owner},
	{"GET /workspaces/api/workspaces/{id}/agents", "/workspaces/api/workspaces/{ws}/agents", "", owner},
	{"POST /workspaces/api/workspaces/{id}/ensure-container", "/workspaces/api/workspaces/{ws}/ensure-container", "", owner},
	{"GET /workspaces/api/workspaces/{id}/active-process", "/workspaces/api/workspaces/{ws}/active-process", "", owner},
	{"POST /workspaces/api/workspaces/{id}/stop-container", "/workspaces/api/workspaces/{ws}/stop-container", "", owner},
	{"POST /workspaces/api/workspaces/{id}/delete-container", "/workspaces/api/workspaces/{ws}/delete-container", "", owner},
	{"POST /workspaces/api/workspaces/{id}/recreate-container", "/workspaces/api/workspaces/{ws}/recreate-container", "", owner},
	{"POST /workspaces/api/workspaces/{id}/discard", "/workspaces/api/workspaces/{ws}/discard", "{}", owner},
	{"GET /workspaces/api/workspaces/{id}/events", "/workspaces/api/workspaces/{ws}/events", "", owner},
	{"GET /workspaces/api/agents", "/workspaces/api/agents", "", merged},
	{"GET /workspaces/api/agents/{id}", "/workspaces/api/agents/{agent}", "", owner},
	{"POST /workspaces/api/agents", "/workspaces/api/agents", `{"repositoryId":"` + lt.RepoID + `","workId":"{work}"}`, owner},
	{"POST /workspaces/api/agents/{id}/discard", "/workspaces/api/agents/{agent}/discard", "{}", owner},
	{"POST /workspaces/api/agents/{id}/prompt", "/workspaces/api/agents/{agent}/prompt", `{"text":"hi"}`, owner},
	{"POST /workspaces/api/agents/{id}/interrupt", "/workspaces/api/agents/{agent}/interrupt", "", owner},
	{"POST /workspaces/api/agents/{id}/stop", "/workspaces/api/agents/{agent}/stop", "", owner},
	{"POST /workspaces/api/agents/{id}/restart", "/workspaces/api/agents/{agent}/restart", "", owner},
	{"POST /workspaces/api/agents/{id}/yield", "/workspaces/api/agents/{agent}/yield", "", owner},
	{"GET /workspaces/api/agents/{id}/sessions", "/workspaces/api/agents/{agent}/sessions", "", owner},
	{"GET /workspaces/api/agents/{id}/sessions/{sessionId}/transcript", "/workspaces/api/agents/{agent}/sessions/s1/transcript", "", owner},
	{"GET /workspaces/api/agents/{id}/active-process", "/workspaces/api/agents/{agent}/active-process", "", owner},
	{"POST /workspaces/api/agent-dispatches", "/workspaces/api/agent-dispatches",
		`{"repositoryId":"` + lt.RepoID + `","wrapperBranch":"ticket/x","workId":"{work}"}`, owner},
	{"POST /workspaces/api/agent-dispatches/delivery", "/workspaces/api/agent-dispatches/delivery", `{"workId":"{work}","text":"hi"}`, owner},
	{"POST /workspaces/api/agent-dispatches/blocked", "/workspaces/api/agent-dispatches/blocked", `{"workId":"{work}","blocked":true}`, owner},
	{"POST /workspaces/api/agent-dispatches/entity", "/workspaces/api/agent-dispatches/entity", `{"workId":"{work}"}`, owner},
	{"GET /workspaces/api/agent-dispatches/references", "/workspaces/api/agent-dispatches/references?workId=x", "", merged},
	{"POST /workspaces/api/agents/{agentId}/waits", "/workspaces/api/agents/{agent}/waits", `{"label":"x"}`, owner},
	{"GET /workspaces/api/agents/{agentId}/waits", "/workspaces/api/agents/{agent}/waits", "", owner},
	{"DELETE /workspaces/api/agents/{agentId}/waits/{waitId}", "/workspaces/api/agents/{agent}/waits/{wait}", "", owner},
	{"POST /workspaces/api/desks/{projectId}/waits", "/workspaces/api/desks/" + lt.ProjectID + "/waits", `{"label":"x"}`, toggled},
	{"GET /workspaces/api/desks/{projectId}/waits", "/workspaces/api/desks/" + lt.ProjectID + "/waits", "", merged},
	{"DELETE /workspaces/api/desks/{projectId}/waits/{waitId}", "/workspaces/api/desks/" + lt.ProjectID + "/waits/{wait}", "", owner},
	{"POST /workspaces/api/project-agent/waits", "/workspaces/api/project-agent/waits", `{"label":"x"}`, toggled},
	{"GET /workspaces/api/project-agent/waits", "/workspaces/api/project-agent/waits", "", merged},
	{"DELETE /workspaces/api/project-agent/waits/{waitId}", "/workspaces/api/project-agent/waits/{wait}", "", owner},
	{"GET /workspaces/api/agents/{id}/prompt-draft", "/workspaces/api/agents/{agent}/prompt-draft", "", owner},
	{"PUT /workspaces/api/agents/{id}/prompt-draft", "/workspaces/api/agents/{agent}/prompt-draft", `{"content":"x"}`, owner},
	{"DELETE /workspaces/api/agents/{id}/prompt-draft", "/workspaces/api/agents/{agent}/prompt-draft", "", owner},
	{"GET /workspaces/api/agents/{id}/prompt-attachments", "/workspaces/api/agents/{agent}/prompt-attachments", "", owner},
	{"POST /workspaces/api/agents/{id}/prompt-attachments", "/workspaces/api/agents/{agent}/prompt-attachments", "{}", owner},
	{"PUT /workspaces/api/agents/{id}/prompt-attachments/{attachmentId}", "/workspaces/api/agents/{agent}/prompt-attachments/a1", "{}", owner},
	{"GET /workspaces/api/agents/{id}/prompt-attachments/{attachmentId}/content", "/workspaces/api/agents/{agent}/prompt-attachments/a1/content", "", owner},
	{"DELETE /workspaces/api/agents/{id}/prompt-attachments/{attachmentId}", "/workspaces/api/agents/{agent}/prompt-attachments/a1", "", owner},
	{"POST /workspaces/api/branches/merge", "/workspaces/api/branches/merge?repositoryId=" + lt.RepoID, `{"source":"{branch}"}`, owner},
	{"POST /workspaces/api/branches/cleanup", "/workspaces/api/branches/cleanup?repositoryId=" + lt.RepoID, `{"branch":"{branch}"}`, owner},
	{"POST /workspaces/api/branches/resolution", "/workspaces/api/branches/resolution?repositoryId=" + lt.RepoID, `{"branch":"{branch}"}`, merged},
	{"POST /workspaces/api/gc/branches", "/workspaces/api/gc/branches", `{"dryRun":true,"repositories":[]}`, java},
	{"GET /workspaces/api/history", "/workspaces/api/history?repositoryId=" + lt.RepoID, "", merged},
	{"GET /workspaces/api/history/{id}", "/workspaces/api/history/{ws}", "", owner},
	{"GET /workspaces/api/history/{id}/agent-sessions", "/workspaces/api/history/{ws}/agent-sessions", "", owner},
	{"GET /workspaces/api/history/{id}/agent-sessions/{sessionId}/transcript", "/workspaces/api/history/{ws}/agent-sessions/s1/transcript", "", owner},
	{"PATCH /workspaces/api/history/{id}", "/workspaces/api/history/{ws}", `{"result":"x"}`, owner},
	{"GET /workspaces/api/work/workspaces", "/workspaces/api/work/workspaces", "", merged},
	{"GET /workspaces/api/work/{workRef}/workspaces", "/workspaces/api/work/qits-1/workspaces", "", merged},
	{"GET /workspaces/api/pins", "/workspaces/api/pins", "", merged},
	{"POST /workspaces/api/capture", "/workspaces/api/capture", "{}", toggled},
	{"GET /workspaces/api/events", "/workspaces/api/events", "", merged},
	{"GET /workspaces/api/technical-processes/{id}/events", "/workspaces/api/technical-processes/{proc}/events", "", owner},
	{"/workspaces/daemon/{id}", "/workspaces/daemon/{ws}", "", owner},
	{"/workspaces/daemon/stream/", "/workspaces/daemon/stream/{nonce}", "", owner},
	{"/workspaces/container/", "/workspaces/container/{ws}/api/status", "", owner},
	{"/workspaces/agent/", "/workspaces/agent/{agent}/status", "", owner},
}

// The ownership table: every route, for a Java-owned and a Go-owned thing, with the toggle on
// and off.
func TestTheOwnerAnswers(t *testing.T) {
	e := start(t, false)
	if len(ownership) != drain.Rules() {
		t.Fatalf("the table has %d routes, the drain %d rules", len(ownership), drain.Rules())
	}
	method := func(pattern string) string {
		if m, _, ok := strings.Cut(pattern, " "); ok {
			return m
		}
		return http.MethodGet
	}
	for _, row := range ownership {
		if !drain.HasRule(row.pattern) {
			t.Errorf("%s: no such route", row.pattern)
			continue
		}
		for _, on := range []bool{false, true} {
			for _, javaSide := range []bool{true, false} {
				e.restore(t)
				ids := strings.NewReplacer("{ws}", e.goWS, "{agent}", e.goAgent.String(), "{wait}", e.goWait.String(),
					"{proc}", e.goProc, "{nonce}", goNonce, "{work}", e.goWork, "{branch}", e.goBranch)
				if javaSide {
					ids = strings.NewReplacer("{ws}", javaWS, "{agent}", javaAgent.String(), "{wait}", uuid.NewString(),
						"{proc}", javaProc, "{nonce}", javaNonce, "{work}", javaWork, "{branch}", "ticket/java")
				}
				e.toggles.set(map[bool]string{true: "true", false: "false"}[on])
				path, body := ids.Replace(row.path), ids.Replace(row.body)
				u, _ := url.Parse(path)
				m := method(row.pattern)
				a := e.call(t, m, path, body)
				asked := e.java.hit(m, u.Path)
				by := "go"
				if a.header.Get(drain.Header) == "java" {
					by = "java"
				}
				want := ""
				switch row.kind {
				case owner:
					want = map[bool]string{true: "java", false: "go"}[javaSide]
				case toggled:
					want = map[bool]string{true: "go", false: "java"}[on]
				case java:
					want = "java"
				case merged:
					want = "go"
					if !asked {
						t.Errorf("%s (java %v, toggle %v): Java was not asked", row.pattern, javaSide, on)
					}
				}
				if by != want {
					t.Errorf("%s (java %v, toggle %v): %s answered %d, want %s", row.pattern, javaSide, on, by, a.status, want)
				}
				if want == "go" && row.kind != merged && asked {
					t.Errorf("%s (java %v, toggle %v): Go answered, and Java was asked too", row.pattern, javaSide, on)
				}
				if by == "java" && a.header.Get("X-Java-Authorization") != "Bearer "+e.token {
					t.Errorf("%s: Java did not get the caller's own bearer", row.pattern)
				}
				e.java.mu.Lock()
				e.java.hits = nil
				e.java.mu.Unlock()
			}
		}
	}
}

// Lists answer both services' items: ordered by id (Java's first) or newest first (Go's first),
// and an item both hold is kept once.
func TestListsAreMerged(t *testing.T) {
	e := start(t, false)
	a := e.call(t, "GET", "/workspaces/api/workspaces?repositoryId="+lt.RepoID, "")
	var ws struct {
		Entries []struct {
			Workspace struct {
				ID int64 `json:"id"`
			} `json:"workspace"`
		} `json:"entries"`
	}
	decode(t, a.body, &ws)
	if a.header.Get(drain.Header) != "merged" || len(ws.Entries) != 2 || ws.Entries[0].Workspace.ID != 42 ||
		ws.Entries[1].Workspace.ID != drain.GoIDStart {
		t.Fatalf("workspaces: %s %s", a.header.Get(drain.Header), a.body)
	}

	a = e.call(t, "GET", "/workspaces/api/agents", "")
	var ag struct {
		Agents []struct {
			AgentID string `json:"agentId"`
		} `json:"agents"`
	}
	decode(t, a.body, &ag)
	if len(ag.Agents) != 2 || ag.Agents[0].AgentID != e.goAgent.String() || ag.Agents[1].AgentID != javaAgent.String() {
		t.Fatalf("agents: %s", a.body)
	}

	// A search in one workspace asks its owner alone.
	a = e.call(t, "GET", "/workspaces/api/agents?workspaceId="+javaWS, "")
	if a.header.Get(drain.Header) != "java" {
		t.Fatalf("a Java workspace's agents: %s", a.header.Get(drain.Header))
	}
	a = e.call(t, "GET", "/workspaces/api/agents?workspaceId="+e.goWS, "")
	if a.header.Get(drain.Header) != "" {
		t.Fatalf("a Go workspace's agents: %s", a.header.Get(drain.Header))
	}

	// Pins: Java's 1 is Go's 1 too, kept once.
	a = e.call(t, "GET", "/workspaces/api/pins", "")
	var pins struct {
		GeneratedAt string `json:"generatedAt"`
		Pins        []struct {
			Version string `json:"version"`
		} `json:"pins"`
	}
	decode(t, a.body, &pins)
	var versions []string
	for _, p := range pins.Pins {
		versions = append(versions, p.Version)
	}
	if strings.Join(versions, ",") != "1,0.9" || pins.GeneratedAt == "2026-01-01T00:00:00Z" {
		t.Fatalf("pins: %s", a.body)
	}

	// A released branch: either side's agents, or-ed.
	a = e.call(t, "POST", "/workspaces/api/branches/resolution?repositoryId="+lt.RepoID, `{"branch":"ticket/none"}`)
	var res struct {
		Resolved bool     `json:"resolved"`
		AgentIDs []string `json:"agentIds"`
	}
	decode(t, a.body, &res)
	if a.header.Get(drain.Header) != "merged" || !res.Resolved || len(res.AgentIDs) != 1 || res.AgentIDs[0] != javaAgent.String() {
		t.Fatalf("resolution: %d %s", a.status, a.body)
	}
}

// When Java cannot be reached, a list answers the Go part and says so; a forward answers 502.
func TestJavaUnreachable(t *testing.T) {
	e := start(t, false)
	e.java.srv.Close()
	a := e.call(t, "GET", "/workspaces/api/workspaces?repositoryId="+lt.RepoID, "")
	if a.status != http.StatusOK || a.header.Get(drain.Header) != "java-unreachable" || !strings.Contains(string(a.body), "1000000") {
		t.Fatalf("list: %d %s %s", a.status, a.header.Get(drain.Header), a.body)
	}
	a = e.call(t, "GET", "/workspaces/api/workspaces/"+javaWS, "")
	if a.status != http.StatusBadGateway || a.header.Get(drain.Header) != "java-unreachable" ||
		!strings.Contains(string(a.body), "Java workspaces service") {
		t.Fatalf("forward: %d %s %s", a.status, a.header.Get(drain.Header), a.body)
	}
	// A new agent with the toggle on, when Java cannot say whether it holds the item: nothing is created.
	e.toggles.set("true")
	a = e.call(t, "POST", "/workspaces/api/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/x","workId":"new"}`)
	if a.status != http.StatusBadGateway {
		t.Fatalf("dispatch: %d %s", a.status, a.body)
	}
	// The global stream is Go's alone.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/workspaces/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get(drain.Header) != "java-unreachable" {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get(drain.Header))
	}
}

// A dispatch: the toggle decides where a new agent goes; a work item with a live agent stays on
// its side whatever the toggle says.
func TestDispatchesStayWithTheirAgent(t *testing.T) {
	e := start(t, false)
	dispatch := func(work string) string {
		t.Helper()
		a := e.call(t, "POST", "/workspaces/api/agent-dispatches",
			`{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/`+work+`","workId":"`+work+`"}`)
		if a.header.Get(drain.Header) == "java" {
			return "java"
		}
		return "go"
	}
	for _, c := range []struct {
		toggle, work, want string
	}{
		{"false", "fresh-1", "java"},
		{"true", "fresh-2", "go"},
		{"broken", "fresh-3", "java"},
		{"false", e.goWork, "go"},  // Go's ACTIVE agent
		{"true", javaWork, "java"}, // Java's ACTIVE agent
	} {
		e.toggles.set(c.toggle)
		if got := dispatch(c.work); got != c.want {
			t.Errorf("toggle %s, work %s: %s, want %s", c.toggle, c.work, got, c.want)
		}
	}

	// The toggle and Java's agents are asked with the service's own bearer.
	e.toggles.mu.Lock()
	toggleAuth := e.toggles.auth
	e.toggles.mu.Unlock()
	e.java.mu.Lock()
	refsAuth := e.java.auth["/workspaces/api/agent-dispatches/references"]
	e.java.mu.Unlock()
	if toggleAuth != "Bearer service-token" || refsAuth != "Bearer service-token" {
		t.Errorf("bearers: toggle %q, references %q", toggleAuth, refsAuth)
	}

	// An OBSOLETE agent on one side keeps the item there too.
	e.java.mu.Lock()
	e.java.refs["java-obsolete"] = "OBSOLETE"
	e.java.mu.Unlock()
	e.toggles.set("true")
	if got := dispatch("java-obsolete"); got != "java" {
		t.Errorf("Java's OBSOLETE agent: %s", got)
	}
	q := store.New(e.life.Service.DB)
	a, err := q.GetAgent(context.Background(), e.goAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.life.Service.DB.Exec(context.Background(), "update agent_worktree set state = 'OBSOLETE' where id = $1", a.ID); err != nil {
		t.Fatal(err)
	}
	e.toggles.set("false")
	if got := dispatch(a.WorkID); got != "go" {
		t.Errorf("Go's OBSOLETE agent: %s", got)
	}
}

// The branch sweep runs once, on Java, keeping the Go agents' branches.
func TestTheSweepKeepsTheGoBranches(t *testing.T) {
	e := start(t, false)
	a := e.call(t, "POST", "/workspaces/api/gc/branches", `{"dryRun":false,"repositories":[{"id":"r"}],"keepPrefixes":["release/"]}`)
	if a.header.Get(drain.Header) != "java" {
		t.Fatalf("sweep: %d %s", a.status, a.body)
	}
	var sent struct {
		DryRun       bool             `json:"dryRun"`
		Repositories []map[string]any `json:"repositories"`
		KeepPrefixes []string         `json:"keepPrefixes"`
	}
	decode(t, []byte(e.java.body("/workspaces/api/gc/branches")), &sent)
	if sent.DryRun || len(sent.Repositories) != 1 || strings.Join(sent.KeepPrefixes, ",") != "release/,"+e.goBranch {
		t.Fatalf("Java was sent %+v", sent)
	}
}

// Server-sent events of a Java workspace stream through, and the Java stream ends when the
// subscriber goes.
func TestServerSentEventsPassThrough(t *testing.T) {
	e := start(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/workspaces/api/workspaces/"+javaWS+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Header.Get(drain.Header) != "java" || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	readEvents(t, res.Body, "java-hint", "java-tick")
	cancel()
	res.Body.Close()
	select {
	case <-e.java.streamEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the Java stream did not end with its subscriber")
	}

	// A Java technical process ends, and so does the stream.
	res2 := e.call(t, "GET", "/workspaces/api/technical-processes/"+javaProc+"/events", "")
	if res2.header.Get(drain.Header) != "java" {
		t.Fatalf("process: %v", res2.header)
	}
}

// The global stream carries the Go service's hints and the Java service's events.
func TestTheGlobalStreamFansInJava(t *testing.T) {
	e := start(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.url+"/workspaces/api/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.Header.Get(drain.Header) != "" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	go func() {
		for ctx.Err() == nil {
			e.hub.AgentActivityChanged(lt.RepoID, 1)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	readEvents(t, res.Body, "java-hint", "java-tick", "agent-activity")
	cancel()
	select {
	case <-e.java.streamEnded:
	case <-time.After(5 * time.Second):
		t.Fatal("the Java stream did not end with its subscriber")
	}
}

// WebSockets of Java-owned rows pass through both ways, closes too: the daemon's control socket,
// the stream tunnel and the proxies.
func TestWebSocketsPassThrough(t *testing.T) {
	e := start(t, false)
	for _, path := range []string{
		"/workspaces/daemon/" + javaWS,
		"/workspaces/daemon/stream/" + javaNonce,
		"/workspaces/container/" + javaWS + "/api/terminal",
		"/workspaces/agent/" + javaAgent.String() + "/chat",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		u := "ws" + strings.TrimPrefix(e.url, "http") + path
		c, res, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}}})
		if err != nil {
			cancel()
			t.Fatalf("%s: %v", path, err)
		}
		if res.Header.Get(drain.Header) != "java" {
			t.Errorf("%s: answered by %q", path, res.Header.Get(drain.Header))
		}
		if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
			t.Fatal(err)
		}
		_, msg, err := c.Read(ctx)
		if err != nil || string(msg) != "java:hello" {
			t.Fatalf("%s: %q %v", path, msg, err)
		}
		_ = c.Close(websocket.StatusNormalClosure, "")
		select {
		case <-e.java.wsEnded:
		case <-ctx.Done():
			t.Fatalf("%s: the Java side did not see the close", path)
		}
		cancel()
	}
}

// Without QITS_WORKSPACES_JAVA_URL there is no drain: everything is Go's, Java is never asked,
// and the toggle is not read.
func TestNoJavaURLNoDrain(t *testing.T) {
	t.Setenv("QITS_WORKSPACES_JAVA_URL", "")
	if d, err := drain.FromEnv(drain.Options{}); d != nil || err != nil {
		t.Fatalf("FromEnv: %v %v", d, err)
	}
	e := start(t, true)
	for _, path := range []string{"/workspaces/api/workspaces/" + javaWS, "/workspaces/api/workspaces?repositoryId=" + lt.RepoID,
		"/workspaces/api/agents/" + javaAgent.String()} {
		a := e.call(t, "GET", path, "")
		if a.header.Get(drain.Header) != "" {
			t.Errorf("%s: %v", path, a.header)
		}
	}
	e.toggles.set("broken")
	a := e.call(t, "POST", "/workspaces/api/capture", "{}")
	if a.header.Get(drain.Header) != "" {
		t.Errorf("capture: %v", a.header)
	}
	e.java.mu.Lock()
	defer e.java.mu.Unlock()
	if len(e.java.hits) != 0 {
		t.Fatalf("Java was asked: %v", e.java.hits)
	}
}

// The settings: a Java URL needs the toggles; a bad origin stops the start.
func TestSettings(t *testing.T) {
	t.Setenv("QITS_WORKSPACES_JAVA_URL", "https://workspaces-java.qits.example.org")
	t.Setenv("QITS_TOGGLES_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if _, err := drain.FromEnv(drain.Options{}); err == nil || !strings.Contains(err.Error(), "QITS_TOGGLES_URL") {
		t.Fatalf("no toggles: %v", err)
	}
	t.Setenv("QITS_WORKSPACES_JAVA_URL", "workspaces-java")
	t.Setenv("QITS_DOMAIN", "example.org")
	if _, err := drain.FromEnv(drain.Options{}); err == nil || !strings.Contains(err.Error(), "not an origin") {
		t.Fatalf("bad origin: %v", err)
	}
	t.Setenv("QITS_WORKSPACES_JAVA_URL", "https://workspaces-java.qits.example.org/")
	pool := testkit.Database(t)
	d, err := drain.FromEnv(drain.Options{DB: pool, Processes: func(string) bool { return false }, Nonces: func(string) bool { return false }})
	if err != nil || d == nil {
		t.Fatalf("FromEnv: %v %v", d, err)
	}
}

// The shipped schema starts workspace ids at GoIDStart (V0003).
func TestGoWorkspaceIDsStartAtAMillion(t *testing.T) {
	pool := testkit.ShippedDatabase(t)
	q := store.New(pool)
	for want := int64(drain.GoIDStart); want < drain.GoIDStart+2; want++ {
		w, err := q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: lt.RepoID})
		if err != nil {
			t.Fatal(err)
		}
		if w.ID != want {
			t.Fatalf("row %d, want %d", w.ID, want)
		}
	}
}

// The toggle: on only for 200 true; an answer is kept for the cache time; a failure warns at
// most once a minute.
func TestTheToggle(t *testing.T) {
	f := &fakeToggles{value: "true"}
	srv := httptestServer(t, f)
	now := time.Unix(0, 0)
	var warned int
	tg := &drain.Toggle{URL: srv, Slug: drain.ToggleSlug, Client: http.DefaultClient, Now: func() time.Time { return now },
		Log: warnCounter(&warned)}
	ctx := context.Background()
	if !tg.On(ctx) {
		t.Fatal("true is off")
	}
	f.set("false")
	if !tg.On(ctx) {
		t.Fatal("the answer was not kept")
	}
	now = now.Add(drain.ToggleCache)
	if tg.On(ctx) {
		t.Fatal("false is on")
	}
	for _, v := range []string{"broken", "yes", "broken"} {
		f.set(v)
		now = now.Add(drain.ToggleCache)
		if tg.On(ctx) {
			t.Fatalf("%s is on", v)
		}
	}
	if warned != 1 {
		t.Fatalf("warned %d times", warned)
	}
	now = now.Add(time.Minute)
	f.set("broken")
	tg.On(ctx)
	if warned != 2 {
		t.Fatalf("warned %d times after a minute", warned)
	}
	// Unreachable is off, within the timeout.
	tg = &drain.Toggle{URL: "http://127.0.0.1:1", Slug: drain.ToggleSlug, Client: http.DefaultClient}
	if tg.On(ctx) {
		t.Fatal("unreachable is on")
	}
}

// Merging two answers.
func TestMergeJSON(t *testing.T) {
	for _, c := range []struct{ goBody, javaBody, want string }{
		{`[1,2]`, `[2,3]`, `[1,2,3]`},
		{`{"entries":[{"a":1}],"total":1}`, `{"entries":[{"b":2}],"total":5,"more":true}`, `{"entries":[{"a":1},{"b":2}],"more":true,"total":1}`},
		{`{"resolved":false,"agentIds":[]}`, `{"resolved":true,"agentIds":["x"]}`, `{"agentIds":["x"],"resolved":true}`},
	} {
		got, err := drain.MergeJSON([]byte(c.goBody), []byte(c.javaBody), false)
		if err != nil || string(got) != c.want {
			t.Errorf("%s + %s = %s %v, want %s", c.goBody, c.javaBody, got, err, c.want)
		}
	}
	if _, err := drain.MergeJSON([]byte(`{}`), []byte(`[]`), false); err == nil {
		t.Error("an object and a list merged")
	}
}
