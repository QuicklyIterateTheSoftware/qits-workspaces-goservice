package daemonhost_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// slot inserts an ACTIVE workspace; with a subject, it holds a token with that subject.
func slot(t *testing.T, env *testkit.Env, subject string) int64 {
	t.Helper()
	ctx := context.Background()
	w, err := store.New(env.Deps.DB).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "repo-1"})
	if err != nil {
		t.Fatal(err)
	}
	if subject != "" {
		if _, err := env.Deps.DB.Exec(ctx, `update workspace set commissioned_token_id = $2,
			commissioned_token_subject = $3 where id = $1`, w.ID, "token-"+subject, subject); err != nil {
			t.Fatal(err)
		}
	}
	return w.ID
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func daemon(env *testkit.Env, id int64, bearer string) *daemontest.Daemon {
	return &daemontest.Daemon{Base: env.URL, WorkspaceID: strconv.FormatInt(id, 10), Bearer: bearer}
}

// recorder is a Listener that keeps what it heard.
type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, s)
}

func (r *recorder) DaemonConnected(info daemonhost.Info) {
	r.add(fmt.Sprintf("connected %d %d", info.WorkspaceID, info.CapabilityVersion))
}
func (r *recorder) DaemonFrame(id int64, m daemonproto.Message) {
	r.add(fmt.Sprintf("frame %d %s", id, m.Type()))
}
func (r *recorder) DaemonDisconnected(id int64) { r.add(fmt.Sprintf("disconnected %d", id)) }

func (r *recorder) has(s string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e == s {
			return true
		}
	}
	return false
}

func TestHandshakeRegistersAndAcks(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Connect(t)
	if _, ok := d.Next(t).(daemonproto.Ack); !ok {
		t.Fatal("no ack")
	}
	reg := env.Deps.Daemons.Registry
	eventually(t, "connected", func() bool { return rec.has(fmt.Sprintf("connected %d 14", id)) })
	info, ok := reg.Lookup(id)
	if !ok || !reg.Live(id) {
		t.Fatal("not live")
	}
	if info.Label != fmt.Sprintf("ws-%d", id) || info.RepoID != "repo-1" || info.CapabilityVersion != 14 ||
		info.DaemonVersion != "2026.1207.54643" || info.DaemonBuildTime == nil ||
		!info.DaemonBuildTime.Equal(time.Date(2026, 12, 7, 5, 46, 43, 0, time.UTC)) || info.ConnectedAt.IsZero() {
		t.Errorf("info %+v", info)
	}
	if len(reg.All()) != 1 {
		t.Errorf("all: %+v", reg.All())
	}
	if _, ok := reg.Lookup(id + 1000); ok {
		t.Error("an unknown workspace has a daemon")
	}
}

// A daemon may be newer than this service: a frame it does not know is dropped, and the socket stays
// open (qits-5113).
func TestAFrameOfAnUnknownTypeLeavesTheSocketOpen(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Connect(t)
	d.Next(t) // ack
	d.SendRaw(t, `{"type":"ofALaterDaemon","agentId":"a-1","reason":"x"}`)
	d.Send(t, daemonproto.AgentPushRefused{AgentID: daemonproto.S("a-1")})
	eventually(t, "the next frame", func() bool { return rec.has(fmt.Sprintf("frame %d agentPushRefused", id)) })
	if rec.has(fmt.Sprintf("disconnected %d", id)) || !env.Deps.Daemons.Registry.Live(id) {
		t.Fatal("the unknown frame closed the socket")
	}
}

