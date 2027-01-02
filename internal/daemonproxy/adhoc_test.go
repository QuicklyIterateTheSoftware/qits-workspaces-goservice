package daemonproxy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const ownSecret = "this-workspaces-own-secret"

// adhocSlot is an ACTIVE ad-hoc workspace led by leader whose daemon's token is subject's.
func (f *fixture) adhocSlot(leader, subject string) int64 {
	f.t.Helper()
	w, err := store.New(f.env.Deps.DB).InsertAdhocSlot(context.Background(), store.InsertAdhocSlotParams{RepositoryID: "repo-1", Leader: leader})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`update workspace set commissioned_token_id = 'token', commissioned_token_subject = $2, daemon_api_token = $3 where id = $1`,
		w.ID, subject, ownSecret)
	f.subjects[w.ID] = subject
	f.tokens[w.ID] = ownSecret
	return w.ID
}

func (f *fixture) adhocAgent(workspace int64, name, subject string) uuid.UUID {
	f.t.Helper()
	id, now := uuid.New(), time.Now()
	project, branch := "p-1", "external/"+name
	if _, err := store.New(f.env.Deps.DB).InsertAdhocAgent(context.Background(), store.InsertAdhocAgentParams{ID: id,
		WorkspaceID: &workspace, RepositoryID: "repo-1", ProjectSlug: &project, AgentName: &name,
		WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, PlacedAt: &now}); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`update agent_worktree set command_id = 'c-1', commissioned_token_subject = $2 where id = $1`, id, subject)
	return id
}

// A person's machine opens for that person, the platform and its own agents: no admin, no desk.
func TestAPersonsMachineOpensForItsLeaderOnly(t *testing.T) {
	f := start(t)
	ws := f.adhocSlot("alice", "tok-workspace-a")
	f.connect(ws)
	agent := f.adhocAgent(ws, "fox", "tok-agent-fox")
	idp := f.env.Idp
	as := func(sub string, more map[string]any, roles ...string) string {
		claims := map[string]any{"sub": sub}
		for k, v := range more {
			claims[k] = v
		}
		return idp.MintWith(t, claims, roles...)
	}
	container := fmt.Sprintf("/workspaces/container/%d/detection", ws)
	files := fmt.Sprintf("/workspaces/agent/%s/files", agent)
	for _, c := range []struct {
		name, bearer     string
		container, agent int
	}{
		{"the leader", as("alice", nil, "qits:admin"), 200, 200},
		{"the platform", f.system(), 200, 200},
		{"the agent itself", as("tok-agent-fox", nil, "qits:agent"), 200, 200},
		{"the workspace's daemon", as("tok-workspace-a", nil, "qits:agent"), 200, 403},
		{"another admin", as("bob", nil, "qits:admin"), 403, 403},
		{"another admin agent", as("bob", nil, "qits:admin-agent", "qits:agent"), 403, 403},
		{"another agent", as("tok-agent-owl", nil, "qits:agent"), 403, 403},
		{"the desk", as("desk", nil, "qits:desk"), 403, 403},
		{"the desk admin", as("desk", nil, "qits:desk-admin"), 403, 403},
		{"an agent of the leader", as("alice", map[string]any{"context_kind": "workspace"}, "qits:admin"), 403, 403},
		{"a delegate of the leader", as("alice", map[string]any{"act": map[string]any{"sub": "svc"}}, "qits:admin"), 403, 403},
	} {
		if a := f.do("GET", container, c.bearer, ""); a.status != c.container || (a.status == 200 && a.echo["auth"] != "Bearer "+ownSecret) {
			t.Errorf("%s, the workspace: %d %s", c.name, a.status, a.body)
		}
		if a := f.do("GET", files, c.bearer, ""); a.status != c.agent || (a.status == 200 && a.echo["auth"] != "Bearer "+ownSecret) {
			t.Errorf("%s, the agent: %d %s", c.name, a.status, a.body)
		}
	}
	for _, path := range []string{
		fmt.Sprintf("/workspaces/container/%d/terminal/commands/c-1", ws),
		fmt.Sprintf("/workspaces/agent/%s/terminal", agent),
		fmt.Sprintf("/workspaces/agent/%s/audio", agent),
	} {
		if _, status, _ := f.dial(path, as("bob", nil, "qits:admin")); status != 403 {
			t.Errorf("another admin's socket at %s: %d", path, status)
		}
	}
	audioPath := fmt.Sprintf("/workspaces/agent/%s/audio", agent)
	wantAudioURI := fmt.Sprintf("/workspaces/container/%d/audio/agent-worktrees/%s", ws, agent)
	for _, allowed := range []struct{ name, bearer string }{
		{"the leader", as("alice", nil, "qits:admin")},
		{"the platform", f.system()},
		{"the agent itself", as("tok-agent-fox", nil, "qits:agent")},
	} {
		conn, status, body := f.dial(audioPath, allowed.bearer)
		if conn == nil {
			t.Errorf("%s audio: %d %s", allowed.name, status, body)
			continue
		}
		if got := read(t, conn); got != wantAudioURI {
			t.Errorf("%s audio: daemon saw %s, want %s", allowed.name, got, wantAudioURI)
		}
	}
	for _, denied := range []struct{ name, bearer string }{
		{"the desk", as("desk", nil, "qits:desk")},
		{"the desk admin", as("desk", nil, "qits:desk-admin")},
		{"another agent", as("tok-agent-owl", nil, "qits:agent")},
		{"a delegate of the leader", as("alice", map[string]any{"act": map[string]any{"sub": "svc"}}, "qits:admin")},
	} {
		if _, status, _ := f.dial(audioPath, denied.bearer); status != 403 {
			t.Errorf("%s audio: %d, want 403", denied.name, status)
		}
	}
}

