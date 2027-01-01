package agentapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const adhocPath = "/workspaces/api/adhoc/agents"

func startAdhoc(t *testing.T) *server {
	s := start(t)
	s.items.decls = []agents.ProjectDecl{{Slug: "qits", Name: "Qits"}}
	s.items.repos = []lifecycle.Repository{{ID: wrapperRepo, Name: "qits-qits"}}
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
	Admin            bool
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

	// It runs, but not with this command (qits-5470).
	if code, g, raw := s.adhoc("POST", adhocPath+"/red-fox/stop?command=another", alice, ""); code != 409 || g.Code != agents.CodeAdhocOtherRun {
		t.Fatalf("stop of another run: %d %s", code, raw)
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
	// What was no true before the API was generated is none now (qits-4859).
	for _, word := range []string{"tRuE", "%20true", "yes", "on"} {
		if code, _, raw := s.adhoc("DELETE", adhocPath+"/red-fox?force="+word, alice, ""); code != 400 {
			t.Fatalf("force=%s: %d %s", word, code, raw)
		}
	}
	// A replace takes force too, and a daemon that is not outdated is refused all the same.
	if code, _, raw := s.adhoc("POST", adhocPath+"/red-fox/replace?force=maybe", alice, ""); code != 400 {
		t.Fatalf("replace force=maybe: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/red-fox/replace?force=true", alice, ""); code != 409 || v.Code != "ADHOC_DAEMON_CURRENT" {
		t.Fatalf("replace force=true: %d %s", code, raw)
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
			if strings.HasPrefix(name, "a browser") && (r.method == "DELETE" || strings.HasSuffix(r.path, "/stop")) {
				continue // TestTheLeaderStopsAndRemovesInTheBrowser
			}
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
	for _, verb := range []string{"stop", "restart", "interrupt", "discard"} {
		code, v, raw := s.adhoc("POST", "/workspaces/api/agents/"+a.AgentID+"/"+verb, s.bearer, `{"force":true}`)
		if code != http.StatusConflict || v.Code != agents.CodeAdhocAgent {
			t.Errorf("%s: %d %s", verb, code, raw)
		}
	}
	// Its token is renewed as any other agent's.
	if code, _, raw := s.adhoc("POST", "/workspaces/api/agents/"+a.AgentID+"/renew-token", s.bearer, `{"force":true}`); code != http.StatusOK {
		t.Errorf("an admin renews: %d %s", code, raw)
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
	if err != nil || got.State != apigen.AgentStateActive.String() || got.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("row %+v %v", got, err)
	}
}

// Their agent resolves its work before its removal; a message of the leader calls that off, the platform's does not
// (qits-5852).
func TestTheLeaderAsksForARemovalAndWritesToTheAgent(t *testing.T) {
	s := startAdhoc(t)
	mint := func(claims map[string]any, roles ...string) string { return s.idp.MintWith(t, claims, roles...) }
	_, a, _ := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"fox"}`)
	removal := adhocPath + "/fox/removal"
	for _, verb := range []string{"POST", "DELETE"} {
		if code, v, raw := s.adhoc(verb, adhocPath+"/"+a.AgentID+"/removal", s.signedIn("bob"), ""); code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
			t.Errorf("bob: %s %d %s", verb, code, raw)
		}
		if code, _, raw := s.adhoc(verb, removal, s.signedIn("alice", map[string]any{"context_kind": "workspace"}), ""); code != http.StatusForbidden {
			t.Errorf("an agent of alice: %s %d %s", verb, code, raw)
		}
	}
	asked := func() bool {
		row, err := s.q.GetAgent(t.Context(), mustUUID(a.AgentID))
		if err != nil {
			t.Fatal(err)
		}
		return row.RemovalAskedAt != nil
	}
	ask := func() {
		now, by, prompt := time.Now(), "alice", "resolve it"
		if err := s.q.SetAdhocRemoval(t.Context(), store.SetAdhocRemovalParams{ID: mustUUID(a.AgentID), AskedAt: &now, AskedBy: &by, Prompt: &prompt}); err != nil {
			t.Fatal(err)
		}
	}
	prompt := "/workspaces/api/agents/" + a.AgentID + "/prompt"
	ask()
	if code, _, raw := s.adhoc("POST", prompt, mint(map[string]any{"sub": "qits-projects"}, api.System), `{"text":"a notice"}`); code != http.StatusOK || !asked() {
		t.Fatalf("the platform's message: %d %s, asked %v", code, raw, asked())
	}
	if code, _, raw := s.adhoc("POST", prompt, mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin), `{"text":"wait"}`); code != http.StatusOK || asked() {
		t.Fatalf("alice's message: %d %s, asked %v", code, raw, asked())
	}
	ask()
	if code, _, raw := s.adhoc("DELETE", removal, mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin), ""); code != http.StatusOK || asked() {
		t.Fatalf("alice keeps it in the browser: %d %s, asked %v", code, raw, asked())
	}
	// Nothing was started there, so nothing is left.
	if code, _, raw := s.adhoc("POST", removal, s.signedIn("alice"), ""); code != http.StatusOK || !strings.Contains(raw, `"workspaceRemoved":true`) {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestTheLeaderStopsAndRemovesInTheBrowser(t *testing.T) {
	s := startAdhoc(t)
	code, a, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"fox"}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	one := adhocPath + "/" + a.AgentID
	browser := func(sub string) string { return s.idp.MintWith(t, map[string]any{"sub": sub}, api.Admin) }
	for _, r := range []struct{ method, path string }{{"POST", one + "/stop"}, {"DELETE", one + "?force=true"}} {
		if code, v, raw := s.adhoc(r.method, r.path, browser("bob"), ""); code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
			t.Errorf("bob, %s %s: %d %s", r.method, r.path, code, raw)
		}
	}
	if code, g, raw := s.adhoc("POST", one+"/stop", browser("alice"), ""); code != 200 || g.RunState != "STOPPED" {
		t.Fatalf("stop: %d %s", code, raw)
	}
	if code, g, raw := s.adhoc("DELETE", one+"?force=true", browser("alice"), ""); code != 200 || !g.WorkspaceRemoved {
		t.Fatalf("remove: %d %s", code, raw)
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

func TestOnlyAPersonWithAdminGetsAnAdminAgent(t *testing.T) {
	s := startAdhoc(t)
	const body = `{"projectId":"qits","name":"fox","admin":true}`
	person := func(roles ...string) string {
		return s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, roles...)
	}
	of := func(kind string, roles ...string) string {
		return s.idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": kind, "project": projectID}, roles...)
	}
	for name, c := range map[string]struct{ bearer, code string }{
		"a person without qits:admin":     {person(api.Desk, api.DeskAdmin), "ADHOC_ADMIN_ONLY"},
		"a person with the agents' role":  {person(api.AdminAgent), "ADHOC_ADMIN_ONLY"},
		"an admin agent":                  {of("workspace-admin", api.Agent, api.AdminAgent), "ADHOC_PERSON_ONLY"},
		"a desk":                          {of("desk-delivery", api.Agent, api.Desk, api.DeskAdmin), "ADHOC_PERSON_ONLY"},
		"an agent with a person's claims": {s.signedIn("alice", map[string]any{"context_kind": "workspace"}), "ADHOC_PERSON_ONLY"},
		"a delegate of the person":        {s.signedIn("alice", map[string]any{"act": map[string]any{"sub": "qits-mcp"}}), "ADHOC_PERSON_ONLY"},
		"no sign-in of the CLI":           {s.bearer, "ADHOC_PERSON_ONLY"},
		"the platform":                    {s.idp.MintWith(t, map[string]any{"sub": "qits-projects"}, api.System, api.Admin), "ADHOC_PERSON_ONLY"},
		"an agent":                        {of("workspace", api.Agent), ""}, // the route's own role check
	} {
		if code, v, raw := s.adhoc("POST", adhocPath, c.bearer, body); code != http.StatusForbidden || v.Code != c.code {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	alice := s.signedIn("alice")
	if code, l, raw := s.adhoc("GET", adhocPath, alice, ""); code != 200 || len(l.Agents) != 0 {
		t.Fatalf("a refused agent is there: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","admin":"yes"}`); code != http.StatusBadRequest {
		t.Errorf("no boolean: %d %s", code, raw)
	}
	// Without the admin role a person still gets an ordinary agent.
	if code, v, raw := s.adhoc("POST", adhocPath, person(api.Desk), `{"projectId":"qits","name":"owl","admin":false}`); code != 200 || v.Admin {
		t.Errorf("an ordinary agent: %d %s", code, raw)
	}
	code, fox, raw := s.adhoc("POST", adhocPath, alice, body)
	if code != 200 || !fox.Admin {
		t.Fatalf("an admin's: %d %s", code, raw)
	}
	for _, path := range []string{adhocPath + "/fox", "/workspaces/api/agents/" + fox.AgentID} {
		if code, v, raw := s.adhoc("GET", path, alice, ""); code != 200 || !v.Admin {
			t.Errorf("%s: %d %s", path, code, raw)
		}
	}
}

// A leader who lost qits:admin neither starts nor prompts their admin agent;
// they still see, stop and delete it, and use their other agents.
func TestALeaderWithoutAdminDoesNotUseTheirAdminAgent(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	demoted := s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, api.AdminAgent)
	code, fox, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"fox","admin":true}`)
	if code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	code, owl, raw := s.adhoc("POST", adhocPath, demoted, `{"projectId":"qits","name":"owl"}`)
	if code != 200 {
		t.Fatalf("an ordinary one: %d %s", code, raw)
	}
	prompt := func(id string) string { return "/workspaces/api/agents/" + id + "/prompt" }
	for _, path := range []string{adhocPath + "/fox/start", adhocPath + "/fox/replace", prompt(fox.AgentID)} {
		if code, v, raw := s.adhoc("POST", path, demoted, `{"text":"hi"}`); code != http.StatusForbidden || v.Code != "ADHOC_ADMIN_ONLY" {
			t.Errorf("%s without qits:admin: %d %s", path, code, raw)
		}
		if _, v, raw := s.adhoc("POST", path, alice, `{"text":"hi"}`); v.Code == "ADHOC_ADMIN_ONLY" {
			t.Errorf("%s with qits:admin: %s", path, raw)
		}
	}
	for _, path := range []string{adhocPath + "/owl/start", prompt(owl.AgentID)} {
		if code, v, raw := s.adhoc("POST", path, demoted, `{"text":"hi"}`); code == http.StatusForbidden {
			t.Errorf("%s, an ordinary agent: %s %s", path, v.Code, raw)
		}
	}
	for _, c := range []struct{ method, path string }{{"GET", "/fox"}, {"POST", "/fox/stop"}, {"DELETE", "/fox?force=true"}} {
		if code, _, raw := s.adhoc(c.method, adhocPath+c.path, demoted, ""); code != 200 {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, raw)
		}
	}
}

// No later call makes an agent an admin agent.
func TestAnAgentNeverBecomesAnAdminAgent(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	code, a, raw := s.adhoc("POST", adhocPath, alice, `{"projectId":"qits","name":"fox"}`)
	if code != 200 || a.Admin {
		t.Fatalf("create: %d %s", code, raw)
	}
	const admin = `{"admin":true,"adminAgent":true,"admin_agent":true,"text":"hi"}`
	for _, r := range []struct{ method, path string }{{"POST", adhocPath + "/fox/stop"}, {"POST", adhocPath + "/fox/start"},
		{"POST", adhocPath + "/fox/replace"}, {"POST", "/workspaces/api/agents/" + a.AgentID + "/prompt"},
		{"POST", "/workspaces/api/agents/" + a.AgentID + "/renew-token"}} {
		s.adhoc(r.method, r.path+"?admin=true", alice, admin)
		if row, err := s.q.GetAgent(t.Context(), mustUUID(a.AgentID)); err != nil || row.AdminAgent {
			t.Errorf("%s: %v %v", r.path, row.AdminAgent, err)
		}
	}
	if w, err := s.q.GetWorkspace(t.Context(), a.Workspace.ID); err != nil || w.AdminAgents {
		t.Errorf("its workspace: %v %v", w.AdminAgents, err)
	}
}

// commissions are the tests' tokens, but an agent's own is commissioned by the
// service's client at an idp of the test, which keeps the kinds asked for.
type commissions struct {
	fakeTokens
	client *lifecycle.TokenClient
	mu     sync.Mutex
	kinds  []string
}

func (c *commissions) CommissionAgent(ctx context.Context, agentID, projectID string, refs []string, admin bool, userID string) (lifecycle.Token, error) {
	return c.client.CommissionAgent(ctx, agentID, projectID, refs, admin, userID)
}

// asked are the kinds asked for since the last call.
func (c *commissions) asked() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.kinds
	c.kinds = nil
	return out
}

func (s *server) commissions() *commissions {
	c := &commissions{}
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ ContextKind, ContextID string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != http.MethodPost || r.URL.Path != "/idp/api/tokens" {
			s.t.Errorf("the idp is asked %s %s: %v", r.Method, r.URL.Path, err)
		}
		c.mu.Lock()
		c.kinds = append(c.kinds, body.ContextKind)
		c.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"tokenId": "tok-" + body.ContextID, "token": "v", "subject": "tok-" + body.ContextID})
	}))
	s.t.Cleanup(idp.Close)
	c.client = &lifecycle.TokenClient{IdpURL: idp.URL + "/idp", HTTP: idp.Client()}
	s.svc.Tokens = c
	return c
}

// A stopped agent comes back as what it was made: an admin agent is one, and
// its new token is of the kind that holds the role; an ordinary one is not.
func TestARestoredAgentIsWhatItWasMade(t *testing.T) {
	for admin, kind := range map[bool]string{true: "workspace-admin", false: "workspace"} {
		t.Run(kind, func(t *testing.T) {
			s := startAdhoc(t)
			tokens, alice := s.commissions(), s.signedIn("alice")
			code, a, raw := s.adhoc("POST", adhocPath, alice, fmt.Sprintf(`{"projectId":"qits","name":"fox","admin":%v}`, admin))
			if asked := tokens.asked(); code != 200 || a.Admin != admin || !slices.Equal(asked, []string{kind}) {
				t.Fatalf("create: %d %s, tokens %v", code, raw, asked)
			}
			code, a, raw = s.adhoc("POST", adhocPath+"/fox/stop", alice, "")
			if code != 200 || a.Admin != admin || a.RunState != "STOPPED" {
				t.Fatalf("stop: %d %s", code, raw)
			}
			// A stop keeps the token; without one the restore asks for a new one.
			s.exec("update agent_worktree set commissioned_token = null, commissioned_token_id = null, commissioned_token_subject = null where id = $1", a.AgentID)
			tokens.asked()
			code, a, raw = s.adhoc("POST", adhocPath+"/fox/start", alice, "")
			if asked := tokens.asked(); code != 200 || a.Admin != admin || a.RunState != "RUNNING" || !slices.Equal(asked, []string{kind}) {
				t.Fatalf("restore: %d %s, tokens %v", code, raw, asked)
			}
		})
	}
}

// A CLI that would claim at qits-system starts nothing, and still sees, stops and removes what is there.
func TestAnOldCLIStartsNothing(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	const body = `{"projectId":"qits","name":"fox"}`
	for _, current := range []string{"qits/2026.1226.21308", "qits/2026.1226.100000", "qits/2027.101.5", "qits/dev", "qits/unknown", "qits/2025.x.1", "qits/2026.1226"} {
		s.userAgent = current
		if code, _, raw := s.adhoc("POST", adhocPath+"/fox/start", alice, ""); code != 404 {
			t.Errorf("%s: %d %s", current, code, raw)
		}
	}
	s.userAgent = ""
	if code, _, raw := s.adhoc("POST", adhocPath, alice, body); code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	for _, old := range []string{"Go-http-client/1.1", "Go-http-client/2.0", "qits/2026.1226.21307", "qits/2026.1225.235959", "qits/2026.930.235959", "qits/2025.1231.235959"} {
		s.userAgent = old
		for _, path := range []string{"", "/fox/start", "/fox/replace"} {
			if code, v, raw := s.adhoc("POST", adhocPath+path, alice, strings.Replace(body, "fox", "owl", 1)); code != 426 || v.Code != "CLI_TOO_OLD" || !strings.Contains(v.Message, "`qits update`") {
				t.Errorf("%s %q: %d %s", old, path, code, raw)
			}
		}
		// Who is no person hears that first.
		if code, v, _ := s.adhoc("POST", adhocPath, s.bearer, body); code != 403 || v.Code != "ADHOC_PERSON_ONLY" {
			t.Errorf("%s, no person: %d %s", old, code, v.Code)
		}
	}
	if code, l, raw := s.adhoc("GET", adhocPath, alice, ""); code != 200 || len(l.Agents) != 1 {
		t.Fatalf("list: %d %s", code, raw)
	}
	for _, c := range [][2]string{{"GET", "/fox"}, {"POST", "/fox/stop"}, {"DELETE", "/fox?force=true"}} {
		if code, _, raw := s.adhoc(c[0], adhocPath+c[1], alice, ""); code != 200 {
			t.Errorf("%s: %d %s", c, code, raw)
		}
	}
}

// Only the holder's own sign-in claims a lease and reports on it: a role alone does not.
func TestOnlyItsHolderClaimsALease(t *testing.T) {
	s := start(t)
	ctx := context.Background()
	w, err := s.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: wrapperRepo, Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.q.InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: w.ID, Holder: "alice",
		Spec: []byte(`{"image":"workspace:1","env":{"QITS_TOKEN":"t"},"user":"1000"}`), RequestedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	path := "/workspaces/api/adhoc/leases/" + l.ID.String()
	const claim, report = `{"claimant":"cli-1","host":"laptop"}`, `{"claimant":"cli-1","state":"RUNNING"}`
	for who, bearer := range map[string]string{
		"another person":    s.signedIn("bob"),
		"no sign-in":        s.idp.MintWith(t, map[string]any{"sub": "alice"}, api.Admin),
		"a delegated token": s.signedIn("alice", map[string]any{"act": map[string]any{"sub": "x"}}),
		"an agent":          s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli"}, api.Agent, api.System),
	} {
		for verb, body := range map[string]string{"/claim": claim, "/report": report} {
			code, v, raw := s.adhoc("POST", path+verb, bearer, body)
			if code != 403 || v.Code != "NOT_YOUR_LEASE" && who != "an agent" {
				t.Errorf("%s %s: %d %s", who, verb, code, raw)
			}
		}
	}
	alice := s.signedIn("alice")
	for _, bad := range []string{`{}`, `{"claimant":"cli-1"}`, `nonsense`} {
		if code, _, raw := s.adhoc("POST", path+"/claim", alice, bad); code != 400 {
			t.Errorf("claim %s: %d %s", bad, code, raw)
		}
	}
	req, _ := http.NewRequest("POST", s.url+path+"/claim", strings.NewReader(claim))
	req.Header.Set("Authorization", "Bearer "+alice)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var got struct {
		Lease map[string]any
		Spec  map[string]any
	}
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil || res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" ||
		got.Lease["state"] != "GRANTED" || got.Lease["host"] != "laptop" || got.Spec["image"] != "workspace:1" || got.Lease["claimant"] != nil {
		t.Fatalf("claim: %d %v %v %v", res.StatusCode, res.Header, got.Lease, err)
	}
	for _, bad := range []string{`{"claimant":"cli-1"}`, `{"claimant":"cli-1","state":"GONE"}`, `{"state":"RUNNING"}`,
		`{"claimant":"cli-1","state":"EXITED","exitCode":3000000000}`} {
		if code, _, raw := s.adhoc("POST", path+"/report", alice, bad); code != 400 {
			t.Errorf("report %s: %d %s", bad, code, raw)
		}
	}
	if code, _, raw := s.adhoc("POST", path+"/report", alice, report); code != 200 || !strings.Contains(raw, `"state":"RUNNING"`) || strings.Contains(raw, "cli-1") {
		t.Fatalf("report: %d %s", code, raw)
	}
}

// An ad-hoc agent may be created for an item of another project (qits-5428); its own project stays its own.
func TestAnAdhocAgentIsCreatedForAnItemOfAnotherProject(t *testing.T) {
	s := startAdhoc(t)
	s.items.byID["ledger-7"] = agents.WorkItem{ID: "00000000-0000-4000-8000-0000000000d7", QualifiedID: "ledger-7", ProjectID: otherProjectID, Archetype: "TICKET"}
	code, a, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"red-fox","workId":"ledger-7"}`)
	if code != 200 || !strings.Contains(raw, `"ledger-7"`) || a.WrapperBranch != "external/red-fox" {
		t.Fatalf("create: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"owl","workId":"ledger-8"}`); code != 404 {
		t.Fatalf("an unknown item: %d %s", code, raw)
	}
}