func TestRequestsRoundTripOverTheSocket(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Connect(t)
	d.Next(t) // ack
	reg := env.Deps.Daemons.Registry
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := reg.RunCommand(ctx, id, []string{"git", "status"}, nil, nil)
	if err != nil || res.ExitCode != 3 || res.Stdout != "hi\n" || res.Stderr != "warn\n" {
		t.Errorf("run: %+v %v", res, err)
	}
	if run := d.Next(t).(daemonproto.RunCommand); strings.Join(run.Argv, " ") != "git status" {
		t.Errorf("run frame %+v", run)
	}
	info, err := reg.Describe(ctx, id)
	if err != nil || daemonproto.V(info.Head) != "deadbeef" || !info.Dirty {
		t.Errorf("describe: %+v %v", info, err)
	}
	d.Next(t)
	view, err := reg.DescribeConfig(ctx, id)
	if err != nil || daemonproto.V(view.ConfigJSON) != "{}" {
		t.Errorf("config: %+v %v", view, err)
	}
	d.Next(t)
	if err := reg.PullFromOrigin(ctx, id, "main"); err != nil {
		t.Fatal(err)
	}
	if pull := d.Next(t).(daemonproto.PullBranch); daemonproto.V(pull.Branch) != "main" || pull.CorrelationID == nil {
		t.Errorf("pull %+v", pull)
	}
	// Without a daemon: requests fail, a pull does nothing.
	if _, err := reg.RunCommand(ctx, id+1000, nil, nil, nil); !errors.Is(err, daemonhost.ErrNotConnected) {
		t.Errorf("run without a daemon: %v", err)
	}
	if err := reg.PullFromOrigin(ctx, id+1000, "main"); err != nil {
		t.Errorf("pull without a daemon: %v", err)
	}
	if err := reg.Send(ctx, id+1000, daemonproto.Ack{}); !errors.Is(err, daemonhost.ErrNotConnected) {
		t.Errorf("send without a daemon: %v", err)
	}
}

func TestClosingTheSocketPrunesTheRegistry(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Connect(t)
	d.Next(t)
	d.Close()
	reg := env.Deps.Daemons.Registry
	eventually(t, "pruned", func() bool { return !reg.Live(id) })
	eventually(t, "disconnected", func() bool { return rec.has(fmt.Sprintf("disconnected %d", id)) })
}

// A request waiting on a daemon that goes fails at once rather than at its deadline.
func TestADisconnectFailsWhatWaits(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	errs := make(chan error, 1)
	go func() {
		_, err := env.Deps.Daemons.Client.Do(context.Background(), id, daemonhost.Request{Method: "GET", Path: "x"})
		errs <- err
	}()
	eventually(t, "a pending nonce", func() bool { return env.Deps.Daemons.Tunnels.Pending() == 1 })
	d.Close()
	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("answered")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still waiting")
	}
	if env.Deps.Daemons.Tunnels.Pending() != 0 {
		t.Error("the nonce stayed")
	}
}

// Frames the registry does not handle reach the listeners; an undecodable one is dropped and
// the socket stays.
func TestStrayAndUndecodableFrames(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Connect(t)
	d.Next(t)
	d.SendRaw(t, `{"type":"editorState"}`)
	d.SendRaw(t, `not json`)
	d.Send(t, daemonproto.GitStatus{WorkspaceID: daemonproto.S("x"), Clean: true})
	d.Send(t, daemonproto.Provisioned{WorkspaceID: daemonproto.S("x"), Head: daemonproto.S("abc")})
	eventually(t, "provisioned", func() bool { return rec.has(fmt.Sprintf("frame %d provisioned", id)) })
	if !rec.has(fmt.Sprintf("frame %d gitStatus", id)) || !env.Deps.Daemons.Registry.Live(id) {
		t.Errorf("events %v", rec.events)
	}
}

// A daemon that reconnects replaces its older connection, and the older one closing later does
// not unregister the new one.
func TestAReconnectReplacesTheConnection(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	bearer := env.Idp.Mint(t, "qits:system")
	old := daemon(env, id, bearer)
	old.Connect(t)
	old.Next(t)
	first, _ := env.Deps.Daemons.Registry.Lookup(id)
	fresh := daemon(env, id, bearer)
	fresh.Connect(t)
	fresh.Next(t)
	old.Close()
	time.Sleep(200 * time.Millisecond)
	info, ok := env.Deps.Daemons.Registry.Lookup(id)
	if !ok || !info.ConnectedAt.After(first.ConnectedAt) {
		t.Fatalf("the new connection is gone: %+v %v", info, ok)
	}
	if rec.has(fmt.Sprintf("disconnected %d", id)) {
		t.Error("the old connection's close was announced")
	}
}

