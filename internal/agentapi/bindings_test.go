package agentapi_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	ownProjectRefusal  = "The delivery desk may act only within its own project."
	deskPromptsRefusal = "The delivery desk may prompt only the agents of its own project."
)

func (s *server) desk(project string) string {
	return s.idp.MintWith(s.t, map[string]any{"project": project, "preferred_username": "desk"}, api.Desk)
}

func expect(t *testing.T, what string, code int, body []byte, status int, text string) {
	t.Helper()
	if code != status || !strings.Contains(string(body), text) {
		t.Fatalf("%s: %d %s, want %d with %q", what, code, body, status, text)
	}
}

// The built routes check roles as the table says: no bearer 401, a role the
// route does not name 403, and an admitted role reaches the handler.
func TestBuiltRoutesCheckTheirRoles(t *testing.T) {
	s := start(t)
	built := apitest.Served(agentapi.API{})
	stranger := s.idp.Mint(t, "qits:ci-run")
	n := 0
	for _, r := range built {
		n++
		path := strings.NewReplacer("{id}", agentActive, "{leaseId}", agentActive, "{projectId}", projectID).Replace(r.Path)
		if strings.Contains(r.Path, "/workspaces/{id}/agents") {
			path = strings.ReplaceAll(r.Path, "{id}", "1")
		}
		if code, _ := s.do(r.Method, path, "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s with no bearer: %d", r.Key(), code)
		}
		if code, _ := s.do(r.Method, path, stranger, nil); code != http.StatusForbidden {
			t.Errorf("%s as a stranger: %d", r.Key(), code)
		}
		if strings.HasPrefix(r.Path, "/workspaces/api/adhoc/leases/") {
			continue // refused by the lease (TestOnlyItsHolderClaimsALease)
		}
		if strings.HasPrefix(r.Path, "/workspaces/api/adhoc/") {
			// A stop, a removal (also an asked one), and a transition (or its targets) admit a browser session (qits-5586, qits-5852, qits-5989, qits-6212), then find no ad-hoc agent.
			want := http.StatusForbidden
			if r.Method == http.MethodDelete || strings.HasSuffix(r.Path, "/stop") || strings.HasSuffix(r.Path, "/removal") || strings.HasSuffix(r.Path, "/transition") || strings.HasSuffix(r.Path, "/transition/targets") {
				want = http.StatusNotFound
			}
			if code, _ := s.do(r.Method, path, s.bearer, []byte(`{}`)); code != want {
				t.Errorf("%s as an admin in the browser: %d, want %d", r.Key(), code, want)
			}
			continue
		}
		if strings.HasPrefix(r.Path, "/workspaces/api/projects/") {
			// The agents run on the desk's tokens: no person and no agent states them.
			for _, role := range []string{api.Admin, api.AdminAgent, api.DeskAdmin, api.Desk, api.Agent} {
				if code, _ := s.do(r.Method, path, s.idp.Mint(t, role), []byte(`{}`)); code != http.StatusForbidden {
					t.Errorf("%s with %s: %d", r.Key(), role, code)
				}
			}
			if code, body := s.do(r.Method, path, s.idp.Mint(t, api.System), []byte(`{}`)); code == http.StatusForbidden {
				t.Errorf("%s as the platform: %d %s", r.Key(), code, body)
			}
			continue
		}
		if r.Method == http.MethodPost && r.Path == "/workspaces/api/workers/memory/requests" {
			// Only live workers (qits:agent) may request memory (qits-5869).
			if code, _ := s.do(r.Method, path, s.bearer, []byte(`{}`)); code != http.StatusForbidden {
				t.Errorf("%s as an admin: %d, want 403", r.Key(), code)
			}
			continue
		}
		if code, body := s.do(r.Method, path, s.bearer, []byte(`{}`)); code == http.StatusForbidden || code == http.StatusNotImplemented ||
			code == http.StatusUnauthorized {
			t.Errorf("%s as an admin: %d %s", r.Key(), code, body)
		}
	}
	if n != 46 {
		t.Fatalf("%d built routes, want 46", n)
	}
	if len(built) != 46 {
		t.Fatalf("%d handlers", len(built))
	}
}

