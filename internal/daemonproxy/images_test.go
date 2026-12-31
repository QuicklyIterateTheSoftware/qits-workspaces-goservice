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

// GET /images and GET /images/{id} admit the desk on platform agents, while ad-hoc agents stay
// limited to their leader, the platform and themselves.
func TestWhoMayReadImages(t *testing.T) {
	f := start(t)
	ws, own := f.slot(""), f.adhocSlot("alice", "tok-workspace-a")
	f.connect(ws)
	f.connect(own)
	agent, adhoc := f.agent(ws, "RUNNING", "c-1", "tok-agent"), f.adhocAgent(own, "fox", "tok-fox")
	idp := f.env.Idp
	as := func(sub string, more map[string]any, roles ...string) string {
		claims := map[string]any{"sub": sub}
		for k, v := range more {
			claims[k] = v
		}
		return idp.MintWith(t, claims, roles...)
	}
	const sampleID = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"
	for _, c := range []struct {
		name, bearer string
		agent, adhoc int
	}{
		{"nobody", "", 401, 401},
		{"the platform", f.system(), 200, 200},
		{"an admin", as("bob", nil, "qits:admin"), 200, 403},
		{"an admin agent", as("bob", nil, "qits:admin-agent"), 200, 403},
		{"the leader", as("alice", nil, "qits:admin"), 200, 200},
		{"the agent", as("tok-agent", nil, "qits:agent"), 200, 403},
		{"the ad-hoc agent", as("tok-fox", nil, "qits:agent"), 403, 200},
		{"the workspace daemon", as("tok-workspace-a", nil, "qits:agent"), 403, 403},
		{"the desk", as("desk", nil, "qits:desk", "qits:agent"), 200, 403},
		{"the desk admin", idp.Mint(t, "qits:desk-admin"), 200, 403},
		{"an agent of the leader", as("alice", map[string]any{"context_kind": "workspace"}, "qits:admin"), 200, 403},
		{"a delegate of the leader", as("alice", map[string]any{"act": map[string]any{"sub": "svc"}}, "qits:admin"), 200, 403},
		{"a ci run", idp.Mint(t, "qits:ci-run"), 403, 403},
	} {
		for _, target := range []struct {
			label, id string
			want      int
			wantAuth  string
		}{
			{"platform", agent.String(), c.agent, "Bearer qits-workspace-daemon"},
			{"adhoc", adhoc.String(), c.adhoc, "Bearer " + ownSecret},
		} {
			for _, sub := range []string{"images", "images/" + sampleID} {
				path := "/workspaces/agent/" + target.id + "/" + sub
				a := f.do("GET", path, c.bearer, "")
				if a.status != target.want {
					t.Errorf("%s GET %s (%s): %d %s, want %d", c.name, sub, target.label, a.status, a.body, target.want)
				}
				if target.want == 200 && a.status == 200 && a.echo["auth"] != target.wantAuth {
					t.Errorf("%s GET %s (%s): daemon saw auth %q, want %q", c.name, sub, target.label, a.echo["auth"], target.wantAuth)
				}
			}
		}
	}
}

