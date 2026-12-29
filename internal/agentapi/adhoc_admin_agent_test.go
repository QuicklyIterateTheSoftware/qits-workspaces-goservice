package agentapi_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An admin agent uses the ad-hoc agents of its own workspace as its person may (qits-5614).

// adhocAgent creates an agent as bearer and gives its token the subject tok-<name>.
func (s *server) adhocAgent(bearer, name, workspace string, admin bool) adhocView {
	s.t.Helper()
	code, a, raw := s.adhoc("POST", adhocPath, bearer, fmt.Sprintf(`{"projectId":"qits","name":%q,"workspaceId":%q,"admin":%v}`, name, workspace, admin))
	if code != 200 {
		s.t.Fatalf("create %s: %d %s", name, code, raw)
	}
	s.exec("update agent_worktree set commissioned_token_subject = $2 where id = $1", a.AgentID, "tok-"+name)
	return a
}

// ofAgent is the token of the agent called name.
func (s *server) ofAgent(name, kind string, more map[string]any, roles ...string) string {
	claims := map[string]any{"sub": "tok-" + name, "context_kind": kind, "project": projectID}
	for k, v := range more {
		claims[k] = v
	}
	return s.idp.MintWith(s.t, claims, roles...)
}

func (s *server) ofAdminAgent(name string) string {
	return s.ofAgent(name, "workspace-admin", nil, api.Agent, api.AdminAgent)
}

func (s *server) startedBy(id string) string {
	s.t.Helper()
	row, err := s.q.GetAgent(s.t.Context(), mustUUID(id))
	if err != nil || row.StartedBy == nil {
		s.t.Fatalf("started by %v %v", row.StartedBy, err)
	}
	return *row.StartedBy
}