// A delivery desk acts on an agent only within its own project.
func TestTheDeskIsBoundToItsProjectsAgents(t *testing.T) {
	s := start(t)
	slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	other := s.desk(otherProjectID)
	for _, verb := range []string{"stop", "restart", "interrupt", "prompt", "discard", "renew-token"} {
		code, body := s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/"+verb, other, []byte(`{"text":"hi"}`))
		expect(t, "another project's desk: "+verb, code, body, http.StatusForbidden, ownProjectRefusal)
	}
	code, body := s.do(http.MethodPut, "/workspaces/api/agents/"+agentActive+"/harness-pin", other, []byte(`{"pinned":true}`))
	expect(t, "another project's desk: harness-pin", code, body, http.StatusForbidden, ownProjectRefusal)
	own := s.desk(projectID)
	code, body = s.do(http.MethodPut, "/workspaces/api/agents/"+agentActive+"/harness-pin", own, []byte(`{"pinned":true}`))
	expect(t, "its own project's desk: harness-pin", code, body, http.StatusOK, `"harnessPinned":true`)
	code, body = s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/stop", own, nil)
	expect(t, "its own project's desk", code, body, http.StatusOK, `"runState":"STOPPED"`)
	code, body = s.do(http.MethodPost, "/workspaces/api/agents/00000000-0000-4000-8000-0000000000ee/stop", other, nil)
	expect(t, "an unknown agent", code, body, http.StatusNotFound, "Agent not found")
	s.repos.Down = true
	code, body = s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/stop", own, nil)
	expect(t, "a project that cannot be read", code, body, http.StatusForbidden, ownProjectRefusal)
}

// Renewing a token takes qits:admin, qits:admin-agent, qits:desk-admin or
// qits:desk (qits-4742): neither an agent nor the platform's own system
// credential renews a token, and a desk renews only its own project's agents' tokens.
func TestOnlyAPersonRenewsAToken(t *testing.T) {
	s := start(t)
	slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	path := "/workspaces/api/agents/" + agentActive + "/renew-token"
	for _, role := range []string{api.Agent, api.System} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} { // to take one back too (qits-5534)
			if code, body := s.do(method, path, s.idp.Mint(t, role), nil); code != http.StatusForbidden {
				t.Errorf("%s %s: %d %s", method, role, code, body)
			}
		}
	}
	code, body := s.do(http.MethodDelete, path, s.desk(otherProjectID), nil)
	expect(t, "another project's desk takes it back", code, body, http.StatusForbidden, ownProjectRefusal)
	code, body = s.do(http.MethodDelete, path, s.desk(projectID), nil)
	expect(t, "nothing noted", code, body, http.StatusOK, `"agentId":"`+agentActive+`"`)
	code, body = s.do(http.MethodPost, path, s.desk(otherProjectID), []byte(`{"force":true}`))
	expect(t, "another project's desk", code, body, http.StatusForbidden, ownProjectRefusal)
	code, body = s.do(http.MethodPost, path, s.desk(projectID), nil)
	if code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Fatalf("its own project's desk: %d %s", code, body)
	}
}

// A text that cannot be an id is no item on any route that takes one.
func TestAMalformedIDIsNoItem(t *testing.T) {
	s := start(t)
	own := s.desk(projectID)
	const mine = "00000000-0000-4000-8000-0000000000db"
	for _, malformed := range []string{"../" + mine, mine + "/..", "a b", "."} {
		for _, route := range []string{"delivery", "blocked", "entity"} {
			code, out := s.do(http.MethodPost, "/workspaces/api/agent-dispatches/"+route, own, []byte(`{"workId":"`+malformed+`","text":"x","blocked":true}`))
			expect(t, route+" for "+malformed, code, out, http.StatusNotFound, "Work item not found")
		}
	}
}

