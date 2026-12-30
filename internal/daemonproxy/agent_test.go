package daemonproxy_test

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// Where each sub-path of a running agent goes (AgentProxyRouteTest).
func TestAgentRoutesMapOntoTheDaemon(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	f.connect(ws)
	agent := f.agent(ws, "RUNNING", "c-1", "")
	base := fmt.Sprintf("/workspaces/container/%d/", ws)
	at := func(sub string) string { return fmt.Sprintf("/workspaces/agent/%s/%s", agent, sub) }
	for sub, want := range map[string]string{
		"log?tail=50&follow=true":   base + "commands/c-1/log?tail=50&follow=true",
		"files":                     base + "agent-worktrees/" + agent.String() + "/files",
		"files/src/a%20b.go?raw=1":  base + "agent-worktrees/" + agent.String() + "/files/src/a%20b.go?raw=1",
		"detection":                 base + "agent-worktrees/" + agent.String() + "/detection",
		"component-map":             base + "agent-worktrees/" + agent.String() + "/component-map",
		"prompt-refinements?mode=x": base + "prompt-refinements?mode=x",
	} {
		a := f.do("GET", at(sub), f.system(), "")
		if a.status != 200 || a.echo["uri"] != want || a.echo["auth"] != "Bearer qits-workspace-daemon" {
			t.Errorf("%s: %d %s, want %s", sub, a.status, a.body, want)
		}
	}
	for sub, want := range map[string]string{
		"terminal?cols=80": base + "terminal/commands/c-1?cols=80",
		"chat":             base + "chat/commands/c-1",
		"audio":            base + "audio/agent-worktrees/" + agent.String(),
	} {
		conn, status, body := f.dial(at(sub), f.system())
		if conn == nil {
			t.Fatalf("%s: %d %s", sub, status, body)
		}
		if got := read(t, conn); got != want {
			t.Errorf("%s: daemon saw %s, want %s", sub, got, want)
		}
	}
}

func TestAgentRoutesFollowTheAgentsState(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	moved := f.slot("")
	f.connect(ws)
	f.connect(moved)
	stopped := f.agent(ws, "STOPPED", "c-9", "")
	parked := f.agent(ws, "STOPPED", "c-8", "")
	queued := f.agent(0, "QUEUED", "", "")
	noCommand := f.agent(ws, "RUNNING", "", "")
	relocated := f.agent(moved, "RUNNING", "c-7", "")
	at := func(a uuid.UUID, sub string) string { return fmt.Sprintf("/workspaces/agent/%s/%s", a, sub) }

	// A stopped agent's last log is still read.
	for _, a := range []uuid.UUID{stopped, parked} {
		if r := f.do("GET", at(a, "log"), f.system(), ""); r.status != 200 {
			t.Errorf("log of %s: %d %s", a, r.status, r.body)
		}
	}
	// A prompt refinement is the container's, whatever the run state.
	if r := f.do("POST", at(parked, "prompt-refinements"), f.system(), "{}"); r.status != 200 ||
		r.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/prompt-refinements", ws) {
		t.Errorf("refinement: %d %s", r.status, r.body)
	}
	// The sockets need a running session, and the refusal names the run state.
	for _, sub := range []string{"terminal", "audio"} {
		if _, status, body := f.dial(at(parked, sub), f.system()); status != 409 ||
			body != `{"message":"The agent has no running session (runState STOPPED)"}`+"\n" {
			t.Errorf("%s of a stopped agent: %d %s", sub, status, body)
		}
	}
	for _, sub := range []string{"chat", "audio"} {
		if _, status, _ := f.dial(at(noCommand, sub), f.system()); status != 409 {
			t.Errorf("%s with no command: %d", sub, status)
		}
	}
	if r := f.do("GET", at(noCommand, "log"), f.system(), ""); r.status != 409 {
		t.Errorf("log with no command: %d", r.status)
	}
	// A queued agent waits for a workspace.
	for _, sub := range []string{"log", "files"} {
		if r := f.do("GET", at(queued, sub), f.system(), ""); r.status != 409 ||
			r.message() != "The agent is waiting for a workspace" {
			t.Errorf("%s of a queued agent: %d %s", sub, r.status, r.body)
		}
	}
	for _, sub := range []string{"terminal", "audio"} {
		if _, status, _ := f.dial(at(queued, sub), f.system()); status != 409 {
			t.Errorf("%s of a queued agent: %d", sub, status)
		}
	}
	// An agent moved to another workspace is reached there.
	if r := f.do("GET", at(relocated, "files"), f.system(), ""); r.status != 200 ||
		r.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/files", moved, relocated) {
		t.Errorf("moved: %d %s", r.status, r.body)
	}
}

