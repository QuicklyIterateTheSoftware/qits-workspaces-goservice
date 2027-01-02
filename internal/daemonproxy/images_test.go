package daemonproxy_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproxy"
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

// PUT /images/{id}/html and POST /images/{id}/pitches follow the same write rules as POST /images:
// platform agents admit system/admin/admin-agent/own (never desk); ad-hoc agents admit only their
// leader, the platform and themselves.
func TestWhoMayWriteImageHtmlAndPitches(t *testing.T) {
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
		{"another agent", as("tok-other", nil, "qits:agent"), 403, 403},
		{"the workspace daemon", as("tok-workspace-a", nil, "qits:agent"), 403, 403},
		{"the desk", as("desk", nil, "qits:desk", "qits:agent"), 403, 403},
		{"the desk admin", idp.Mint(t, "qits:desk-admin"), 403, 403},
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
			for _, op := range []struct{ method, sub, body string }{
				{"PUT", "images/" + sampleID + "/html", `{"html":"<div>ok</div>"}`},
				{"POST", "images/" + sampleID + "/pitches", `{"html":"<div>pitch</div>"}`},
			} {
				path := "/workspaces/agent/" + target.id + "/" + op.sub
				a := f.do(op.method, path, c.bearer, op.body)
				if a.status != target.want {
					t.Errorf("%s %s %s (%s): %d %s, want %d", c.name, op.method, op.sub, target.label, a.status, a.body, target.want)
				}
				if target.want == 200 && a.status == 200 && a.echo["auth"] != target.wantAuth {
					t.Errorf("%s %s %s (%s): daemon saw auth %q, want %q", c.name, op.method, op.sub, target.label, a.echo["auth"], target.wantAuth)
				}
			}
		}
	}
}

