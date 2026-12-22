package agentapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const adhocPath = "/workspaces/api/adhoc/agents"

func startAdhoc(t *testing.T) *server {
	s := start(t)
	s.items.decls = []agents.ProjectDecl{{ID: projectID, Slug: "qits", Name: "Qits"}}
	s.items.repos = []lifecycle.Repository{{ID: wrapperRepo, Name: "qits-qits", ProjectID: projectID}}
	return s
}

// signedIn is a person's own CLI sign-in.
func (s *server) signedIn(sub string, more ...map[string]any) string {
	claims := map[string]any{"sub": sub, "credential_type": "cli"}
	for _, m := range more {
		for k, v := range m {
			claims[k] = v
		}
	}
	return s.idp.MintWith(s.t, claims, api.Admin)
}

type adhocView struct {
	AgentID, Name, Leader, RunState, Kind, WrapperBranch, Code, Message string
	CommandID                                                           *string
	WorkItems                                                           []any
	Workspace                                                           struct {
		ID              int64
		WorkspaceID     string
		LeaseID         *string
		RuntimeStatus   string
		DaemonConnected bool
	}
	WorkspaceRemoved bool
	Agents           []adhocView
}

func (s *server) adhoc(method, path, bearer, body string) (int, adhocView, string) {
	s.t.Helper()
	code, raw := s.do(method, path, bearer, []byte(body))
	var v adhocView
	_ = json.Unmarshal(raw, &v)
	return code, v, string(raw)
}