// The control socket's callers (DaemonControlSocketMachineAuthTest, DaemonControlSocketAgent
// BindingTest): system any workspace, an agent only the one its token is bound to.
func TestControlSocketCallers(t *testing.T) {
	env := testkit.Start(t)
	bound := slot(t, env, "tok-workspace-a")
	other := slot(t, env, "tok-workspace-b")
	tokenless := slot(t, env, "")
	stranger := testkit.NewIdp(t)
	cases := []struct {
		name   string
		id     string
		bearer string
		want   int
	}{
		{"no bearer", fmt.Sprint(bound), "", http.StatusUnauthorized},
		{"another platform's bearer", fmt.Sprint(bound), stranger.Mint(t, "qits:system"), http.StatusUnauthorized},
		{"a ci run", fmt.Sprint(bound), env.Idp.Mint(t, "qits:ci-run"), http.StatusForbidden},
		{"the desk", fmt.Sprint(bound), env.Idp.Mint(t, "qits:desk"), http.StatusForbidden},
		{"an agent, its own workspace", fmt.Sprint(bound), env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"), 101},
		{"an agent, another workspace", fmt.Sprint(other), env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"), http.StatusForbidden},
		{"an agent, a workspace with no token", fmt.Sprint(tokenless), env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"), http.StatusForbidden},
		{"an agent, a client id", fmt.Sprint(bound), env.Idp.MintSubject(t, "qits-workspaces", "qits:agent"), http.StatusForbidden},
		{"an agent, no such workspace", "999999", env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"), http.StatusForbidden},
		{"an agent, a label", "ws-label", env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent"), http.StatusForbidden},
		{"system and agent, any workspace", fmt.Sprint(other), env.Idp.MintSubject(t, "tok-workspace-a", "qits:agent", "qits:system"), 101},
		{"system, a workspace with no token", fmt.Sprint(tokenless), env.Idp.Mint(t, "qits:system"), 101},
		{"system, the tunnel's prefix", "stream", env.Idp.Mint(t, "qits:system"), http.StatusNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &daemontest.Daemon{Base: env.URL, WorkspaceID: c.id, Bearer: c.bearer}
			if got := d.Connect(t); got != c.want {
				t.Errorf("%d, want %d", got, c.want)
			}
		})
	}
	// A label opened by system is not a workspace: open, unregistered.
	d := &daemontest.Daemon{Base: env.URL, WorkspaceID: "ws-label", Bearer: env.Idp.Mint(t, "qits:system")}
	if d.Connect(t) != 101 {
		t.Fatal("refused")
	}
	time.Sleep(100 * time.Millisecond)
	for _, info := range env.Deps.Daemons.Registry.All() {
		if info.Label == "ws-ws-label" {
			t.Error("a label was registered")
		}
	}
}

// api serves what the fake daemon's API answers: the request it got, echoed.
func api() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s host=%s auth=%s body=%s", r.Method, r.URL.RequestURI(), r.Host,
			r.Header.Get("Authorization"), body)
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		for i := 0; ; i++ {
			if _, err := fmt.Fprintf(w, "line %d\n", i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	})
	return mux
}

// A call into a daemon traverses its tunnel, under the daemon's own address, with the
// service's bearer and the pinned authority.
func TestTheClientTraversesTheTunnel(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.API = api()
	d.Connect(t)
	d.Next(t)
	client := env.Deps.Daemons.Client
	if !client.Reachable(id) {
		t.Fatal("not reachable")
	}
	agent := uuid.MustParse("0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b")
	ans, err := client.Do(context.Background(), id, daemonhost.Request{Method: "POST",
		Path: daemonhost.AgentPath(agent, daemonhost.VerbTurn), Body: map[string]string{"text": "go"}})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`POST /workspaces/container/%d/agent-worktrees/%s/turn host=localhost:13338 auth=Bearer qits-workspace-daemon body={"text":"go"}`, id, agent)
	if ans.Status != 200 || string(ans.Body) != want {
		t.Errorf("%d %s\nwant %s", ans.Status, ans.Body, want)
	}
	ans, err = client.Do(context.Background(), id, daemonhost.Request{Method: "DELETE",
		Path: daemonhost.AgentPath(agent, ""), Query: map[string][]string{"force": {"true"}}})
	want = fmt.Sprintf(`DELETE /workspaces/container/%d/agent-worktrees/%s?force=true host=localhost:13338 auth=Bearer qits-workspace-daemon body=`, id, agent)
	if err != nil || string(ans.Body) != want {
		t.Fatalf("%v %s", err, ans.Body)
	}
	if d.Streams() < 1 {
		t.Error("no stream")
	}
	if daemonhost.OutcomeOf(ans, nil) != daemonhost.OutcomeOK {
		t.Error("outcome")
	}
}

// What the client refuses to send: a path that is not plain segments.
func TestTheClientSendsOnlyPlainPaths(t *testing.T) {
	env := testkit.Start(t)
	for _, p := range []string{"", "/x", "x/../y", "x/./y", "x?y=1", "x//y", "../x", "x%2F..", ".hidden", "x\\y", "x#y"} {
		if _, err := env.Deps.Daemons.Client.Do(context.Background(), 1, daemonhost.Request{Method: "GET", Path: p}); err == nil ||
			errors.Is(err, daemonhost.ErrNoTunnel) {
			t.Errorf("%q: %v", p, err)
		}
	}
}

func TestOutcomes(t *testing.T) {
	for status, want := range map[int]daemonhost.Outcome{200: "OK", 204: "OK",
		409: "REFUSED", 400: "REFUSED", 500: "UNREACHABLE", 503: "UNREACHABLE"} {
		if got := daemonhost.OutcomeOf(&daemonhost.Answer{Status: status}, nil); got != want {
			t.Errorf("%d: %s", status, got)
		}
	}
	if daemonhost.OutcomeOf(nil, errors.New("x")) != daemonhost.OutcomeUnreachable {
		t.Error("no answer")
	}
}

// Only the daemon's own words for an agent it does not hold are UNKNOWN_AGENT; any other 404 (a wrong
// path, a proxy, another version) is a failure, tried again (qits-4382).
func TestOnlyA404ThatNamesTheAgentIsAnUnknownAgent(t *testing.T) {
	for body, want := range map[string]daemonhost.Outcome{
		`{"message":"No such agent"}`: "UNKNOWN_AGENT",
		`{"message":"Agent 0190f0a0-0000-7000-8000-000000000001 is not started in this workspace; POST agent-worktrees starts it"}`: "UNKNOWN_AGENT",
		`{"code":"NO_SUCH_AGENT","message":"reworded"}`:        "UNKNOWN_AGENT",
		`{"code":"AGENT_NOT_STARTED","message":"reworded"}`:    "UNKNOWN_AGENT",
		`{"code":"NO_SUCH_SESSION","message":"No such agent"}`: "UNREACHABLE",
		`{"code":7,"message":"No such agent"}`:                 "UNREACHABLE",
		`{"message":"No such endpoint"}`:                       "UNREACHABLE",
		`{"message":"No such command: c-1"}`:                   "UNREACHABLE",
		`{"error":"no such agent route"}`:                      "UNREACHABLE",
		`{"message":["No such agent"]}`:                        "UNREACHABLE",
		"404 page not found\n":                                 "UNREACHABLE",
		`<html><body>No such agent</body></html>`:              "UNREACHABLE",
		"": "UNREACHABLE",
	} {
		if got := daemonhost.OutcomeOf(&daemonhost.Answer{Status: 404, Body: []byte(body)}, nil); got != want {
			t.Errorf("%s: %s, want %s", body, got, want)
		}
	}
	if daemonhost.UnknownAgent(&daemonhost.Answer{Status: 409, Body: []byte(`{"message":"No such agent"}`)}) || daemonhost.UnknownAgent(nil) {
		t.Error("only a 404 is an unknown agent")
	}
}

// An agent is gone when the daemon holds nothing of it: NO_SUCH_AGENT, or, from a daemon that sends no
// code, one of its two sentences. AGENT_NOT_STARTED never says so: its worktrees may hold unsaved work
// (qits-4385).
func TestAnAgentThatIsOnlyNotStartedIsNotGone(t *testing.T) {
	const notStarted = `"message":"Agent 0190f0a0-0000-7000-8000-000000000001 is not started in this workspace; POST agent-worktrees starts it"`
	for body, want := range map[string]bool{
		`{"code":"NO_SUCH_AGENT",` + notStarted + `}`:     true,
		`{"code":"NO_SUCH_AGENT","message":"reworded"}`:   true,
		`{"message":"No such agent"}`:                     true,
		`{` + notStarted + `}`:                            true,
		`{"code":null,` + notStarted + `}`:                true,
		`{"code":"AGENT_NOT_STARTED",` + notStarted + `}`: false,
		`{"code":"AGENT_NOT_STARTED"}`:                    false,
		`{"code":"OTHER","message":"No such agent"}`:      false,
		`{"message":"No such endpoint"}`:                  false,
		"404 page not found\n":                            false,
	} {
		if got := daemonhost.AgentGone(&daemonhost.Answer{Status: 404, Body: []byte(body)}); got != want {
			t.Errorf("%s: gone %v, want %v", body, got, want)
		}
	}
	if daemonhost.AgentGone(&daemonhost.Answer{Status: 409, Body: []byte(`{"code":"NO_SUCH_AGENT"}`)}) || daemonhost.AgentGone(nil) {
		t.Error("only a 404 is an agent that is gone")
	}
}

// A daemon below the tunnel capability is never asked for a stream.
func TestAnOldDaemonIsNeverAskedForAStream(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.Capability = daemonproto.TunnelCapabilityVersion - 1
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	_, err := env.Deps.Daemons.Client.Do(context.Background(), id, daemonhost.Request{Method: "GET", Path: "x"})
	if !errors.Is(err, daemonhost.ErrNoTunnel) || env.Deps.Daemons.Client.Reachable(id) {
		t.Fatalf("%v", err)
	}
	d.Send(t, daemonproto.Heartbeat{})
	time.Sleep(100 * time.Millisecond)
	if env.Deps.Daemons.Tunnels.Pending() != 0 {
		t.Error("a stream was asked for")
	}
}

// openStream captures the OpenStream a call sends to a daemon that does not dial back.
func openStream(t *testing.T, env *testkit.Env, id int64, d *daemontest.Daemon) (string, chan error) {
	t.Helper()
	errs := make(chan error, 1)
	go func() {
		_, err := env.Deps.Daemons.Client.Do(context.Background(), id, daemonhost.Request{Method: "GET", Path: "x"})
		errs <- err
	}()
	for {
		if o, ok := d.Next(t).(daemonproto.OpenStream); ok {
			return daemonproto.V(o.Path), errs
		}
	}
}

func dialStream(t *testing.T, env *testkit.Env, path, bearer string) int {
	t.Helper()
	h := http.Header{}
	if bearer != "" {
		h.Set("Authorization", "Bearer "+bearer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(env.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		if res == nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	t.Cleanup(func() { ws.CloseNow() })
	return 101
}

func TestANonceIsSingleUseAndNamesNothingElse(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	path, _ := openStream(t, env, id, d)
	if !strings.HasPrefix(path, daemonhost.StreamPathPrefix) || len(path)-len(daemonhost.StreamPathPrefix) != 43 {
		t.Errorf("path %q", path)
	}
	if got := dialStream(t, env, path, ""); got != 101 {
		t.Errorf("first claim: %d", got)
	}
	if got := dialStream(t, env, path, ""); got != http.StatusNotFound {
		t.Errorf("second claim: %d", got)
	}
	if got := dialStream(t, env, daemonhost.StreamPathPrefix+"unknown", ""); got != http.StatusNotFound {
		t.Errorf("unknown nonce: %d", got)
	}
	if got := dialStream(t, env, daemonhost.StreamPathPrefix, ""); got != http.StatusNotFound {
		t.Errorf("no nonce: %d", got)
	}
}

func TestADaemonThatNeverDialsBackExpires(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Daemons.Tunnels.NonceTTL = 200 * time.Millisecond
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	path, errs := openStream(t, env, id, d)
	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("answered")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("hangs")
	}
	if got := dialStream(t, env, path, ""); got != http.StatusNotFound {
		t.Errorf("a late dial-back: %d", got)
	}
}

// A stream already open survives its daemon's control socket closing.
func TestALiveStreamSurvivesAReconnect(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.API = api()
	d.Connect(t)
	d.Next(t)
	transport, err := env.Deps.Daemons.Tunnels.Transport(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://"+daemonhost.DaemonAPIAuthority+"/stream", nil)
	res, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	buf := make([]byte, 7)
	if _, err := io.ReadFull(res.Body, buf); err != nil || string(buf) != "line 0\n" {
		t.Fatalf("%q %v", buf, err)
	}
	d.Close()
	eventually(t, "gone", func() bool { return !env.Deps.Daemons.Registry.Live(id) })
	if _, err := io.ReadFull(res.Body, make([]byte, 70)); err != nil {
		t.Fatalf("the stream ended with the socket: %v", err)
	}
}

// A workspace holding a token: its dial-back needs that token's bearer (DaemonStreamRouteRunner
// Test). One holding none dials back on the nonce alone.
func TestATokenRowsDialBackNeedsItsBearer(t *testing.T) {
	env := testkit.Start(t)
	env.Deps.Daemons.Tunnels.NonceTTL = 2 * time.Second
	id := slot(t, env, "tok-workspace-r")
	cases := []struct {
		name   string
		bearer string
		want   int
	}{
		{"no bearer", "", http.StatusNotFound},
		{"another subject", env.Idp.MintSubject(t, "tok-workspace-x", "qits:agent"), http.StatusNotFound},
		{"an invalid bearer", "not-a-jwt", http.StatusUnauthorized},
		{"its token's subject", env.Idp.MintSubject(t, "tok-workspace-r", "qits:agent"), 101},
	}
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	d.NoDialBack = true
	d.Connect(t)
	d.Next(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, errs := openStream(t, env, id, d)
			if got := dialStream(t, env, path, c.bearer); got != c.want {
				t.Errorf("%d, want %d", got, c.want)
			}
			if c.want == http.StatusNotFound {
				if err := <-errs; err == nil {
					t.Error("the refused stream was answered")
				}
			}
		})
	}
}

// The Java fixtures over a real socket: every daemon frame Java encodes reaches the listeners
// as its type, and what the service answers is the bytes Java sends.
func TestJavaFramesOverTheSocket(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	id := slot(t, env, "")
	h := http.Header{}
	h.Set("Authorization", "Bearer "+env.Idp.Mint(t, "qits:system"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, fmt.Sprintf("ws%s/workspaces/daemon/%d", strings.TrimPrefix(env.URL, "http"), id),
		&websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	fixture := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("..", "daemonproto", "testdata", "encode", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	readRaw := func() []byte {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if err := ws.Write(ctx, websocket.MessageText, fixture("hello")); err != nil {
		t.Fatal(err)
	}
	if got := readRaw(); string(got) != string(fixture("ack")) {
		t.Errorf("ack %s", got)
	}
	sent := map[string]string{}
	for _, name := range []string{"heartbeat", "clientLog", "commandChunk-stderr", "commandExit", "workspaceInfo",
		"provisioned", "provisionFailed", "configView", "gitStatus", "agentActivity-full",
		"agentBranchPushed", "agentHarnessExit", "transcriptChunk", "transcriptChunk-sidechain"} {
		m, err := daemonproto.Decode(fixture(name))
		if err != nil {
			t.Fatal(err)
		}
		sent[m.Type()] = name
		if err := ws.Write(ctx, websocket.MessageText, fixture(name)); err != nil {
			t.Fatal(err)
		}
	}
	for typ, name := range sent {
		eventually(t, name, func() bool { return rec.has(fmt.Sprintf("frame %d %s", id, typ)) })
	}
	// The service's OpenStream has Java's shape: type, nonce, path, and no target for the API.
	go func() {
		_, _ = env.Deps.Daemons.Client.Do(context.Background(), id, daemonhost.Request{Method: "GET", Path: "x"})
	}()
	open := readRaw()
	m, err := daemonproto.Decode(open)
	o, ok := m.(daemonproto.OpenStream)
	if err != nil || !ok {
		t.Fatalf("%s %v", open, err)
	}
	want := fmt.Sprintf(`{"type":"openStream","nonce":"%s","path":"/workspaces/daemon/stream/%s"}`, *o.Nonce, *o.Nonce)
	if string(open) != want {
		t.Errorf("\n got %s\nwant %s", open, want)
	}
}

// A control socket closes when its bearer expires, as Quarkus closes it; a commissioned token's
// subject (tok-…) keeps it open past that, as DaemonSocketBearerLifetime does in Java.
func TestASocketClosesWhenItsBearerExpires(t *testing.T) {
	env := testkit.Start(t)
	rec := &recorder{}
	env.Deps.Daemons.Registry.Listen(rec)
	reg := env.Deps.Daemons.Registry
	exp := time.Now().Add(2 * time.Second).Unix()
	service, target := slot(t, env, ""), slot(t, env, "")
	daemon(env, service, env.Idp.MintWith(t, map[string]any{"exp": exp, "sub": "a-service"}, "qits:system")).Connect(t)
	daemon(env, target, env.Idp.MintWith(t, map[string]any{"exp": exp, "sub": "tok-workspace-1"}, "qits:system")).Connect(t)
	eventually(t, "both connected", func() bool { return reg.Live(service) && reg.Live(target) })
	eventually(t, "the expired socket closed", func() bool { return rec.has(fmt.Sprintf("disconnected %d", service)) })
	if time.Now().Unix() < exp {
		t.Fatal("closed before the bearer expired")
	}
	time.Sleep(200 * time.Millisecond)
	if !reg.Live(target) {
		t.Fatal("a commissioned token's socket closed at its bearer's expiry")
	}
}

// edgeHeaders are what a TARGET daemon's handshake carries when it reaches the service: Vert.x
// sends Origin https://<the host it dialled>, and the edge forwards it, with Host set to the
// upstream's own address and the public name in X-Forwarded-Host (EdgeWebSocketUpgrade).
func edgeHeaders() http.Header {
	h := http.Header{}
	h.Set("Origin", "https://workspaces.qits.example.test")
	h.Set("X-Forwarded-Host", "workspaces.qits.example.test")
	h.Set("X-Forwarded-Proto", "https")
	h.Set("X-Forwarded-For", "10.0.0.7")
	return h
}

// A daemon behind the edge opens its control socket and serves its tunnel (qits-3342: the first
// Go workspace was refused 403 on every dial, because the upgrade checked Origin against Host).
// Java checks no Origin on either socket.
func TestADaemonBehindTheEdgeConnects(t *testing.T) {
	env := testkit.Start(t)
	id := slot(t, env, "tok-workspace-1000000-e")
	d := daemon(env, id, env.Idp.MintSubject(t, "tok-workspace-1000000-e", "qits:agent"))
	d.Header = edgeHeaders()
	d.API = api()
	if got := d.Connect(t); got != http.StatusSwitchingProtocols {
		t.Fatalf("control socket: %d, want 101", got)
	}
	if _, ok := d.Next(t).(daemonproto.Ack); !ok {
		t.Fatal("no ack")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ans, err := env.Deps.Daemons.Client.Do(ctx, id, daemonhost.Request{Method: "GET", Path: "x"})
	if err != nil || ans.Status != http.StatusOK {
		t.Fatalf("through the tunnel: %+v %v", ans, err)
	}
}

// An answer of exactly the limit is read whole; one byte more, or one that breaks off, is an
// Unread error that names what happened, never a cut answer (qits-4372).
func TestAnAnswerIsReadWholeOrNotAtAll(t *testing.T) {
	const limit = 16 << 20
	env := testkit.Start(t)
	id := slot(t, env, "")
	d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
	at := bytes.Repeat([]byte("x"), limit)
	mux := http.NewServeMux()
	serve := func(name string, status int, parts ...[]byte) {
		mux.HandleFunc(daemonhost.ContainerBase(id)+name, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			for _, p := range parts {
				_, _ = w.Write(p)
			}
		})
	}
	serve("at", 200, at)
	serve("over", 200, at, []byte("\n"))
	serve("refused", 409, at, []byte("\n"))
	mux.HandleFunc(daemonhost.ContainerBase(id)+"broken", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"clean":true}`))
	})
	d.API = mux
	d.Connect(t)
	d.Next(t)
	client := env.Deps.Daemons.Client
	get := func(path string) (*daemonhost.Answer, error) {
		return client.Do(context.Background(), id, daemonhost.Request{Method: "GET", Path: path})
	}
	if a, err := get("at"); err != nil || a.Status != 200 || !bytes.Equal(a.Body, at) {
		t.Fatalf("at the limit: %v", err)
	}
	for _, c := range []struct {
		path   string
		status int
		// says is how the text begins. What follows for "broken" is the transport's and differs by
		// the layer that notices first: the HTTP body or the tunnel under it (qits-4729).
		says    string
		outcome daemonhost.Outcome
	}{
		{"over", 200, "the daemon's answer 200 to GET over could not be read: it is over the limit of 16777216 bytes", daemonhost.OutcomeOK},
		{"refused", 409, "the daemon's answer 409 to GET refused could not be read: it is over the limit of 16777216 bytes", daemonhost.OutcomeUnreachable},
		{"broken", 200, "the daemon's answer 200 to GET broken could not be read: ", daemonhost.OutcomeOK},
	} {
		a, err := get(c.path)
		var unread *daemonhost.Unread
		if a != nil || !errors.As(err, &unread) || unread.Status != c.status || !strings.HasPrefix(err.Error(), c.says) {
			t.Errorf("%s: %v", c.path, err)
		}
		if got := daemonhost.OutcomeOf(a, err); got != c.outcome {
			t.Errorf("%s: outcome %s", c.path, got)
		}
	}
	if a, err := get("at"); err != nil || len(a.Body) != limit {
		t.Fatalf("the call after them: %v", err)
	}
}

// A daemon dials back once per connection, so a broken answer ends its own stream and nothing
// else: a call in flight beside it is answered, the next call gets a new stream, and the daemon
// stays connected (qits-4729). Both ways the stream can end are forced here: with a close frame the
// HTTP body notices the missing bytes, without one the tunnel under it fails first.
func TestABrokenAnswerEndsOnlyItsOwnStream(t *testing.T) {
	type result struct {
		answer *daemonhost.Answer
		err    error
	}
	for name, end := range map[string]func(*websocket.Conn) error{
		"with a close frame":    func(ws *websocket.Conn) error { return ws.Close(websocket.StatusNormalClosure, "") },
		"without a close frame": (*websocket.Conn).CloseNow,
	} {
		t.Run(name, func(t *testing.T) {
			env := testkit.Start(t)
			id := slot(t, env, "")
			d := daemon(env, id, env.Idp.Mint(t, "qits:system"))
			d.NoDialBack = true // the test dials back itself, to hold each stream
			d.Connect(t)
			d.Next(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			before, _ := env.Deps.Daemons.Registry.Lookup(id)
			// call sends a request and returns the new stream it arrived on.
			call := func(path string) (*websocket.Conn, chan result) {
				t.Helper()
				done := make(chan result, 1)
				go func() {
					a, err := env.Deps.Daemons.Client.Do(ctx, id, daemonhost.Request{Method: "GET", Path: path})
					done <- result{a, err}
				}()
				open, ok := d.Next(t).(daemonproto.OpenStream)
				if !ok {
					t.Fatalf("%s: no stream asked for", path)
				}
				ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(env.URL, "http")+daemonproto.V(open.Path), nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ws.CloseNow() })
				if _, request, err := ws.Read(ctx); err != nil || !strings.Contains(string(request), "/"+path+" HTTP/1.1") {
					t.Fatalf("%s: %q %v", path, request, err)
				}
				return ws, done
			}
			write := func(ws *websocket.Conn, length int) {
				t.Helper()
				if err := ws.Write(ctx, websocket.MessageBinary,
					fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n{\"clean\":true}", length)); err != nil {
					t.Fatal(err)
				}
			}
			whole := func(path string, done chan result) {
				t.Helper()
				if r := <-done; r.err != nil || r.answer.Status != 200 || string(r.answer.Body) != `{"clean":true}` {
					t.Errorf("%s: %+v %v", path, r.answer, r.err)
				}
			}

			beside, besideDone := call("beside")
			broken, brokenDone := call("broken")
			write(broken, 100)
			if err := end(broken); err != nil {
				t.Fatal(err)
			}
			r := <-brokenDone
			var unread *daemonhost.Unread
			if r.answer != nil || !errors.As(r.err, &unread) || unread.Status != 200 ||
				!strings.HasPrefix(r.err.Error(), "the daemon's answer 200 to GET broken could not be read: ") {
				t.Errorf("broken: %+v %v", r.answer, r.err)
			}
			if got := daemonhost.OutcomeOf(r.answer, r.err); got != daemonhost.OutcomeOK {
				t.Errorf("broken: outcome %s", got)
			}
			t.Log(r.err)

			after, afterDone := call("after") // while "beside" still holds its stream
			write(after, 14)
			whole("after", afterDone)
			write(beside, 14)
			whole("beside", besideDone)
			if now, ok := env.Deps.Daemons.Registry.Lookup(id); !ok || !now.ConnectedAt.Equal(before.ConnectedAt) {
				t.Errorf("the daemon did not stay connected: %v, was %v", now.ConnectedAt, before.ConnectedAt)
			}
		})
	}
}
