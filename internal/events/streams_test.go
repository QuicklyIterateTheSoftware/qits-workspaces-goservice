package events_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func testHub() *events.Hub {
	h := events.NewHub()
	h.Debounce = 150 * time.Millisecond
	h.Heartbeat = time.Hour
	return h
}

// --- the streams ---

// workspaces are the rows: 1 is ACTIVE in the fixture repository, 2 is
// ACTIVE in a repository of another project, 3 is resolved.
type workspaces struct{}

const otherRepo = "00000000-0000-4000-8000-0000000000ee"

func (workspaces) GetWorkspace(_ context.Context, id int64) (store.Workspace, error) {
	switch id {
	case 1:
		return store.Workspace{ID: 1, RepositoryID: ptrTo(lt.RepoID), Status: apigen.WorkspaceStatusActive.String()}, nil
	case 2:
		return store.Workspace{ID: 2, RepositoryID: ptrTo(otherRepo), Status: apigen.WorkspaceStatusActive.String()}, nil
	case 3:
		return store.Workspace{ID: 3, RepositoryID: ptrTo(lt.RepoID), Status: apigen.WorkspaceStatusIntegrated.String()}, nil
	}
	return store.Workspace{}, pgx.ErrNoRows
}

func (w workspaces) FindActiveWorkspace(ctx context.Context, id int64) (store.Workspace, error) {
	if row, err := w.GetWorkspace(ctx, id); err == nil && row.Status == apigen.WorkspaceStatusActive.String() {
		return row, nil
	}
	return store.Workspace{}, pgx.ErrNoRows
}

type env struct {
	url   string
	hub   *events.Hub
	procs *lifecycle.Processes
	repos *lt.Repos
	idp   *testkit.Idp
	admin string
}

func serve(t *testing.T) *env {
	t.Helper()
	e := &env{hub: testHub(), procs: lifecycle.NewProcesses(), idp: testkit.NewIdp(t), repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
		lt.RepoID: {ID: lt.RepoID, Name: "invoices", ProjectID: lt.ProjectID, MainBranch: "master"},
		otherRepo: {ID: otherRepo, Name: "elsewhere", ProjectID: "00000000-0000-4000-8000-0000000000ff", MainBranch: "main"},
	}}}
	e.hub.Heartbeat = 200 * time.Millisecond
	mux := http.NewServeMux()
	served, gate := events.API{Hub: e.hub, Workspaces: workspaces{}, Processes: e.procs, Repositories: e.repos,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, apitest.Gate(e.idp.Validator())
	apigen.RegisterGlobalEventsController(mux, served, gate, apitest.Failed)
	apigen.RegisterWorkspaceEventsController(mux, served, gate, apitest.Failed)
	apigen.RegisterTechnicalProcessEventsController(mux, served, gate, apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e.url = srv.URL
	e.admin = e.idp.Mint(t, api.Admin)
	return e
}

type stream struct {
	res   *http.Response
	data  chan string
	close func()
}

// open opens a stream and reads its data lines; "<eof>" marks its end.
func (e *env) open(t *testing.T, path string) *stream {
	t.Helper()
	return e.openAs(t, path, e.admin)
}

func (e *env) openAs(t *testing.T, path, bearer string) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.url+"/workspaces/api"+path, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	s := &stream{res: res, data: make(chan string, 1000), close: func() { cancel(); res.Body.Close() }}
	t.Cleanup(s.close)
	if res.StatusCode != http.StatusOK {
		return s
	}
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if line, ok := strings.CutPrefix(sc.Text(), "data:"); ok {
				s.data <- line
			}
		}
		s.data <- "<eof>"
	}()
	return s
}

// await is the first data line holding want within two seconds.
func (s *stream) await(t *testing.T, want string) string {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case line := <-s.data:
			if strings.Contains(line, want) {
				return line
			}
		case <-deadline:
			t.Fatalf("no %q on the stream", want)
		}
	}
}

