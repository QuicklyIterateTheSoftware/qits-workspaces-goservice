package daemonproxy_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"testing"
)

// Exactly those who may open the agent's terminal may paste an image into it.
func TestWhoMayPasteAnImage(t *testing.T) {
	f := start(t)
	ws, own := f.slot(""), f.adhocSlot("alice", "tok-workspace-a")
	// The fake daemon opens its terminal for this bearer only.
	f.exec(`update workspace set daemon_api_token = 'qits-workspace-daemon' where id = $1`, own)
	f.connect(ws)
	f.connect(own)
	agent, adhoc := f.agent(ws, "RUNNING", "c-1", "tok-agent"), f.adhocAgent(own, "fox", "tok-fox")
	idp := f.env.Idp
	for _, c := range []struct {
		name, bearer string
		agent, adhoc int
	}{
		{"nobody", "", 401, 401},
		{"the platform", f.system(), 200, 200},
		{"an admin", idp.MintSubject(t, "bob", "qits:admin"), 200, 403},
		{"an admin agent", idp.MintSubject(t, "bob", "qits:admin-agent"), 200, 403},
		{"the leader", idp.MintSubject(t, "alice", "qits:admin"), 200, 200},
		{"the agent", idp.MintSubject(t, "tok-agent", "qits:agent"), 200, 403},
		{"the ad-hoc agent", idp.MintSubject(t, "tok-fox", "qits:agent"), 403, 200},
		{"the desk", idp.MintSubject(t, "desk", "qits:desk", "qits:agent"), 403, 403},
		{"the desk admin", idp.Mint(t, "qits:desk-admin"), 403, 403},
		{"a ci run", idp.Mint(t, "qits:ci-run"), 403, 403},
	} {
		for id, want := range map[string]int{agent.String(): c.agent, adhoc.String(): c.adhoc} {
			path := "/workspaces/agent/" + id
			if a := f.do("POST", path+"/images", c.bearer, "png"); a.status != want {
				t.Errorf("%s at %s: %d %s, want %d", c.name, id, a.status, a.body, want)
			}
			conn, status, _ := f.dial(path+"/terminal", c.bearer)
			if (conn != nil) != (want == 200) || (conn == nil && status != want) {
				t.Errorf("%s at %s: the terminal answers %d, the images %d", c.name, id, status, want)
			}
		}
	}
}

func TestImagesReachTheDaemonByPostOnly(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	f.connect(ws)
	agent, queued := f.agent(ws, "RUNNING", "c-1", ""), f.agent(0, "QUEUED", "", "")
	path := fmt.Sprintf("/workspaces/agent/%s/images", agent)
	if a := f.do("POST", path, f.system(), "png"); a.status != 200 || a.echo["method"] != "POST" || a.echo["body"] != "png" ||
		a.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images", ws, agent) {
		t.Errorf("%d %s", a.status, a.body)
	}
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		if a := f.do(method, path, f.system(), ""); a.status != 405 || a.message() != "Method not allowed" {
			t.Errorf("%s: %d %s", method, a.status, a.body)
		}
	}
	if _, status, _ := f.dial(path, f.system()); status != 404 {
		t.Errorf("upgrade: %d", status)
	}
	if a := f.do("POST", path+"/x", f.system(), ""); a.status != 404 || a.message() != "No such agent route" {
		t.Errorf("below: %d %s", a.status, a.body)
	}
	if a := f.do("POST", fmt.Sprintf("/workspaces/agent/%s/images", queued), f.system(), "png"); a.status != 409 ||
		a.message() != "The agent is waiting for a workspace" {
		t.Errorf("queued: %d %s", a.status, a.body)
	}
}

// The daemon's answers go to the caller as they are, so a daemon without the route is told apart
// from a missing agent.
func TestTheDaemonsImageAnswersPassUnchanged(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		status int
		body   string
	}{
		{201, `{"path":"/var/tmp/qits-agent-images/a/b.png"}`},
		{400, `{"message":"The body must be a PNG or JPEG image"}`},
		{404, `{"message":"No such endpoint"}`}, // a daemon from before the route
		{404, `{"code":"AGENT_NOT_STARTED","message":"Agent a is not started"}`},
		{413, `{"message":"The image is larger than 20 MB"}`},
	} {
		ws := f.slot("")
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		if a := f.do("POST", fmt.Sprintf("/workspaces/agent/%s/images", agent), f.system(), "png"); a.status != c.status || a.body != c.body {
			t.Errorf("%d %s, want %d %s", a.status, a.body, c.status, c.body)
		}
	}
}

// The largest image reaches the daemon whole. One of a byte more gets the daemon's 413: the daemon
// reads on before it answers, as qits-workspace-godaemon does.
func TestAnImageOf20MBPasses(t *testing.T) {
	const most = 20 << 20
	f := start(t)
	ws := f.slot("")
	f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) > most {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		_, _ = fmt.Fprintf(w, "%x", sha256.Sum256(body))
	}))
	agent := f.agent(ws, "RUNNING", "c-1", "")
	image := bytes.Repeat([]byte("0123456789abcdef"), most/16)
	path := fmt.Sprintf("/workspaces/agent/%s/images", agent)
	if a := f.do("POST", path, f.system(), string(image)); a.status != 200 || a.body != fmt.Sprintf("%x", sha256.Sum256(image)) {
		t.Errorf("20 MB: %d %s", a.status, a.body)
	}
	if a := f.do("POST", path, f.system(), string(image)+"x"); a.status != 413 {
		t.Errorf("a byte more: %d %s", a.status, a.body)
	}
}
