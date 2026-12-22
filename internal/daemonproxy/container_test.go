package daemonproxy_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The daemon gets the path and query verbatim, the service's bearer in place of the caller's,
// and the pinned authority (ContainerProxyRouteTest).
func TestContainerForwardsVerbatimWithTheServicesBearer(t *testing.T) {
	f := start(t)
	id := f.slot("")
	f.connect(id)
	path := fmt.Sprintf("/workspaces/container/%d/files/a%%20b/c?depth=2&x=%%2F", id)
	a := f.do("POST", path, f.system(), `{"x":1}`)
	if a.status != 200 || a.echo["uri"] != path[len(""):] || a.echo["method"] != "POST" ||
		a.echo["auth"] != "Bearer qits-workspace-daemon" || a.echo["host"] != "localhost:13338" ||
		a.echo["body"] != `{"x":1}` {
		t.Errorf("%d %s", a.status, a.body)
	}
}

func TestContainerUpgradeRidesAlong(t *testing.T) {
	f := start(t)
	id := f.slot("")
	f.connect(id)
	path := fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1?cols=80", id)
	ws, status, body := f.dial(path, f.system())
	if ws == nil {
		t.Fatalf("%d %s", status, body)
	}
	if got := read(t, ws); got != path {
		t.Errorf("daemon saw %q", got)
	}
	ctx := context.Background()
	if err := ws.Write(ctx, websocket.MessageText, []byte("ls\n")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, ws); got != "ls\n" {
		t.Errorf("echo %q", got)
	}
	// The daemon's close code arrives intact: the pipe carries frames, it does not re-frame them.
	if err := ws.Write(ctx, websocket.MessageText, []byte("bye")); err != nil {
		t.Fatal(err)
	}
	_, _, err := ws.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Errorf("close: %v", err)
	}
}

// A browser offers its bearer as a subprotocol and drops a connection that selects none.
func TestContainerSelectsTheBearerProtocolABrowserOffers(t *testing.T) {
	f := start(t)
	id := f.slot("")
	f.connect(id)
	url := "ws" + strings.TrimPrefix(f.env.URL, "http") + fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", id)
	// The gate before this has moved the bearer to Authorization and left the marker.
	h := http.Header{"Authorization": {"Bearer " + f.system()}}
	for _, c := range []struct {
		offers []string
		want   string
	}{{[]string{"qits.bearer"}, "qits.bearer"}, {nil, ""}} {
		ws, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: h.Clone(), Subprotocols: c.offers})
		if err != nil {
			t.Fatal(err)
		}
		if got := ws.Subprotocol(); got != c.want {
			t.Errorf("selected %q, not %q", got, c.want)
		}
		ws.CloseNow()
	}
}

// A refused handshake reaches the caller with the daemon's own status and body.
func TestContainerPassesARefusedHandshakeOn(t *testing.T) {
	f := start(t)
	id := f.slot("")
	f.connect(id)
	_, status, body := f.dial(fmt.Sprintf("/workspaces/container/%d/terminal/commands/gone", id), f.system())
	if status != http.StatusNotFound || body != `{"message":"No such command"}` {
		t.Errorf("%d %s", status, body)
	}
}

// A caller that stops reading stops the daemon, rather than filling this process's heap.
func TestContainerAParkedReaderStopsTheDaemon(t *testing.T) {
	f := start(t)
	id := f.slot("")
	f.connect(id)
	ws, status, _ := f.dial(fmt.Sprintf("/workspaces/container/%d/terminal/commands/flood", id), f.system())
	if ws == nil {
		t.Fatal(status)
	}
	// Wait until the daemon has written data and then gone quiet for 500 ms (the loopback and
	// tunnel buffers can take >1.5 s to fill on a loaded CI runner).
	deadline := time.Now().Add(10 * time.Second)
	var first int64
	stalled := false
	for time.Now().Before(deadline) {
		first = f.pumped.Load()
		if first > 64<<20 {
			break
		}
		time.Sleep(500 * time.Millisecond)
		if first > 0 && f.pumped.Load() == first {
			stalled = true
			break
		}
	}
	if !stalled {
		t.Errorf("the daemon still writes: %d bytes in 0.5 s (total %d)", f.pumped.Load()-first, f.pumped.Load())
	}
	if first == 0 {
		t.Error("the daemon wrote nothing")
	}
	if first > 64<<20 {
		t.Errorf("%d bytes buffered for a caller that reads nothing", first)
	}
}