func TestAWorkspaceStreamCarriesItsHintsAndPings(t *testing.T) {
	e := serve(t)
	s := e.open(t, "/workspaces/1/events")
	if s.res.StatusCode != 200 || s.res.Header.Get("Content-Type") != "text/event-stream" ||
		s.res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("%d %v", s.res.StatusCode, s.res.Header)
	}
	waitFor(t, func() bool { return e.hub.OpenChannels() == 1 })
	e.hub.RuntimeChanged("r1", 1)
	if got := s.await(t, "git"); got != "git-status" {
		t.Fatalf("%q", got)
	}
	if got := s.await(t, "ping"); got != "ping" {
		t.Fatalf("%q", got)
	}
	// The browser leaves: the stream is unsubscribed.
	s.close()
	waitFor(t, func() bool { return e.hub.OpenChannels() == 0 && e.hub.OpenStreams() == 0 })
}

func TestTheGlobalStreamCarriesTheGlobalHints(t *testing.T) {
	e := serve(t)
	s := e.open(t, "/events")
	waitFor(t, func() bool { return e.hub.OpenChannels() == 1 })
	e.hub.AgentActivityChanged("r1", 3)
	if got := s.await(t, "agent"); got != "agent-activity" {
		t.Fatalf("%q", got)
	}
}

func TestAWorkspaceStreamOfNoActiveWorkspaceIsNotFound(t *testing.T) {
	e := serve(t)
	for _, id := range []string{"3", "7", "abc", "0", "-1", strings.Repeat("9", 30)} {
		if s := e.open(t, "/workspaces/"+id+"/events"); s.res.StatusCode != 404 {
			t.Fatalf("%s: %d", id, s.res.StatusCode)
		}
	}
	if e.hub.OpenStreams() != 0 {
		t.Fatal("a refused stream counts as open")
	}
}

// A browser that stops reading is dropped: its stream ends.
func TestASlowBrowserIsDropped(t *testing.T) {
	e := serve(t)
	e.hub.Buffer = 1
	e.hub.Debounce = time.Millisecond
	e.hub.WriteTimeout = 100 * time.Millisecond
	// A browser that never reads its body.
	req, _ := http.NewRequest(http.MethodGet, e.url+"/workspaces/api/workspaces/1/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.admin)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	waitFor(t, func() bool { return e.hub.OpenChannels() == 1 })
	// Flood until the socket buffers fill and the hub drops the stream.
	for i := 0; e.hub.OpenStreams() > 0 && i < 2_000_000; i++ {
		for _, topic := range []events.Topic{events.Files, events.Commands, events.Telemetry, events.Agents, events.GitStatus} {
			e.hub.Fire("", 1, topic)
		}
	}
	waitFor(t, func() bool { return e.hub.OpenStreams() == 0 && e.hub.OpenChannels() == 0 })
}

func TestTheServiceHoldsAtMostMaxStreams(t *testing.T) {
	e := serve(t)
	e.hub.MaxStreams = 1
	first := e.open(t, "/events")
	if first.res.StatusCode != 200 {
		t.Fatal(first.res.StatusCode)
	}
	if second := e.open(t, "/events"); second.res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%d", second.res.StatusCode)
	}
	first.close()
	waitFor(t, func() bool { return e.hub.OpenStreams() == 0 })
	if third := e.open(t, "/events"); third.res.StatusCode != 200 {
		t.Fatalf("%d", third.res.StatusCode)
	}
}

// --- the technical process stream (Java TechnicalProcessEventsControllerTest) ---

func body(t *testing.T, s *stream) []string {
	t.Helper()
	var lines []string
	for {
		select {
		case l := <-s.data:
			if l == "<eof>" {
				return lines
			}
			lines = append(lines, l)
		case <-time.After(3 * time.Second):
			t.Fatalf("the stream did not end: %v", lines)
		}
	}
}

func TestATerminalProcessReplaysAllFramesAndCompletesTheStream(t *testing.T) {
	e := serve(t)
	p := e.procs.Begin(1)
	p.OpenSegment("container")
	p.AppendLine("container", "created abc")
	p.SettleSegment("container", true)
	p.CompleteNoOp("container-start", "already running")
	lines := strings.Join(body(t, e.open(t, "/technical-processes/"+p.ID+"/events")), "\n")
	open, line, done := strings.Index(lines, `"segment-open"`), strings.Index(lines, "created abc"), strings.Index(lines, `"done"`)
	if open < 0 || line < 0 || done < 0 || open > done {
		t.Fatalf("%s", lines)
	}
}