// qits-3344 review, finding 2: a delivery or a mark is checked against
// every agent it can touch, OBSOLETE and REMOVED ones too; "no ACTIVE
// agent" is not "allowed".
func TestAWorkItemRouteIsCheckedAgainstEveryAgentItTouches(t *testing.T) {
	s := start(t)
	foreign := item{"00000000-0000-4000-8000-0000000000d7", "ledger-7", false, "Ledger"}
	own := s.desk(projectID)
	routes := map[string]string{
		"/workspaces/api/agent-dispatches/delivery": `{"workId":"` + foreign.id + `","text":"hi"}`,
		"/workspaces/api/agent-dispatches/blocked":  `{"workId":"` + foreign.id + `","blocked":true}`,
		"/workspaces/api/agent-dispatches/entity":   `{"workId":"` + foreign.id + `","title":"t","status":"IMPLEMENTING","blocked":false}`,
	}
	for path, body := range routes {
		code, out := s.do(http.MethodPost, path, own, []byte(body))
		if code != http.StatusOK {
			t.Fatalf("an item with no agent touches nothing: %s %d %s", path, code, out)
		}
	}
	s.agent(agentObsolete, nil, apigen.AgentStateObsolete.String(), apigen.AgentRunStateStopped.String(), foreign, otherRepo, time.Now())
	for path, body := range routes {
		code, out := s.do(http.MethodPost, path, own, []byte(body))
		expect(t, "another project's OBSOLETE agent: "+path, code, out, http.StatusForbidden, deskPromptsRefusal)
	}
	s.change(agentObsolete, func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })
	for path, body := range routes {
		code, out := s.do(http.MethodPost, path, own, []byte(body))
		expect(t, "another project's REMOVED agent: "+path, code, out, http.StatusForbidden, deskPromptsRefusal)
	}
	if a, _ := s.q.GetAgent(t.Context(), mustUUID(agentObsolete)); a.EntityBlocked != nil && *a.EntityBlocked {
		t.Fatal("the foreign agent was marked")
	}
	code, out := s.do(http.MethodPost, "/workspaces/api/agent-dispatches/blocked", s.desk(otherProjectID), []byte(routes["/workspaces/api/agent-dispatches/blocked"]))
	expect(t, "the agent's own project's desk", code, out, http.StatusOK, `"applied":false`)
}

// An agent credential has no control of its own agent: the yield is gone
// (qits-4237) and the person's controls are refused it.
func TestAnAgentHasNoControlOfItself(t *testing.T) {
	s := start(t)
	slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	self := s.idp.MintWith(t, map[string]any{"sub": contractCaller}, api.Agent)
	if code, body := s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/yield", self, nil); code != http.StatusNotFound {
		t.Fatalf("the yield answers: %d %s", code, body)
	}
	if code, _ := s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/stop", self, nil); code != http.StatusForbidden {
		t.Fatalf("an agent stopping: %d", code)
	}
}

// Nothing creates an agent for one item any more; the routes for those that still run stay (qits-5425).
func TestTheDispatchIsGone(t *testing.T) {
	s := start(t)
	body := []byte(`{"repositoryId":"` + wrapperRepo + `","wrapperBranch":"ticket/w","workId":"w"}`)
	for path, want := range map[string]int{"/workspaces/api/agent-dispatches": http.StatusNotFound, "/workspaces/api/agents": http.StatusMethodNotAllowed} {
		if code, out := s.do(http.MethodPost, path, s.bearer, body); code != want {
			t.Errorf("%s answers: %d %s", path, code, out)
		}
	}
	code, out := s.do(http.MethodPost, "/workspaces/api/agent-dispatches/blocked", s.bearer, []byte(`{"workId":"w","blocked":true}`))
	expect(t, "a mark", code, out, http.StatusOK, `"applied":false`)
}

// Bad ids and bodies are refused plainly.
func TestBadInput(t *testing.T) {
	s := start(t)
	code, body := s.do(http.MethodGet, "/workspaces/api/agents/abc", s.bearer, nil)
	expect(t, "a bad id", code, body, http.StatusNotFound, "Agent not found: abc")
	code, body = s.do(http.MethodPost, "/workspaces/api/agent-dispatches/entity", s.bearer, []byte(`{"workId":"w"}`))
	expect(t, "no blocked", code, body, http.StatusBadRequest, "blocked must not be null")
	if code, _ := s.do(http.MethodPost, "/workspaces/api/agent-dispatches/delivery", s.bearer, []byte("{")); code != http.StatusBadRequest {
		t.Fatalf("a broken body: %d", code)
	}
	if code, _ := s.do(http.MethodPost, "/workspaces/api/agent-dispatches/delivery", s.bearer, bytes.Repeat([]byte(" "), 2<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: %d", code)
	}
	if code, _ := s.do(http.MethodGet, "/workspaces/api/agents?state=GONE", s.bearer, nil); code != http.StatusNotFound {
		t.Fatalf("an unknown state: %d", code)
	}
	if code, _ := s.do(http.MethodGet, "/workspaces/api/workspaces/abc/agents", s.bearer, nil); code != http.StatusNotFound {
		t.Fatalf("a bad workspace id: %d", code)
	}
	q := "?workId=" + strings.Repeat("a,", 10)
	for range 600 {
		q += "&workId=x"
	}
	if code, _ := s.do(http.MethodGet, "/workspaces/api/agent-dispatches/references"+q, s.bearer, nil); code != http.StatusOK {
		t.Fatalf("many references: %d", code)
	}
}