// Neither side's cookies pass: the caller's session is worth more than the machine may see.
func TestNoCookieReachesOrLeavesAPersonsMachine(t *testing.T) {
	f := start(t)
	cookies := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "session=mine")
		_ = json.NewEncoder(w).Encode(map[string]string{"cookie": r.Header.Get("Cookie")})
	})
	for name, c := range map[string]struct {
		id   int64
		want bool
	}{"a node's": {f.slot(""), true}, "a person's": {f.adhocSlot("alice", "tok-workspace-a"), false}} {
		f.connectWith(c.id, cookies)
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/workspaces/container/%d/x", f.env.URL, c.id), nil)
		req.Header.Set("Authorization", "Bearer "+f.system())
		req.Header.Set("Cookie", "session=secret")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		_ = json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if (got["cookie"] != "") != c.want || (res.Header.Get("Set-Cookie") != "") != c.want {
			t.Errorf("%s: %d in %q out %q", name, res.StatusCode, got["cookie"], res.Header.Get("Set-Cookie"))
		}
	}
}

// A node-placed ad-hoc workspace (home="nodes", daemon_api_token IS NULL) opens container and
// agent audio proxies for its leader's browser session using the service's daemon API token
// while refusing other people (qits-6194).
func TestANodePlacedAdhocAgentOpensAudioAndContainerForItsLeader(t *testing.T) {
	f := start(t)
	w, err := store.New(f.env.Deps.DB).InsertNodeAdhocSlot(context.Background(), store.InsertNodeAdhocSlotParams{RepositoryID: "repo-1", Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`update workspace set commissioned_token_id = 'token', commissioned_token_subject = $2 where id = $1`,
		w.ID, "tok-workspace-node")
	f.subjects[w.ID] = "tok-workspace-node"
	f.connect(w.ID)
	agent := f.adhocAgent(w.ID, "cyan-panda", "tok-agent-panda")
	browserAlice := f.env.Idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "session"}, "qits:admin")
	browserBob := f.env.Idp.MintWith(t, map[string]any{"sub": "bob", "credential_type": "session"}, "qits:admin")

	container := fmt.Sprintf("/workspaces/container/%d/detection", w.ID)
	if a := f.do("GET", container, browserAlice, ""); a.status != 200 || a.echo["auth"] != "Bearer qits-workspace-daemon" {
		t.Fatalf("leader container: %d %s", a.status, a.body)
	}
	if a := f.do("GET", container, browserBob, ""); a.status != 403 {
		t.Fatalf("other user container: %d %s", a.status, a.body)
	}

	audioPath := fmt.Sprintf("/workspaces/agent/%s/audio", agent)
	wantAudioURI := fmt.Sprintf("/workspaces/container/%d/audio/agent-worktrees/%s", w.ID, agent)
	conn, status, body := f.dial(audioPath, browserAlice)
	if conn == nil {
		t.Fatalf("leader audio: %d %s", status, body)
	}
	if got := read(t, conn); got != wantAudioURI {
		t.Fatalf("leader audio: daemon saw %s, want %s", got, wantAudioURI)
	}
	if _, status, _ := f.dial(audioPath, browserBob); status != 403 {
		t.Fatalf("other user audio: %d, want 403", status)
	}
}