// Only the leader's own CLI hears which workspaces the leader removed: it deletes files by that.
func TestOnlyTheLeadersCLIHearsOfARemoval(t *testing.T) {
	s := start(t)
	ctx := context.Background()
	w, err := s.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: wrapperRepo, Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.q.InsertAdhocLease(ctx, store.InsertAdhocLeaseParams{ID: uuid.New(), WorkspaceID: w.ID, Holder: "alice", Spec: []byte(`{}`), RequestedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.q.ClaimAdhocLease(ctx, store.ClaimAdhocLeaseParams{ID: l.ID, Claimant: "cli-1", Host: "laptop", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	const path = "/workspaces/api/adhoc/leases/removed"
	body := `{"claimant":"cli-1","leaseIds":["` + l.ID.String() + `"]}`
	if code, _, raw := s.adhoc("POST", path, s.signedIn("alice"), body); code != 200 || strings.TrimSpace(raw) != `{"removed":[]}` {
		t.Fatalf("it is there: %d %s", code, raw)
	}
	params, now := w.UpdateParams(), time.Now()
	params.Status, params.RemovedByLeaderAt = apigen.WorkspaceStatusAbandoned.String(), &now
	if _, err := s.q.UpdateWorkspace(ctx, params); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := s.adhoc("POST", path, s.signedIn("alice"), body); code != 200 || !strings.Contains(raw, `"workspaceId":"`+w.WorkspaceID+`"`) {
		t.Fatalf("the leader: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", path, s.signedIn("bob"), body); code != 200 || strings.Contains(raw, w.WorkspaceID) {
		t.Errorf("another person: %d %s", code, raw)
	}
	for who, bearer := range map[string]string{
		"a browser": s.idp.MintWith(t, map[string]any{"sub": "alice"}, api.Admin),
		"an agent":  s.idp.MintWith(t, map[string]any{"sub": "alice", "credential_type": "cli", "context_kind": "workspace"}, api.Agent),
	} {
		if code, _, raw := s.adhoc("POST", path, bearer, body); code != 403 {
			t.Errorf("%s: %d %s", who, code, raw)
		}
	}
	if code, _, raw := s.adhoc("POST", path, s.signedIn("alice"), `{"leaseIds":[]}`); code != 400 {
		t.Errorf("no claimant: %d %s", code, raw)
	}
}

// Browser-accessible node-placed ad-hoc agents (qits-6151): home="nodes" accepts a browser person
// with admin=false, refuses admin=true (403 ADHOC_ADMIN_ONLY), preserves CLI-only rules for
// lease-backed agents, and supports browser stop/start/remove.
func TestBrowserNodePlacedAdhocAgentAPI(t *testing.T) {
	s := startAdhoc(t)
	s.userAgent = "" // browsers do not send User-Agent: qits/...
	mint := func(claims map[string]any, roles ...string) string { return s.idp.MintWith(t, claims, roles...) }
	browserAlice := mint(map[string]any{"sub": "alice", "credential_type": "session"}, api.Admin)
	browserBob := mint(map[string]any{"sub": "bob", "credential_type": "session"}, api.Admin)

	// Browser cannot create with omitted home or home="lease".
	for _, body := range []string{`{"projectId":"qits"}`, `{"projectId":"qits","home":"lease"}`} {
		if code, v, raw := s.adhoc("POST", adhocPath, browserAlice, body); code != http.StatusForbidden || v.Code != "ADHOC_PERSON_ONLY" {
			t.Fatalf("%s from browser: %d %s", body, code, raw)
		}
	}

	// Browser (even with qits:admin) and CLI are strictly refused admin=true on home="nodes".
	if code, v, raw := s.adhoc("POST", adhocPath, browserAlice, `{"projectId":"qits","home":"nodes","admin":true}`); code != http.StatusForbidden || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("browser nodes admin=true: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","home":"nodes","admin":true}`); code != http.StatusForbidden || v.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("cli nodes admin=true: %d %s", code, raw)
	}

	// Service, delegate, workspace-agent, and admin-agent tokens cannot create home="nodes".
	for name, bearer := range map[string]string{
		"system":     mint(map[string]any{"sub": "alice"}, api.Admin, api.System),
		"delegate":   mint(map[string]any{"sub": "alice", "act": map[string]any{"sub": "qits-projects"}}, api.Admin),
		"agent":      mint(map[string]any{"sub": "alice", "context_kind": "workspace"}, api.Admin),
		"adminAgent": mint(map[string]any{"sub": "alice", "context_kind": "workspace-admin"}, "qits:admin-agent"),
	} {
		if code, v, raw := s.adhoc("POST", adhocPath, bearer, `{"projectId":"qits","home":"nodes","admin":false}`); code != http.StatusForbidden || v.Code != "ADHOC_PERSON_ONLY" {
			t.Errorf("%s home=nodes: %d %s", name, code, raw)
		}
	}

	// Browser creates a non-admin node-placed ad-hoc agent.
	code, created, raw := s.adhoc("POST", adhocPath, browserAlice, `{"projectId":"qits","name":"cloud-fox","home":"nodes","admin":false}`)
	if code != http.StatusOK || created.Name != "cloud-fox" || created.Leader != "alice" || created.Admin ||
		created.Workspace.LeaseID != nil || created.Workspace.RuntimeStatus != "PROVISIONING" {
		t.Fatalf("browser create nodes: %d %s", code, raw)
	}
	// GET /workspaces/api/agents exposes slot.Node in host.
	code, rawAgent := s.do("GET", "/workspaces/api/agents/"+created.AgentID, browserAlice, nil)
	if code != http.StatusOK || !strings.Contains(string(rawAgent), `"host":"ws-proof"`) || !strings.Contains(string(rawAgent), `"adhoc":true`) {
		t.Fatalf("agent view: %d %s", code, string(rawAgent))
	}

	// Browser can add another non-admin agent to the same node-placed workspace with home="nodes".
	code, second, raw := s.adhoc("POST", adhocPath, browserAlice, fmt.Sprintf(`{"projectId":"qits","name":"cloud-owl","home":"nodes","workspaceId":%q}`, created.Workspace.WorkspaceID))
	if code != http.StatusOK || second.Workspace.ID != created.Workspace.ID {
		t.Fatalf("second in node ws: %d %s", code, raw)
	}

	// Browser cannot place a home="nodes" agent into a local-leased workspace (409).
	s.userAgent = "qits/dev"
	code, local, raw := s.adhoc("POST", adhocPath, s.signedIn("alice"), `{"projectId":"qits","name":"local-fox"}`)
	if code != http.StatusOK {
		t.Fatalf("local create: %d %s", code, raw)
	}
	s.userAgent = ""
	if code, v, raw := s.adhoc("POST", adhocPath, browserAlice, fmt.Sprintf(`{"projectId":"qits","name":"bad-ws","home":"nodes","workspaceId":%q}`, local.Workspace.WorkspaceID)); code != http.StatusConflict || v.Code != agents.CodeAdhocOtherHome {
		t.Fatalf("nodes into local ws: %d %s", code, raw)
	}

	// Browser can stop and restart its own non-admin node-placed agent, but not Bob's and not a local-leased agent.
	if code, stopped, raw := s.adhoc("POST", adhocPath+"/"+created.AgentID+"/stop", browserAlice, ""); code != http.StatusOK || stopped.RunState != "STOPPED" {
		t.Fatalf("browser stop: %d %s", code, raw)
	}
	if code, restarted, raw := s.adhoc("POST", adhocPath+"/"+created.AgentID+"/start", browserAlice, ""); code != http.StatusOK || restarted.RunState != "RUNNING" {
		t.Fatalf("browser start node agent: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/"+created.AgentID+"/start", browserBob, ""); code != http.StatusForbidden || v.Code != "ADHOC_PERSON_ONLY" {
		t.Fatalf("bob browser start: %d %s", code, raw)
	}
	if code, v, raw := s.adhoc("POST", adhocPath+"/"+local.AgentID+"/start", browserAlice, ""); code != http.StatusForbidden || v.Code != "ADHOC_PERSON_ONLY" {
		t.Fatalf("browser start local agent: %d %s", code, raw)
	}

	// Browser removes both node-placed agents cleanly.
	if code, rm, raw := s.adhoc("DELETE", adhocPath+"/"+created.AgentID+"?force=true", browserAlice, ""); code != http.StatusOK || rm.WorkspaceRemoved {
		t.Fatalf("remove first: %d %s", code, raw)
	}
	if code, rm, raw := s.adhoc("DELETE", adhocPath+"/"+second.AgentID+"?force=true", browserAlice, ""); code != http.StatusOK || !rm.WorkspaceRemoved {
		t.Fatalf("remove last: %d %s", code, raw)
	}
}