func TestImagesRoutesAndMethods(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	f.connect(ws)
	agent := f.agent(ws, "RUNNING", "c-1", "")
	stopped := f.agent(ws, "STOPPED", "", "")
	queued := f.agent(0, "QUEUED", "", "")
	const sampleID = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"
	path := fmt.Sprintf("/workspaces/agent/%s/images", agent)
	itemPath := path + "/" + sampleID

	// GET and POST on /images forward to the daemon.
	if a := f.do("POST", path, f.system(), "png"); a.status != 200 || a.echo["method"] != "POST" || a.echo["body"] != "png" ||
		a.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images", ws, agent) {
		t.Errorf("POST images: %d %s", a.status, a.body)
	}
	if a := f.do("GET", path, f.system(), ""); a.status != 200 || a.echo["method"] != "GET" ||
		a.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images", ws, agent) {
		t.Errorf("GET images: %d %s", a.status, a.body)
	}
	// GET on /images/{id} forwards to the daemon.
	if a := f.do("GET", itemPath, f.system(), ""); a.status != 200 || a.echo["method"] != "GET" ||
		a.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images/%s", ws, agent, sampleID) {
		t.Errorf("GET image item: %d %s", a.status, a.body)
	}
	// Stopped placed agents with no running command still reach both image routes.
	for _, sub := range []string{"images", "images/" + sampleID} {
		if a := f.do("GET", fmt.Sprintf("/workspaces/agent/%s/%s", stopped, sub), f.system(), ""); a.status != 200 ||
			a.echo["uri"] != fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/%s", ws, stopped, sub) {
			t.Errorf("stopped GET %s: %d %s", sub, a.status, a.body)
		}
	}
	// Method enforcement on /images: PUT, DELETE -> 405 Allow: GET, POST.
	for _, method := range []string{"PUT", "DELETE"} {
		a := f.do(method, path, f.system(), "")
		if a.status != 405 || a.message() != "Method not allowed" || a.header.Get("Allow") != "GET, POST" {
			t.Errorf("%s /images: %d allow=%q %s", method, a.status, a.header.Get("Allow"), a.body)
		}
	}
	// Method enforcement on /images/{id}: POST, PUT, DELETE -> 405 Allow: GET.
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		a := f.do(method, itemPath, f.system(), "")
		if a.status != 405 || a.message() != "Method not allowed" || a.header.Get("Allow") != "GET" {
			t.Errorf("%s /images/{id}: %d allow=%q %s", method, a.status, a.header.Get("Allow"), a.body)
		}
	}
	// WebSocket upgrades are refused on both routes.
	for _, p := range []string{path, itemPath} {
		if _, status, _ := f.dial(p, f.system()); status != 404 {
			t.Errorf("upgrade %s: %d", p, status)
		}
	}
	// Multi-segment, trailing slash, and traversal paths are refused as no route.
	for _, bad := range []string{
		path + "/",
		path + "/a/b",
		path + "/..",
		path + "/%2e",
		path + "/%2e%2e",
		path + "/a%2Fb",
		path + "/a%5Cb",
	} {
		if a := f.do("GET", bad, f.system(), ""); a.status != 404 || a.message() != "No such agent route" {
			t.Errorf("bad %s: %d %s", bad, a.status, a.body)
		}
	}
	// Queued agents answer 409 on all image endpoints.
	for _, c := range []struct{ method, sub, body string }{
		{"POST", "images", "png"},
		{"GET", "images", ""},
		{"GET", "images/" + sampleID, ""},
	} {
		if a := f.do(c.method, fmt.Sprintf("/workspaces/agent/%s/%s", queued, c.sub), f.system(), c.body); a.status != 409 ||
			a.message() != "The agent is waiting for a workspace" {
			t.Errorf("queued %s %s: %d %s", c.method, c.sub, a.status, a.body)
		}
	}
}

// The daemon's answers go to the caller as they are, so a daemon without the route is told apart
// from a missing agent, and image bytes keep their content and caching headers.
func TestTheDaemonsImageAnswersPassUnchanged(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		method, sub string
		status      int
		headers     map[string]string
		body        string
	}{
		{"POST", "images", 201, map[string]string{"Content-Type": "application/json"}, `{"path":"/var/tmp/qits-agent-images/a/b.png"}`},
		{"POST", "images", 400, map[string]string{"Content-Type": "application/json"}, `{"message":"The body must be a PNG or JPEG image"}`},
		{"POST", "images", 404, map[string]string{"Content-Type": "application/json"}, `{"message":"No such endpoint"}`}, // a daemon from before the route
		{"POST", "images", 404, map[string]string{"Content-Type": "application/json"}, `{"code":"AGENT_NOT_STARTED","message":"Agent a is not started"}`},
		{"POST", "images", 413, map[string]string{"Content-Type": "application/json"}, `{"message":"The image is larger than 20 MB"}`},
		{"GET", "images", 200, map[string]string{"Content-Type": "application/json"}, `{"images":[]}`},
		{"GET", "images", 405, map[string]string{"Content-Type": "application/json", "Allow": "POST"}, `{"message":"Method not allowed"}`},
		{"GET", "images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png", 200, map[string]string{
			"Content-Type":           "image/png",
			"Cache-Control":          "private, no-store",
			"X-Content-Type-Options": "nosniff",
		}, "\x89PNG\r\n\x1a\npayload"},
		{"GET", "images/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png", 404, map[string]string{"Content-Type": "application/json"}, `{"message":"No such image"}`},
	} {
		ws := f.slot("")
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			for k, v := range c.headers {
				w.Header().Set(k, v)
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		body := ""
		if c.method == "POST" {
			body = "png"
		}
		a := f.do(c.method, fmt.Sprintf("/workspaces/agent/%s/%s", agent, c.sub), f.system(), body)
		if a.status != c.status || a.body != c.body {
			t.Errorf("%s %s: %d %q, want %d %q", c.method, c.sub, a.status, a.body, c.status, c.body)
		}
		for k, want := range c.headers {
			if got := a.header.Get(k); got != want {
				t.Errorf("%s %s header %s=%q, want %q", c.method, c.sub, k, got, want)
			}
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