func TestAgentRoutesRefuseWhatIsNoRoute(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	f.connect(ws)
	agent := f.agent(ws, "RUNNING", "c-1", "")
	removed := f.agent(ws, "STOPPED", "", "")
	f.exec(`update agent_worktree set state = 'REMOVED' where id = $1`, removed)
	at := func(sub string) string { return fmt.Sprintf("/workspaces/agent/%s/%s", agent, sub) }
	for _, sub := range []string{"", "terminal", "chat", "audio", "commands", "files/", "files/a/../../x",
		"files/%2e%2e/x", "files/a%2F..%2F..%2Fx", "files/a%5C..", "logs"} {
		if r := f.do("GET", at(sub), f.system(), ""); r.status != 404 || r.message() != "No such agent route" {
			t.Errorf("%q: %d %s", sub, r.status, r.body)
		}
	}
	for _, sub := range []string{"log", "files"} {
		if _, status, _ := f.dial(at(sub), f.system()); status != 404 {
			t.Errorf("upgrade %q: %d", sub, status)
		}
	}
	for _, path := range []string{"/workspaces/agent/not-a-uuid/files",
		"/workspaces/agent/" + uuid.NewString() + "/files", "/workspaces/agent/" + removed.String() + "/files",
		"/workspaces/agent/"} {
		if r := f.do("GET", path, f.system(), ""); r.status != 404 || r.message() != "No agent here." {
			t.Errorf("%s: %d %s", path, r.status, r.body)
		}
	}
}

// Who reaches which agent (AgentProxyAuthorizationTest).
func TestAgentCallers(t *testing.T) {
	f := start(t)
	ws := f.slot("tok-workspace-w")
	f.connect(ws)
	mine := f.agent(ws, "RUNNING", "c-1", "tok-agent-mine")
	other := f.agent(ws, "RUNNING", "c-2", "tok-agent-other")
	idp := f.env.Idp
	agent := func(sub string) string { return idp.MintSubject(t, sub, "qits:agent") }
	desk := idp.MintSubject(t, "desk-qits", "qits:desk", "qits:agent")
	deskAdmin := idp.Mint(t, "qits:desk-admin")
	at := func(a uuid.UUID, sub string) string { return fmt.Sprintf("/workspaces/agent/%s/%s", a, sub) }
	cases := []struct {
		name, method, path, bearer string
		want                       int
	}{
		{"anonymous", "GET", at(mine, "files"), "", 401},
		{"its own files", "GET", at(mine, "files"), agent("tok-agent-mine"), 200},
		{"its own files, written", "POST", at(mine, "files/a.txt"), agent("tok-agent-mine"), 200},
		{"another agent in its workspace", "GET", at(other, "files"), agent("tok-agent-mine"), 403},
		{"the workspace's bound subject", "GET", at(mine, "files"), agent("tok-workspace-w"), 403},
		{"an unknown agent", "GET", at(uuid.New(), "files"), agent("tok-agent-mine"), 404},
		{"the desk reads", "GET", at(mine, "log"), desk, 200},
		{"the desk reads files", "GET", at(other, "files/x"), desk, 200},
		{"the desk admin reads", "GET", at(mine, "detection"), deskAdmin, 200},
		{"the desk writes nothing", "POST", at(mine, "files/a.txt"), desk, 403},
		{"the desk refines nothing", "POST", at(mine, "prompt-refinements"), deskAdmin, 403},
		{"a ci run", "GET", at(mine, "files"), idp.Mint(t, "qits:ci-run"), 403},
		{"system", "POST", at(other, "files/a"), idp.Mint(t, "qits:system"), 200},
		{"admin", "POST", at(other, "files/a"), idp.Mint(t, "qits:admin"), 200},
		{"admin-agent beside agent", "GET", at(other, "files"), idp.MintSubject(t, "tok-x", "qits:admin-agent", "qits:agent"), 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := f.do(c.method, c.path, c.bearer, "")
			if a.status != c.want {
				t.Errorf("%d %s, want %d", a.status, a.body, c.want)
			}
			if c.want == 403 && a.status == 403 && a.message() != "Not permitted to reach this agent." &&
				a.body != "the token's roles do not allow this\n" {
				t.Errorf("body %s", a.body)
			}
		})
	}
	for _, sub := range []string{"terminal", "audio"} {
		if conn, status, _ := f.dial(at(mine, sub), agent("tok-agent-mine")); conn == nil {
			t.Errorf("its own %s: %d", sub, status)
		}
		if _, status, _ := f.dial(at(other, sub), agent("tok-agent-mine")); status != 403 {
			t.Errorf("another agent's %s: %d", sub, status)
		}
		if _, status, _ := f.dial(at(mine, sub), desk); status != 403 {
			t.Errorf("the desk's %s: %d", sub, status)
		}
		if _, status, _ := f.dial(at(mine, sub), deskAdmin); status != 403 {
			t.Errorf("the desk admin's %s: %d", sub, status)
		}
		if _, status, _ := f.dial(at(mine, sub), ""); status != 401 {
			t.Errorf("an anonymous %s: %d", sub, status)
		}
	}
}