// Unknown, resolved and non-numeric ids are one 404; a workspace with no daemon is 503.
func TestContainerAbsences(t *testing.T) {
	f := start(t)
	resolved := f.slot("")
	f.exec(`update workspace set status = 'ABANDONED' where id = $1`, resolved)
	idle := f.slot("")
	for _, path := range []string{"/workspaces/container/999999/files",
		fmt.Sprintf("/workspaces/container/%d/files", resolved), "/workspaces/container/ws-1/files",
		"/workspaces/container/", "/workspaces/container/%2F/files"} {
		if a := f.do("GET", path, f.system(), ""); a.status != 404 || a.message() != "No workspace here." {
			t.Errorf("%s: %d %s", path, a.status, a.body)
		}
	}
	a := f.do("GET", fmt.Sprintf("/workspaces/container/%d/files", idle), f.system(), "")
	if a.status != 503 || a.message() != "workspace daemon not connected" {
		t.Errorf("no daemon: %d %s", a.status, a.body)
	}
}

// Who reaches which workspace (ContainerProxyAuthorizationTest).
func TestContainerCallers(t *testing.T) {
	f := start(t)
	mine := f.slot("tok-workspace-mine")
	other := f.slot("tok-workspace-other")
	f.connect(mine)
	f.connect(other)
	f.agent(mine, "RUNNING", "c-1", "tok-agent-mine")
	removed := f.agent(mine, "STOPPED", "", "tok-agent-removed")
	f.exec(`update agent_worktree set state = 'REMOVED' where id = $1`, removed)
	idp := f.env.Idp
	agent := func(sub string) string { return idp.MintSubject(t, sub, "qits:agent") }
	cases := []struct {
		name   string
		ws     int64
		bearer string
		want   int
	}{
		{"anonymous", mine, "", 401},
		{"the row's own token", mine, agent("tok-workspace-mine"), 200},
		{"a live agent's token", mine, agent("tok-agent-mine"), 200},
		{"a removed agent's token", mine, agent("tok-agent-removed"), 403},
		{"an agent's token, another workspace", other, agent("tok-agent-mine"), 403},
		{"another row's token", other, agent("tok-workspace-mine"), 403},
		{"an agent, no such workspace", 999999, agent("tok-workspace-mine"), 404},
		{"a ci run", mine, idp.Mint(t, "qits:ci-run"), 403},
		{"the desk", mine, idp.MintSubject(t, "tok-workspace-mine", "qits:desk", "qits:agent"), 200},
		{"the desk, not bound", mine, idp.MintSubject(t, "desk", "qits:desk", "qits:agent"), 403},
		{"the desk alone", mine, idp.Mint(t, "qits:desk"), 403},
		{"system", other, idp.Mint(t, "qits:system"), 200},
		{"admin", other, idp.Mint(t, "qits:admin"), 200},
		{"admin-agent beside agent", other, idp.MintSubject(t, "tok-x", "qits:admin-agent", "qits:agent"), 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := f.do("GET", fmt.Sprintf("/workspaces/container/%d/files", c.ws), c.bearer, "")
			if a.status != c.want {
				t.Errorf("%d %s, want %d", a.status, a.body, c.want)
			}
			if c.want == 403 && c.bearer != "" && a.status == 403 && a.message() != "Not permitted to reach this workspace." &&
				a.body != "the token's roles do not allow this\n" {
				t.Errorf("body %s", a.body)
			}
		})
	}
	// Upgrades are judged the same, before any 101.
	if _, status, _ := f.dial(fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", other),
		agent("tok-workspace-mine")); status != 403 {
		t.Errorf("an agent's upgrade to another workspace: %d", status)
	}
	if _, status, _ := f.dial(fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", mine), ""); status != 401 {
		t.Errorf("an anonymous upgrade: %d", status)
	}
	if ws, status, _ := f.dial(fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", mine),
		agent("tok-workspace-mine")); ws == nil {
		t.Errorf("an agent's upgrade to its own workspace: %d", status)
	}
}