func TestALiveProcessStreamsReplayThenLiveThenDone(t *testing.T) {
	e := serve(t)
	p := e.procs.Begin(1)
	p.OpenSegment("clone")
	p.AppendLine("clone", "replayed-line")
	s := e.open(t, "/technical-processes/"+p.ID+"/events")
	s.await(t, "replayed-line")
	p.AppendLine("clone", "live-line")
	s.await(t, "live-line")
	p.SettleSegment("clone", true)
	p.CompleteNoOp("container-start", "noop")
	s.await(t, `"done"`)
	s.await(t, "<eof>")
}

func TestTheHeartbeatPingsALiveStream(t *testing.T) {
	e := serve(t)
	p := e.procs.Begin(1)
	s := e.open(t, "/technical-processes/"+p.ID+"/events")
	got := s.await(t, `"ping"`)
	if got != `{"segment":null,"kind":"ping","seq":-1,"line":null,"status":null,"hint":null,"hintTarget":null}` {
		t.Fatalf("%s", got)
	}
	p.FailProvision("stop")
	s.await(t, "<eof>")
}

func TestAnUnknownProcessIdIsA404(t *testing.T) {
	e := serve(t)
	if s := e.open(t, "/technical-processes/no-such-process/events"); s.res.StatusCode != 404 {
		t.Fatalf("%d", s.res.StatusCode)
	}
}

func TestFrameJSONCarriesSegmentLineAndStatusFields(t *testing.T) {
	e := serve(t)
	p := e.procs.Begin(1)
	p.OpenSegment("clone")
	p.AppendLine("clone", "hello")
	p.SettleSegment("clone", false)
	p.FailProvision("")
	lines := body(t, e.open(t, "/technical-processes/"+p.ID+"/events"))
	var line, failed bool
	for _, l := range lines {
		var f map[string]any
		if err := json.Unmarshal([]byte(l), &f); err != nil {
			t.Fatalf("%s: %v", l, err)
		}
		for _, k := range []string{"segment", "kind", "seq", "line", "status", "hint", "hintTarget"} {
			if _, ok := f[k]; !ok {
				t.Fatalf("%s lacks %s", l, k)
			}
		}
		line = line || f["segment"] == "clone" && f["line"] == "hello"
		failed = failed || f["status"] == "failed"
	}
	if !line || !failed {
		t.Fatalf("%v", lines)
	}
}

// The lifecycle's process hook reaches the workspace's stream.
func TestAProcessBeginningAndEndingHintsItsWorkspace(t *testing.T) {
	e := serve(t)
	e.procs.OnChange = e.hub.ProcessChanged
	s := e.open(t, "/workspaces/1/events")
	waitFor(t, func() bool { return e.hub.OpenChannels() == 1 })
	p := e.procs.Begin(1)
	s.await(t, "process")
	time.Sleep(200 * time.Millisecond) // past the debounce window
	p.FailProvision("")
	s.await(t, "process")
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("the condition did not hold in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A bound desk streams only its own project's workspaces and processes.
func TestTheStreamsBindTheDesk(t *testing.T) {
	e := serve(t)
	own := e.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.DeskAdmin)
	other := e.idp.MintWith(t, map[string]any{"project": "00000000-0000-4000-8000-0000000000ff"}, api.DeskAdmin)
	mine, theirs := e.procs.Begin(1), e.procs.Begin(2)
	for _, c := range []struct {
		path, bearer string
		code         int
	}{
		{"/workspaces/1/events", own, 200},
		{"/workspaces/2/events", own, 403},
		{"/workspaces/1/events", other, 403},
		{"/technical-processes/" + mine.ID + "/events", own, 200},
		{"/technical-processes/" + theirs.ID + "/events", own, 403},
		{"/technical-processes/" + mine.ID + "/events", other, 403},
		{"/workspaces/2/events", e.admin, 200},
		{"/events", other, 200},
	} {
		s := e.openAs(t, c.path, c.bearer)
		if s.res.StatusCode != c.code {
			t.Fatalf("%s: %d, want %d", c.path, s.res.StatusCode, c.code)
		}
		s.close()
	}
	e.repos.Down = true
	if s := e.openAs(t, "/workspaces/1/events", own); s.res.StatusCode != 403 {
		t.Fatalf("a registry that does not answer: %d", s.res.StatusCode)
	}
}

func ptrTo(s string) *string { return &s }