// GET /images/{id}/html, /images/{id}/pitches/{version}/image, and /images/{id}/pitches/{version}/html
// admit the desk on platform agents, while ad-hoc agents stay limited to leader, platform and self.
func TestWhoMayReadImageHtmlAndPitches(t *testing.T) {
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
		{"another agent", as("tok-other", nil, "qits:agent"), 403, 403},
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
			for _, sub := range []string{
				"images/" + sampleID + "/html",
				"images/" + sampleID + "/pitches/1/image",
				"images/" + sampleID + "/pitches/latest/image",
				"images/" + sampleID + "/pitches/1/html",
				"images/" + sampleID + "/pitches/latest/html",
			} {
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

func TestImageHtmlAndPitchRoutesAndValidation(t *testing.T) {
	f := start(t)
	ws := f.slot("")
	f.connect(ws)
	agent := f.agent(ws, "RUNNING", "c-1", "")
	stopped := f.agent(ws, "STOPPED", "", "")
	queued := f.agent(0, "QUEUED", "", "")
	const samplePNG = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"
	const sampleJPG = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jpg"
	base := fmt.Sprintf("/workspaces/agent/%s/images", agent)
	daemonBase := fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/images", ws, agent)

	// All 5 new endpoints forward to the matching daemon paths for both .png and .jpg capture IDs.
	for _, id := range []string{samplePNG, sampleJPG} {
		for _, tc := range []struct {
			method, sub, body string
		}{
			{"PUT", id + "/html", `{"html":"<div>orig</div>"}`},
			{"GET", id + "/html", ""},
			{"POST", id + "/pitches", `{"html":"<div>v1</div>","note":"tweak"}`},
			{"GET", id + "/pitches/1/image", ""},
			{"GET", id + "/pitches/latest/image", ""},
			{"GET", id + "/pitches/1/html", ""},
			{"GET", id + "/pitches/latest/html", ""},
		} {
			a := f.do(tc.method, base+"/"+tc.sub, f.system(), tc.body)
			wantURI := daemonBase + "/" + tc.sub
			if a.status != 200 || a.echo["method"] != tc.method || a.echo["uri"] != wantURI || a.echo["body"] != tc.body {
				t.Errorf("%s %s: status=%d echo=%v wantURI=%s", tc.method, tc.sub, a.status, a.echo, wantURI)
			}
		}
	}

	// Stopped placed agents with no running command still reach all 5 new routes.
	for _, tc := range []struct{ method, sub, body string }{
		{"PUT", "images/" + samplePNG + "/html", `{"html":"<div>orig</div>"}`},
		{"GET", "images/" + samplePNG + "/html", ""},
		{"POST", "images/" + samplePNG + "/pitches", `{"html":"<div>v1</div>"}`},
		{"GET", "images/" + samplePNG + "/pitches/1/image", ""},
		{"GET", "images/" + samplePNG + "/pitches/latest/html", ""},
	} {
		a := f.do(tc.method, fmt.Sprintf("/workspaces/agent/%s/%s", stopped, tc.sub), f.system(), tc.body)
		wantURI := fmt.Sprintf("/workspaces/container/%d/agent-worktrees/%s/%s", ws, stopped, tc.sub)
		if a.status != 200 || a.echo["uri"] != wantURI {
			t.Errorf("stopped %s %s: %d %s", tc.method, tc.sub, a.status, a.body)
		}
	}

	// Queued agents answer 409 on all 5 new endpoints.
	for _, tc := range []struct{ method, sub, body string }{
		{"PUT", "images/" + samplePNG + "/html", `{"html":"<div>orig</div>"}`},
		{"GET", "images/" + samplePNG + "/html", ""},
		{"POST", "images/" + samplePNG + "/pitches", `{"html":"<div>v1</div>"}`},
		{"GET", "images/" + samplePNG + "/pitches/1/image", ""},
		{"GET", "images/" + samplePNG + "/pitches/latest/html", ""},
	} {
		a := f.do(tc.method, fmt.Sprintf("/workspaces/agent/%s/%s", queued, tc.sub), f.system(), tc.body)
		if a.status != 409 || a.message() != "The agent is waiting for a workspace" {
			t.Errorf("queued %s %s: %d %s", tc.method, tc.sub, a.status, a.body)
		}
	}

	// Method enforcement on all 5 new routes.
	for _, tc := range []struct {
		sub, wantAllow string
		badMethods     []string
	}{
		{samplePNG + "/html", "GET, PUT", []string{"POST", "DELETE", "PATCH"}},
		{samplePNG + "/pitches", "POST", []string{"GET", "PUT", "DELETE"}},
		{samplePNG + "/pitches/1/image", "GET", []string{"POST", "PUT", "DELETE"}},
		{samplePNG + "/pitches/latest/html", "GET", []string{"POST", "PUT", "DELETE"}},
	} {
		for _, method := range tc.badMethods {
			a := f.do(method, base+"/"+tc.sub, f.system(), "")
			if a.status != 405 || a.message() != "Method not allowed" || a.header.Get("Allow") != tc.wantAllow {
				t.Errorf("%s %s: %d allow=%q %s", method, tc.sub, a.status, a.header.Get("Allow"), a.body)
			}
		}
	}

	// WebSocket upgrades are refused on all 5 new routes.
	for _, sub := range []string{
		samplePNG + "/html",
		samplePNG + "/pitches",
		samplePNG + "/pitches/1/image",
		samplePNG + "/pitches/latest/html",
	} {
		if _, status, _ := f.dial(base+"/"+sub, f.system()); status != 404 {
			t.Errorf("upgrade %s: %d", sub, status)
		}
	}

	// Strict imageId and version validation refuses non-UUID imageIds, invalid versions, traversal, and unknown paths.
	for _, bad := range []string{
		// Invalid imageIds
		base + "/not-a-uuid.png",
		base + "/0193A1B2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png",
		base + "/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.svg",
		base + "/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jpeg",
		base + "/not-a-uuid.png/html",
		base + "/not-a-uuid.png/pitches",
		base + "/not-a-uuid.png/pitches/1/image",
		base + "/../html",
		base + "/%2e%2e/html",
		base + "/a%2Fb/html",
		base + "/a%5Cb/html",
		// Invalid pitch versions
		base + "/" + samplePNG + "/pitches/0/image",
		base + "/" + samplePNG + "/pitches/-1/image",
		base + "/" + samplePNG + "/pitches/01/image",
		base + "/" + samplePNG + "/pitches/v1/image",
		base + "/" + samplePNG + "/pitches/LATEST/html",
		base + "/" + samplePNG + "/pitches/abc/html",
		base + "/" + samplePNG + "/pitches/99999999999999999999999/image",
		base + "/" + samplePNG + "/pitches/../image",
		base + "/" + samplePNG + "/pitches/1%2F2/image",
		// Unknown sub-paths and extra segments
		base + "/" + samplePNG + "/other",
		base + "/" + samplePNG + "/html/",
		base + "/" + samplePNG + "/html/extra",
		base + "/" + samplePNG + "/pitches/",
		base + "/" + samplePNG + "/pitches/1",
		base + "/" + samplePNG + "/pitches/1/other",
		base + "/" + samplePNG + "/pitches/1/image/extra",
	} {
		for _, method := range []string{"GET", "PUT", "POST"} {
			if a := f.do(method, bad, f.system(), ""); a.status != 404 || a.message() != "No such agent route" {
				t.Errorf("bad %s %s: %d %s", method, bad, a.status, a.body)
			}
		}
	}
}

// Raw HTML and PNG responses forward Content-Type, Cache-Control, X-Content-Type-Options, and
// Content-Security-Policy, and the proxy enforces sandbox CSP / nosniff on 200 raw HTML/PNG even
// if a daemon omits them.
func TestImageHtmlAndPitchHeadersAndAnswers(t *testing.T) {
	f := start(t)
	const sampleID = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"
	for _, tc := range []struct {
		name        string
		method, sub string
		reqBody     string
		status      int
		daemonHdrs  map[string]string
		wantHdrs    map[string]string
		noCSP       bool
		body        string
	}{
		{
			name:   "put html 200",
			method: "PUT", sub: "images/" + sampleID + "/html", reqBody: `{"html":"<div>ok</div>"}`,
			status:     200,
			daemonHdrs: map[string]string{"Content-Type": "application/json"},
			wantHdrs:   map[string]string{"Content-Type": "application/json"},
			noCSP:      true,
			body:       `{"id":"` + sampleID + `","htmlPath":"/var/tmp/qits-agent-images/a/b.html","htmlBytes":13}`,
		},
		{
			name:   "get html forwards CSP and content type",
			method: "GET", sub: "images/" + sampleID + "/html",
			status: 200,
			daemonHdrs: map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Content-Security-Policy": "sandbox; default-src 'none'",
				"Cache-Control":           "private, no-store",
				"X-Content-Type-Options":  "nosniff",
			},
			wantHdrs: map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Content-Security-Policy": "sandbox; default-src 'none'",
				"Cache-Control":           "private, no-store",
				"X-Content-Type-Options":  "nosniff",
			},
			body: "<!doctype html><div>orig</div>",
		},
		{
			name:   "get html enforces sandbox CSP if daemon omits it",
			method: "GET", sub: "images/" + sampleID + "/html",
			status:     200,
			daemonHdrs: map[string]string{"Content-Type": "text/html; charset=utf-8"},
			wantHdrs: map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Content-Security-Policy": "sandbox; default-src 'none'",
				"Cache-Control":           "private, no-store",
				"X-Content-Type-Options":  "nosniff",
			},
			body: "<div>orig</div>",
		},
		{
			name:   "get pitch html enforces sandbox CSP",
			method: "GET", sub: "images/" + sampleID + "/pitches/latest/html",
			status:     200,
			daemonHdrs: map[string]string{"Content-Type": "text/html; charset=utf-8"},
			wantHdrs: map[string]string{
				"Content-Type":            "text/html; charset=utf-8",
				"Content-Security-Policy": "sandbox; default-src 'none'",
				"Cache-Control":           "private, no-store",
				"X-Content-Type-Options":  "nosniff",
			},
			body: "<div>proposed</div>",
		},
		{
			name:   "get pitch html 404 passes JSON error unchanged",
			method: "GET", sub: "images/" + sampleID + "/pitches/1/html",
			status:     404,
			daemonHdrs: map[string]string{"Content-Type": "application/json"},
			wantHdrs:   map[string]string{"Content-Type": "application/json"},
			noCSP:      true,
			body:       `{"message":"No such pitch"}`,
		},
		{
			name:   "get pitch image forwards PNG headers and enforces nosniff",
			method: "GET", sub: "images/" + sampleID + "/pitches/1/image",
			status:     200,
			daemonHdrs: map[string]string{"Content-Type": "image/png"},
			wantHdrs: map[string]string{
				"Content-Type":           "image/png",
				"Cache-Control":          "private, no-store",
				"X-Content-Type-Options": "nosniff",
			},
			noCSP: true,
			body:  "\x89PNG\r\n\x1a\npitch",
		},
		{
			name:   "create pitch 201",
			method: "POST", sub: "images/" + sampleID + "/pitches", reqBody: `{"html":"<div>v1</div>"}`,
			status:     201,
			daemonHdrs: map[string]string{"Content-Type": "application/json"},
			wantHdrs:   map[string]string{"Content-Type": "application/json"},
			noCSP:      true,
			body:       `{"version":1,"hasHtml":true,"imageSize":67,"createdAt":"2026-01-01T00:00:00Z","imagePath":"/var/tmp/qits-agent-images/a/v1.png"}`,
		},
		{
			name:   "create pitch 409 limit reached",
			method: "POST", sub: "images/" + sampleID + "/pitches", reqBody: `{"html":"<div>v51</div>"}`,
			status:     409,
			daemonHdrs: map[string]string{"Content-Type": "application/json"},
			wantHdrs:   map[string]string{"Content-Type": "application/json"},
			noCSP:      true,
			body:       `{"message":"This image already has 50 pitches"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := f.slot("")
			f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.daemonHdrs {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			agent := f.agent(ws, "RUNNING", "c-1", "")
			a := f.do(tc.method, fmt.Sprintf("/workspaces/agent/%s/%s", agent, tc.sub), f.system(), tc.reqBody)
			if a.status != tc.status || a.body != tc.body {
				t.Errorf("%d %q, want %d %q", a.status, a.body, tc.status, tc.body)
			}
			for k, want := range tc.wantHdrs {
				if got := a.header.Get(k); got != want {
					t.Errorf("header %s=%q, want %q", k, got, want)
				}
			}
			if tc.noCSP && a.header.Get("Content-Security-Policy") != "" {
				t.Errorf("unexpected Content-Security-Policy: %q", a.header.Get("Content-Security-Policy"))
			}
		})
	}
}

type repeatByteReader struct {
	b   byte
	rem int64
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.rem <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.rem {
		p = p[:r.rem]
	}
	for i := range p {
		p[i] = r.b
	}
	r.rem -= int64(len(p))
	return len(p), nil
}

// PUT .../images/{id}/html and POST .../images/{id}/pitches cap request bodies both by
// Content-Length (fast 413 without hitting the daemon) and while streaming chunked bodies.
func TestImageHtmlAndPitchBodySizeCaps(t *testing.T) {
	const (
		htmlLimit  int64 = 6*(4<<20) + (64 << 10)
		pitchLimit int64 = 32 << 20
		sampleID         = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"
	)
	f := start(t)
	ws := f.slot("")
	var daemonHits int
	f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonHits++
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	agent := f.agent(ws, "RUNNING", "c-1", "")

	sendStream := func(method, sub string, size int64, chunked bool) int {
		t.Helper()
		body := &repeatByteReader{b: 'a', rem: size}
		var reader io.Reader = body
		req, err := http.NewRequest(method, fmt.Sprintf("%s/workspaces/agent/%s/%s", f.env.URL, agent, sub), reader)
		if err != nil {
			t.Fatal(err)
		}
		if chunked {
			req.ContentLength = -1
		} else {
			req.ContentLength = size
		}
		req.Header.Set("Authorization", "Bearer "+f.system())
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}

	// Known Content-Length over the cap is refused immediately with 413 without calling the daemon.
	if got := sendStream("PUT", "images/"+sampleID+"/html", htmlLimit+1, false); got != 413 {
		t.Errorf("PUT html Content-Length over cap: %d, want 413", got)
	}
	if got := sendStream("POST", "images/"+sampleID+"/pitches", pitchLimit+1, false); got != 413 {
		t.Errorf("POST pitches Content-Length over cap: %d, want 413", got)
	}
	if daemonHits != 0 {
		t.Errorf("Content-Length over cap hit daemon %d times, want 0", daemonHits)
	}

	// Chunked (Content-Length -1) over the cap is cut off with 413.
	if got := sendStream("PUT", "images/"+sampleID+"/html", htmlLimit+1, true); got != 413 {
		t.Errorf("PUT html chunked over cap: %d, want 413", got)
	}
	if got := sendStream("POST", "images/"+sampleID+"/pitches", pitchLimit+1, true); got != 413 {
		t.Errorf("POST pitches chunked over cap: %d, want 413", got)
	}

	// Bodies at or below the cap pass through cleanly.
	if got := sendStream("PUT", "images/"+sampleID+"/html", 1024, true); got != 200 {
		t.Errorf("PUT html within cap: %d, want 200", got)
	}
	if got := sendStream("POST", "images/"+sampleID+"/pitches", 1024, true); got != 200 {
		t.Errorf("POST pitches within cap: %d, want 200", got)
	}
}

// POST /workspaces/agent/{agentId}/images/{imageId}/pitches publishes AgentImagePitched on
// 201 Created with only {agentId, imageId, version, hasHtml}, emits nothing on non-201 responses,
// and never lets a publish failure or unexpected response body break the 201 response.
func TestPitchCreationPublishesAgentImagePitched(t *testing.T) {
	const sampleID = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.png"

	t.Run("201 emits exact minimal payload for HTML and PNG-only pitches", func(t *testing.T) {
		f := start(t)
		ws := f.slot("")
		var daemonBody string
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, daemonBody)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		path := fmt.Sprintf("/workspaces/agent/%s/images/%s/pitches", agent, sampleID)

		for _, tc := range []struct {
			name        string
			respBody    string
			wantVersion int
			wantHasHTML bool
		}{
			{
				name:        "html pitch",
				respBody:    `{"version":1,"note":"private note","hasHtml":true,"width":320,"height":180,"imageSize":67,"htmlBytes":19,"createdAt":"2027-01-02T10:00:00Z","imagePath":"/var/tmp/secret/v1.png","htmlPath":"/var/tmp/secret/v1.html"}`,
				wantVersion: 1,
				wantHasHTML: true,
			},
			{
				name:        "png-only pitch",
				respBody:    `{"version":2,"note":"another private note","hasHtml":false,"width":640,"height":480,"imageSize":128,"createdAt":"2027-01-02T10:01:00Z","imagePath":"/var/tmp/secret/v2.png"}`,
				wantVersion: 2,
				wantHasHTML: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.env.Bus.Take()
				daemonBody = tc.respBody
				a := f.do("POST", path, f.system(), `{"html":"<div>v</div>"}`)
				if a.status != http.StatusCreated || a.body != tc.respBody {
					t.Fatalf("status=%d body=%q, want 201 %q", a.status, a.body, tc.respBody)
				}
				if got := a.header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type=%q, want application/json", got)
				}
				events := f.env.Bus.Take()
				if len(events) != 1 {
					t.Fatalf("published %d events (%+v), want 1", len(events), events)
				}
				ev := events[0]
				if ev.Name != daemonproxy.EventAgentImagePitched {
					t.Fatalf("event name=%q, want %q", ev.Name, daemonproxy.EventAgentImagePitched)
				}
				raw, err := json.Marshal(ev.Payload)
				if err != nil {
					t.Fatalf("marshal payload: %v", err)
				}
				var got map[string]any
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("unmarshal payload: %v", err)
				}
				want := map[string]any{
					"agentId": agent.String(),
					"imageId": sampleID,
					"version": float64(tc.wantVersion),
					"hasHtml": tc.wantHasHTML,
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("payload=%s, want exact %v", raw, want)
				}
			})
		}
	})

	t.Run("non-201 responses emit no event", func(t *testing.T) {
		f := start(t)
		ws := f.slot("")
		var status int
		var respBody string
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, respBody)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		path := fmt.Sprintf("/workspaces/agent/%s/images/%s/pitches", agent, sampleID)

		for _, tc := range []struct {
			status int
			body   string
		}{
			{http.StatusOK, `{"version":1,"hasHtml":true}`},
			{http.StatusBadRequest, `{"message":"invalid html"}`},
			{http.StatusNotFound, `{"message":"no such image"}`},
			{http.StatusConflict, `{"message":"This image already has 50 pitches"}`},
			{http.StatusInternalServerError, `{"message":"internal error"}`},
		} {
			f.env.Bus.Take()
			status, respBody = tc.status, tc.body
			a := f.do("POST", path, f.system(), `{"html":"<div>v</div>"}`)
			if a.status != tc.status || a.body != tc.body {
				t.Errorf("status %d: got %d %q", tc.status, a.status, a.body)
			}
			if events := f.env.Bus.Take(); len(events) != 0 {
				t.Errorf("status %d emitted %d events (%+v), want 0", tc.status, len(events), events)
			}
		}
	})

	t.Run("other image routes emit no AgentImagePitched event", func(t *testing.T) {
		f := start(t)
		ws := f.slot("")
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"`+sampleID+`","version":1,"hasHtml":true}`)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		f.env.Bus.Take()
		_ = f.do("POST", fmt.Sprintf("/workspaces/agent/%s/images", agent), f.system(), "png")
		_ = f.do("PUT", fmt.Sprintf("/workspaces/agent/%s/images/%s/html", agent, sampleID), f.system(), `{"html":"<div>orig</div>"}`)
		_ = f.do("GET", fmt.Sprintf("/workspaces/agent/%s/images/%s/pitches/1/html", agent, sampleID), f.system(), "")
		if events := f.env.Bus.Take(); len(events) != 0 {
			t.Errorf("non-pitch routes emitted %+v, want 0", events)
		}
	})

	t.Run("publish failure does not break 201 response", func(t *testing.T) {
		f := start(t)
		ws := f.slot("")
		const respBody = `{"version":3,"hasHtml":true,"imageSize":67,"createdAt":"2027-01-02T10:02:00Z","imagePath":"/v3.png"}`
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, respBody)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		f.env.Bus.Refuse(errors.New("events bus unavailable"))
		defer f.env.Bus.Refuse(nil)

		a := f.do("POST", fmt.Sprintf("/workspaces/agent/%s/images/%s/pitches", agent, sampleID), f.system(), `{"html":"<div>v3</div>"}`)
		if a.status != http.StatusCreated || a.body != respBody {
			t.Fatalf("status=%d body=%q, want 201 %q", a.status, a.body, respBody)
		}
		if events := f.env.Bus.Take(); len(events) != 0 {
			t.Errorf("refused bus recorded %+v, want 0", events)
		}
	})

	t.Run("malformed 201 body does not break response and emits no event", func(t *testing.T) {
		f := start(t)
		ws := f.slot("")
		const respBody = `not-json`
		f.connectWith(ws, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, respBody)
		}))
		agent := f.agent(ws, "RUNNING", "c-1", "")
		f.env.Bus.Take()

		a := f.do("POST", fmt.Sprintf("/workspaces/agent/%s/images/%s/pitches", agent, sampleID), f.system(), `{"html":"<div>v</div>"}`)
		if a.status != http.StatusCreated || a.body != respBody {
			t.Fatalf("status=%d body=%q, want 201 %q", a.status, a.body, respBody)
		}
		if events := f.env.Bus.Take(); len(events) != 0 {
			t.Errorf("malformed body emitted %+v, want 0", events)
		}
	})
}