func TestTheAdhocAPIFromCreateToRemove(t *testing.T) {
	s := startAdhoc(t)
	alice, bob := s.signedIn("alice"), s.signedIn("bob")

	code, a, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"red-fox"}`)
	if code != 200 || a.Name != "red-fox" || a.Leader != "alice" || a.Kind != "ADHOC" || a.RunState != "RUNNING" || a.CommandID != nil ||
		a.Workspace.LeaseID == nil || a.Workspace.RuntimeStatus != "QUEUED" || a.WorkItems == nil {
		t.Fatalf("create: %d %s", code, raw)
	}
	code, second, raw := s.adhoc("POST", adhocPath, alice, fmt.Sprintf(`{"projectId":%q,"workspaceId":%q}`, projectID, a.Workspace.WorkspaceID))
	if code != 200 || second.Workspace.ID != a.Workspace.ID || second.Name == "" {
		t.Fatalf("second: %d %s", code, raw)
	}
	if code, l, raw := s.adhoc("GET", adhocPath, alice, ""); code != 200 || len(l.Agents) != 2 {
		t.Fatalf("list: %d %s", code, raw)
	}
	if code, l, raw := s.adhoc("GET", adhocPath, bob, ""); code != 200 || len(l.Agents) != 0 || !strings.Contains(raw, `"agents":[]`) {
		t.Fatalf("bob's list: %d %s", code, raw)
	}
	for _, ref := range []string{a.AgentID, "red-fox"} {
		if code, g, raw := s.adhoc("GET", adhocPath+"/"+ref, alice, ""); code != 200 || g.AgentID != a.AgentID {
			t.Fatalf("get %s: %d %s", ref, code, raw)
		}
	}
	// No answer holds a secret: not the agent's token, not the workspace's.
	s.exec("update workspace set daemon_api_token = 'own-secret', commissioned_token = 'qits_tok_lease' where id = $1", a.Workspace.ID)
	s.exec("update agent_worktree set commissioned_token = 'qits_tok_agent' where kind = 'ADHOC'")
	for _, path := range []string{adhocPath, adhocPath + "/red-fox", "/workspaces/api/agents", "/workspaces/api/agents/" + a.AgentID,
		fmt.Sprintf("/workspaces/api/workspaces/%d/agents", a.Workspace.ID)} {
		code, raw := s.do("GET", path, alice, nil)
		if code != 200 || strings.Contains(string(raw), "own-secret") || strings.Contains(string(raw), "qits_tok_") {
			t.Errorf("%s: %d %s", path, code, raw)
		}
	}
	// Another admin sees that it exists.
	if code, g, raw := s.adhoc("GET", "/workspaces/api/agents/"+a.AgentID, bob, ""); code != 200 || g.Leader != "alice" || !strings.Contains(raw, `"adhoc":true`) {
		t.Errorf("bob's view: %d %s", code, raw)
	}

	if code, g, raw := s.adhoc("POST", adhocPath+"/red-fox/stop", alice, ""); code != 200 || g.RunState != "STOPPED" {
		t.Fatalf("stop: %d %s", code, raw)
	}
	if code, g, raw := s.adhoc("POST", adhocPath+"/red-fox/start", alice, ""); code != 200 || g.RunState != "RUNNING" {
		t.Fatalf("start: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/red-fox?force=maybe", alice, ""); code != 400 {
		t.Fatalf("force=maybe: %d %s", code, raw)
	}
	if code, g, raw := s.adhoc("DELETE", adhocPath+"/red-fox?force=true", alice, ""); code != 200 || g.WorkspaceRemoved {
		t.Fatalf("remove: %d %s", code, raw)
	}
	if code, g, raw := s.adhoc("DELETE", adhocPath+"/"+second.AgentID+"?force=true", alice, ""); code != 200 || !g.WorkspaceRemoved {
		t.Fatalf("remove the last: %d %s", code, raw)
	}
	if code, _, _ := s.adhoc("GET", adhocPath+"/red-fox", alice, ""); code != 404 {
		t.Fatalf("a removed agent: %d", code)
	}
}

func TestOnlyAPersonsOwnSignInLeadsAdhocAgents(t *testing.T) {
	s := startAdhoc(t)
	code, a, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"fox"}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	routes := []struct{ method, path string }{{"GET", adhocPath}, {"POST", adhocPath}, {"GET", adhocPath + "/" + a.AgentID},
		{"POST", adhocPath + "/" + a.AgentID + "/start"}, {"POST", adhocPath + "/" + a.AgentID + "/stop"}, {"DELETE", adhocPath + "/" + a.AgentID}}
	mint := func(claims map[string]any, roles ...string) string { return s.idp.MintWith(t, claims, roles...) }
	for name, bearer := range map[string]string{
		"a browser session":     mint(map[string]any{"sub": "alice"}, api.Admin),
		"a browser credential":  mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin),
		"an agent of alice":     s.signedIn("alice", map[string]any{"context_kind": "workspace"}),
		"the desk of alice":     s.signedIn("alice", map[string]any{"context_kind": "desk"}),
		"a delegate":            s.signedIn("alice", map[string]any{"act": map[string]any{"sub": "qits-projects"}}),
		"the platform":          mint(map[string]any{"sub": "alice", "credential_type": "cli"}, api.System),
		"the platform as admin": mint(map[string]any{"sub": "alice", "credential_type": "cli"}, api.Admin, api.System),
		"nobody by name":        s.signedIn(" "),
	} {
		for _, r := range routes {
			code, v, raw := s.adhoc(r.method, r.path, bearer, `{"projectId":"qits"}`)
			if code != http.StatusForbidden || v.Code != "ADHOC_PERSON_ONLY" {
				t.Errorf("%s, %s %s: %d %s", name, r.method, r.path, code, raw)
			}
		}
	}
	// Another person may not touch it.
	for _, r := range routes[2:] {
		code, v, raw := s.adhoc(r.method, r.path+"?force=true", s.signedIn("bob"), "")
		if code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
			t.Errorf("bob, %s %s: %d %s", r.method, r.path, code, raw)
		}
	}
	// Nor may anybody stop or remove it on the agents' own API.
	for _, verb := range []string{"stop", "restart", "interrupt", "discard", "renew-token"} {
		code, v, raw := s.adhoc("POST", "/workspaces/api/agents/"+a.AgentID+"/"+verb, s.bearer, `{"force":true}`)
		if code != http.StatusConflict || v.Code != agents.CodeAdhocAgent {
			t.Errorf("%s: %d %s", verb, code, raw)
		}
	}
	// Only its leader and the platform prompt it.
	prompt := "/workspaces/api/agents/" + a.AgentID + "/prompt"
	for name, bearer := range map[string]string{
		"another admin":     s.bearer,
		"bob":               s.signedIn("bob"),
		"an agent of alice": s.signedIn("alice", map[string]any{"context_kind": "workspace"}),
		"the desk of alice": s.signedIn("alice", map[string]any{"context_kind": "desk"}),
		"a delegate":        s.signedIn("alice", map[string]any{"act": map[string]any{"sub": "qits-projects"}}),
	} {
		code, v, raw := s.adhoc("POST", prompt, bearer, `{"text":"do this"}`)
		if code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
			t.Errorf("%s prompts: %d %s", name, code, raw)
		}
	}
	got, err := s.q.GetAgent(t.Context(), mustUUID(a.AgentID))
	if err != nil || got.PendingText != nil {
		t.Fatalf("a refused prompt waits: %v %v", got.PendingText, err)
	}
	for name, bearer := range map[string]string{
		"alice":              s.signedIn("alice"),
		"alice in a browser": mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin),
		"the platform":       mint(map[string]any{"sub": "qits-projects"}, api.System),
	} {
		if code, _, raw := s.adhoc("POST", prompt, bearer, `{"text":"do this"}`); code != http.StatusOK {
			t.Errorf("%s prompts: %d %s", name, code, raw)
		}
	}
	got, err = s.q.GetAgent(t.Context(), mustUUID(a.AgentID))
	if err != nil || got.State != store.AgentActive || got.RunState != store.RunRunning {
		t.Fatalf("row %+v %v", got, err)
	}
}

func TestBadAdhocInput(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	for body, want := range map[string]int{
		`{`:                                   400,
		`{}`:                                  400,
		`{"projectId":"qits","harness":"X"}`:  400,
		`{"projectId":"qits","name":"No No"}`: 400,
		`{"projectId":"nowhere"}`:             404,
		`{"projectId":"qits","workId":"a/b"}`: 404,
		`{"projectId":"qits","workId":"q-1"}`: 404,
		`{"projectId":"qits","workspaceId":"ws-99"}`: 404,
	} {
		if code, _, raw := s.adhoc("POST", adhocPath, alice, body); code != want {
			t.Errorf("%s: %d %s, want %d", body, code, raw, want)
		}
	}
}