func TestAnAdminAgentUsesTheAgentsOfItsWorkspace(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	boss := s.adhocAgent(alice, "boss", "", true)
	other := s.adhocAgent(alice, "elsewhere", "", false)
	if got := s.startedBy(boss.AgentID); got != "alice" {
		t.Errorf("a person's agent was started by %q", got)
	}
	bearer := s.ofAdminAgent("boss")
	s.userAgent = "curl/8" // it claims no lease, so no version of the CLI is too old

	for _, admin := range []bool{true, false} {
		name := fmt.Sprintf("probe-%v", admin)
		code, a, raw := s.adhoc("POST", adhocPath, bearer, fmt.Sprintf(`{"projectId":"qits","name":%q,"admin":%v}`, name, admin))
		if code != 200 || a.Admin != admin || a.Workspace.ID != boss.Workspace.ID || a.Leader != "alice" ||
			!strings.Contains(raw, `"startedBy":"agent:`+boss.AgentID+`"`) {
			t.Fatalf("create: %d %s", code, raw)
		}
		if code, _, raw := s.adhoc("GET", "/workspaces/api/agents/"+a.AgentID, alice, ""); code != 200 || !strings.Contains(raw, `"startedBy":"agent:`+boss.AgentID+`"`) {
			t.Errorf("who started it: %d %s", code, raw)
		}
		if code, l, raw := s.adhoc("GET", adhocPath, bearer, ""); code != 200 || len(l.Agents) != 2 {
			t.Errorf("list: %d %s", code, raw)
		}
		one := adhocPath + "/" + name
		for _, c := range []struct{ method, path, body, state string }{
			{"GET", one, "", "RUNNING"},
			{"POST", "/workspaces/api/agents/" + a.AgentID + "/prompt", `{"text":"hi"}`, ""},
			{"POST", one + "/stop", "", "STOPPED"},
			{"POST", one + "/start", "", "RUNNING"},
			{"DELETE", one + "/removal", "", "RUNNING"},
			{"DELETE", one + "?force=true", "", ""},
		} {
			code, v, raw := s.adhoc(c.method, c.path, bearer, c.body)
			if code != 200 || v.RunState != c.state && c.state != "" || v.WorkspaceRemoved {
				t.Fatalf("%s %s: %d %s", c.method, c.path, code, raw)
			}
		}
	}

	// It may have an agent resolve its work before the removal (qits-5852); here nothing was started, so nothing is left.
	if code, _, raw := s.adhoc("POST", adhocPath, bearer, `{"projectId":"qits","name":"asked"}`); code != 200 {
		t.Fatalf("create: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath+"/asked/removal", bearer, ""); code != 200 || !strings.Contains(raw, `"workspaceRemoved":false`) {
		t.Errorf("an asked removal: %d %s", code, raw)
	}

	// Its own workspace may be named; no other, by whoever leads it.
	if code, a, raw := s.adhoc("POST", adhocPath, bearer, fmt.Sprintf(`{"projectId":"qits","name":"named","workspaceId":%q}`, boss.Workspace.WorkspaceID)); code != 200 {
		t.Errorf("its own workspace: %d %s", code, raw)
	} else if code, _, raw := s.adhoc("DELETE", adhocPath+"/"+a.AgentID+"?force=true", alice, ""); code != 200 {
		t.Errorf("the person removes what an agent started: %d %s", code, raw)
	}
	bobs := s.adhocAgent(s.signedInNew("bob"), "bobs", "", false)
	for ws, want := range map[string]string{other.Workspace.WorkspaceID: agents.CodeAdhocOtherWorkspace, bobs.Workspace.WorkspaceID: agents.CodeAdhocNotLeader} {
		if code, v, raw := s.adhoc("POST", adhocPath, bearer, fmt.Sprintf(`{"projectId":"qits","workspaceId":%q}`, ws)); code != http.StatusForbidden || v.Code != want {
			t.Errorf("another workspace: %d %s", code, raw)
		}
	}
	// Not itself.
	for _, c := range [][2]string{{"POST", "/start"}, {"POST", "/stop"}, {"DELETE", "?force=true"}, {"POST", "/removal"}, {"DELETE", "/removal"}} {
		if code, v, raw := s.adhoc(c[0], adhocPath+"/boss"+c[1], bearer, ""); code != http.StatusConflict || v.Code != agents.CodeAdhocItself {
			t.Errorf("itself, %s: %d %s", c, code, raw)
		}
	}
	if code, v, raw := s.adhoc("POST", "/workspaces/api/agents/"+boss.AgentID+"/prompt", bearer, `{"text":"hi"}`); code != http.StatusForbidden || v.Code != agents.CodeAdhocNotLeader {
		t.Errorf("it prompts itself: %d %s", code, raw)
	}
	// The machine's side stays the person's.
	const lease = "/workspaces/api/adhoc/leases/"
	if _, err := s.q.InsertAdhocLease(t.Context(), store.InsertAdhocLeaseParams{ID: mustUUID(*boss.Workspace.LeaseID), WorkspaceID: boss.Workspace.ID,
		Holder: "alice", Spec: []byte(`{}`), RequestedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		adhocPath + "/boss/replace?force=true":      "",
		lease + *boss.Workspace.LeaseID + "/claim":  `{"claimant":"cli-1","host":"laptop"}`,
		lease + *boss.Workspace.LeaseID + "/report": `{"claimant":"cli-1","state":"RUNNING"}`,
		lease + "removed":                           `{"claimant":"cli-1","leaseIds":[]}`,
	} {
		if code, _, raw := s.adhoc("POST", path, bearer, body); code != http.StatusForbidden {
			t.Errorf("%s: %d %s", path, code, raw)
		}
	}
	if row, err := s.q.GetAgent(t.Context(), mustUUID(boss.AgentID)); err != nil || row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateRunning.String() {
		t.Errorf("the admin agent itself: %+v %v", row, err)
	}
}

// signedInNew is signedIn after a test sent the User-Agent of no CLI.
func (s *server) signedInNew(sub string) string {
	s.userAgent = ""
	return s.signedIn(sub)
}

// Every other role is refused each of the calls and the prompt.
func TestNobodyElseUsesAdhocAgentsAsAnAdminAgent(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	boss := s.adhocAgent(alice, "boss", "", true)
	ws := boss.Workspace.WorkspaceID
	target := s.adhocAgent(alice, "target", ws, false)
	s.adhocAgent(alice, "plain", ws, false)
	s.adhocAgent(alice, "apart", "", true)
	s.adhocAgent(s.signedIn("bob"), "bobs", "", true)
	s.adhocAgent(alice, "gone", ws, true)
	if code, _, raw := s.adhoc("DELETE", adhocPath+"/gone?force=true", alice, ""); code != 200 {
		t.Fatalf("remove: %d %s", code, raw)
	}

	admin := []string{api.Agent, api.AdminAgent}
	const personOnly = "ADHOC_PERSON_ONLY"
	for name, c := range map[string]struct {
		bearer, code, prompt string
		own                  bool // it has a workspace of its own, so it may create and list there
	}{
		"an admin agent of another workspace, of the same person": {s.ofAdminAgent("apart"), agents.CodeAdhocOtherWorkspace, agents.CodeAdhocNotLeader, true},
		"an admin agent of another person":                        {s.ofAdminAgent("bobs"), agents.CodeAdhocNotLeader, agents.CodeAdhocNotLeader, true},
		"an ordinary agent of the workspace":                      {s.ofAgent("plain", "workspace", nil, api.Agent), "", "", false},
		"an ordinary agent that has the kind and the role":        {s.ofAgent("plain", "workspace-admin", nil, admin...), personOnly, agents.CodeAdhocNotLeader, false},
		"a worker":                             {s.ofAgent("worker-1", "project-agent", nil, api.Agent), "", "", false},
		"the desk":                             {s.ofAgent("desk", "desk-delivery", nil, api.Agent, api.Desk), personOnly, agents.CodeAdhocNotLeader, false},
		"the desk with qits:desk-admin":        {s.ofAgent("desk", "desk-delivery", nil, api.Agent, api.Desk, api.DeskAdmin), personOnly, agents.CodeAdhocNotLeader, false},
		"a delegate of the admin agent":        {s.ofAgent("boss", "workspace-admin", map[string]any{"act": map[string]any{"sub": "qits-mcp"}}, admin...), personOnly, agents.CodeAdhocNotLeader, false},
		"the admin agent without its role":     {s.ofAgent("boss", "workspace-admin", nil, api.Agent, api.Desk), personOnly, agents.CodeAdhocNotLeader, false},
		"the admin agent with another kind":    {s.ofAgent("boss", "workspace", nil, admin...), personOnly, agents.CodeAdhocNotLeader, false},
		"a removed admin agent":                {s.ofAdminAgent("gone"), personOnly, agents.CodeAdhocNotLeader, false},
		"the role without an agent":            {s.ofAdminAgent("nobody"), personOnly, agents.CodeAdhocNotLeader, false},
		"the claim agent_id of an admin agent": {s.ofAgent("nobody", "workspace-admin", map[string]any{"agent_id": boss.AgentID, "agent": boss.AgentID}, admin...), personOnly, agents.CodeAdhocNotLeader, false},
	} {
		t.Run(name, func(t *testing.T) {
			one := adhocPath + "/" + target.AgentID
			calls := []struct{ method, path, body, code string }{
				{"POST", adhocPath, fmt.Sprintf(`{"projectId":"qits","workspaceId":%q}`, ws), c.code},
				{"GET", one, "", c.code}, {"POST", one + "/start", "", c.code}, {"POST", one + "/stop", "", c.code},
				{"DELETE", one + "?force=true", "", c.code},
				{"POST", one + "/removal", "", c.code}, {"DELETE", one + "/removal", "", c.code},
				{"POST", "/workspaces/api/agents/" + target.AgentID + "/prompt", `{"text":"hi"}`, c.prompt},
			}
			if !c.own {
				calls = append(calls, struct{ method, path, body, code string }{"GET", adhocPath, "", c.code},
					struct{ method, path, body, code string }{"POST", adhocPath, `{"projectId":"qits"}`, c.code})
			} else if code, l, raw := s.adhoc("GET", adhocPath, c.bearer, ""); code != 200 || len(l.Agents) != 1 || l.Agents[0].AgentID == target.AgentID {
				t.Errorf("list: %d %s", code, raw)
			}
			for _, r := range calls {
				if code, v, raw := s.adhoc(r.method, r.path, c.bearer, r.body); code != http.StatusForbidden || v.Code != r.code {
					t.Errorf("%s %s: %d %s, want %q", r.method, r.path, code, raw, r.code)
				}
			}
		})
	}
	row, err := s.q.GetAgent(t.Context(), mustUUID(target.AgentID))
	if err != nil || row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateRunning.String() || row.PendingText != nil {
		t.Errorf("a refused call changed it: %+v %v", row, err)
	}
	if live, err := s.q.ListLiveAgentsByWorkspace(t.Context(), boss.Workspace.ID); err != nil || len(live) != 3 {
		t.Errorf("%d agents, %v", len(live), err)
	}
}

func TestAnAdminAgentAddsNoneToTenAgents(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	boss := s.adhocAgent(alice, "boss", "", true)
	bearer := s.ofAdminAgent("boss")
	for n := 2; n <= 10; n++ {
		if code, _, raw := s.adhoc("POST", adhocPath, bearer, `{"projectId":"qits"}`); code != 200 {
			t.Fatalf("agent %d: %d %s", n, code, raw)
		}
	}
	if code, v, raw := s.adhoc("POST", adhocPath, bearer, `{"projectId":"qits"}`); code != http.StatusConflict || v.Code != agents.CodeAdhocWorkspaceFull {
		t.Errorf("the eleventh: %d %s", code, raw)
	}
	if code, _, raw := s.adhoc("POST", adhocPath, alice, fmt.Sprintf(`{"projectId":"qits","workspaceId":%q}`, boss.Workspace.WorkspaceID)); code != 200 {
		t.Errorf("the person's eleventh: %d %s", code, raw)
	}
}

// What needs a lease is the person's to start: only their CLI claims one.
func TestAnAdminAgentStartsNothingInAStoppedWorkspace(t *testing.T) {
	s := startAdhoc(t)
	alice := s.signedIn("alice")
	boss := s.adhocAgent(alice, "boss", "", true)
	s.adhocAgent(alice, "fox", boss.Workspace.WorkspaceID, false)
	for _, name := range []string{"boss", "fox"} {
		if code, _, raw := s.adhoc("POST", adhocPath+"/"+name+"/stop", alice, ""); code != 200 {
			t.Fatalf("stop: %d %s", code, raw)
		}
	}
	s.exec("update workspace set runtime_status = 'STOPPED', lease_id = null where id = $1", boss.Workspace.ID)
	for path, body := range map[string]string{adhocPath: `{"projectId":"qits"}`, adhocPath + "/fox/start": ""} {
		if code, v, raw := s.adhoc("POST", path, s.ofAdminAgent("boss"), body); code != http.StatusConflict || v.Code != agents.CodeAdhocWorkspaceStopped {
			t.Errorf("%s: %d %s", path, code, raw)
		}
	}
}
