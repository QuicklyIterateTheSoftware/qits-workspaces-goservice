package agentapi_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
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
			// A stop and a removal admit a browser session (qits-5586), then find no ad-hoc agent.
			want := http.StatusForbidden
			if r.Method == http.MethodDelete || strings.HasSuffix(r.Path, "/stop") {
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
		if code, body := s.do(r.Method, path, s.bearer, []byte(`{}`)); code == http.StatusForbidden || code == http.StatusNotImplemented ||
			code == http.StatusUnauthorized {
			t.Errorf("%s as an admin: %d %s", r.Key(), code, body)
		}
	}
	if n != 31 {
		t.Fatalf("%d built routes, want 31", n)
	}
	if len(built) != 31 {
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
	own := s.desk(projectID)
	code, body := s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/stop", own, nil)
	expect(t, "its own project's desk", code, body, http.StatusOK, `"runState":"STOPPED"`)
	code, body = s.do(http.MethodPost, "/workspaces/api/agents/00000000-0000-4000-8000-0000000000ee/stop", other, nil)
	expect(t, "an unknown agent", code, body, http.StatusNotFound, "Agent not found")
	s.repos.Down = true
	code, body = s.do(http.MethodPost, "/workspaces/api/agents/"+agentActive+"/stop", own, nil)
	expect(t, "a project that cannot be read", code, body, http.StatusForbidden, ownProjectRefusal)
}

// A token renewal is a person's (qits-4742): neither an agent nor the
// platform's own system credential renews a token, and a desk renews only its
// own project's agents' tokens.
func TestOnlyAPersonRenewsAToken(t *testing.T) {
	s := start(t)
	slot := s.slot(wrapperRepo, "ws-contract", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	s.byState(agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	path := "/workspaces/api/agents/" + agentActive + "/renew-token"
	for _, role := range []string{api.Agent, api.System} {
		code, body := s.do(http.MethodPost, path, s.idp.Mint(t, role), nil)
		if code != http.StatusForbidden {
			t.Errorf("%s: %d %s", role, code, body)
		}
	}
	code, body := s.do(http.MethodPost, path, s.desk(otherProjectID), []byte(`{"force":true}`))
	expect(t, "another project's desk", code, body, http.StatusForbidden, ownProjectRefusal)
	code, body = s.do(http.MethodPost, path, s.desk(projectID), nil)
	if code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Fatalf("its own project's desk: %d %s", code, body)
	}
}

// qits-3344 review, finding 1: a dispatch is checked against what it acts
// on, not only the repository it names. A desk naming its own repository
// with another project's work id reaches nothing, and nobody reaches an
// item's agent in another repository through this one.
func TestADispatchIsCheckedAgainstTheAgentItReaches(t *testing.T) {
	s := start(t)
	foreign := item{"00000000-0000-4000-8000-0000000000d7", "ledger-7", false, "Ledger"}
	s.agent(agentQueued, nil, apigen.AgentStateActive.String(), apigen.AgentRunStateQueued.String(), foreign, otherRepo, time.Now())
	own := s.desk(projectID)
	dispatch := []byte(`{"repositoryId":"` + wrapperRepo + `","wrapperBranch":"ticket/ledger-7","workId":"` + foreign.id + `","instruction":"go"}`)
	create := []byte(`{"repositoryId":"` + wrapperRepo + `","workId":"` + foreign.id + `","entityId":"ledger-7","kind":"TICKET"}`)
	for path, body := range map[string][]byte{"/workspaces/api/agent-dispatches": dispatch, "/workspaces/api/agents": create} {
		code, out := s.do(http.MethodPost, path, own, body)
		expect(t, "a desk naming its repository and another project's item: "+path, code, out, http.StatusForbidden, deskPromptsRefusal)
		code, out = s.do(http.MethodPost, path, s.bearer, body)
		expect(t, "an admin naming another repository than the agent's: "+path, code, out, http.StatusConflict, agents.CodeOtherRepository)
	}
	if a, _ := s.q.GetAgent(t.Context(), mustUUID(agentQueued)); a.PendingText != nil {
		t.Fatal("the foreign agent heard the instruction")
	}
	// The item's own project, as qits-projects answers it, binds too.
	fresh := "00000000-0000-4000-8000-0000000000d8"
	s.items.byID[fresh] = agents.WorkItem{ID: fresh, ProjectID: otherProjectID}
	body := []byte(`{"repositoryId":"` + wrapperRepo + `","wrapperBranch":"ticket/x-8","workId":"` + fresh + `"}`)
	code, out := s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, body)
	expect(t, "another project's item with no agent", code, out, http.StatusForbidden, ownProjectRefusal)
	s.items.down = true
	code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, body)
	expect(t, "an item qits-projects cannot be asked about", code, out, http.StatusForbidden, ownProjectRefusal)
	s.items.down = false
	s.items.byID[fresh] = agents.WorkItem{ID: fresh, ProjectID: projectID}
	s.slot(waitingRepo, "contract-waiting", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, body)
	expect(t, "its own project's item", code, out, http.StatusOK, `"fresh":true`)
	unknown := []byte(`{"repositoryId":"` + wrapperRepo + `","wrapperBranch":"ticket/x-9","workId":"00000000-0000-4000-8000-0000000000d9"}`)
	code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, unknown)
	expect(t, "an item qits-projects does not know, in its own repository", code, out, http.StatusNotFound, "Work item not found")
	code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, bytes.ReplaceAll(body, []byte(wrapperRepo), []byte("no-such")))
	expect(t, "an unknown repository", code, out, http.StatusNotFound, "Repository not found: no-such")
	other := []byte(`{"repositoryId":"` + otherRepo + `","wrapperBranch":"ticket/x-10","workId":"00000000-0000-4000-8000-0000000000da"}`)
	code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own, other)
	expect(t, "another project's repository", code, out, http.StatusForbidden, ownProjectRefusal)
}

// The check and the dispatch see one value of a work id, whatever its form.
func TestADeskPassesNoCheckWithAnotherFormOfAnID(t *testing.T) {
	s := start(t)
	const foreign, mine = "00000000-0000-4000-8000-0000000000da", "00000000-0000-4000-8000-0000000000db"
	s.items.byID[foreign] = agents.WorkItem{ID: foreign, QualifiedID: "ledger-7", ProjectID: otherProjectID}
	s.items.byID[mine] = agents.WorkItem{ID: mine, QualifiedID: "qits-7", ProjectID: projectID}
	s.slot(waitingRepo, "contract-waiting", apigen.WorkspaceRuntimeStatusQueued.String(), false)
	own := s.desk(projectID)
	post := func(work, more string) (int, []byte) {
		return s.do(http.MethodPost, "/workspaces/api/agent-dispatches", own,
			[]byte(`{"repositoryId":"`+wrapperRepo+`","wrapperBranch":"ticket/x","workId":"`+work+`"`+more+`}`))
	}
	for _, form := range []string{foreign, " " + foreign, foreign + `\n`, `\u00a0` + foreign, strings.ToUpper(foreign)} {
		code, out := post(form, "")
		expect(t, "another project's item as "+form, code, out, http.StatusForbidden, ownProjectRefusal)
		code, out = s.do(http.MethodPost, "/workspaces/api/agents", own, []byte(`{"repositoryId":"`+wrapperRepo+`","workId":"`+form+`"}`))
		expect(t, "create for "+form, code, out, http.StatusForbidden, ownProjectRefusal)
	}
	for _, field := range []string{"ticketId", "epicId"} {
		code, out := post(mine, `,"`+field+`":" `+foreign+`"`)
		expect(t, "another project's item as "+field, code, out, http.StatusForbidden, ownProjectRefusal)
	}
	for _, malformed := range []string{"../" + mine, mine + "/..", "a b", "."} {
		code, out := post(malformed, "")
		expect(t, "malformed "+malformed, code, out, http.StatusNotFound, "Work item not found")
		for _, route := range []string{"delivery", "blocked", "entity"} {
			code, out = s.do(http.MethodPost, "/workspaces/api/agent-dispatches/"+route, own, []byte(`{"workId":"`+malformed+`","text":"x","blocked":true}`))
			expect(t, route+" for "+malformed, code, out, http.StatusNotFound, "Work item not found")
		}
	}
	code, out := post(" "+strings.ToUpper(mine), `,"ticketId":"`+mine+`"`)
	expect(t, "its own item", code, out, http.StatusOK, `"entityId":"qits-7"`)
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

// admin: true is refused for everyone: the desk may never create an admin
// agent, and this service creates none (owner ruling).
func TestNoAdminAgent(t *testing.T) {
	s := start(t)
	create := []byte(`{"repositoryId":"` + wrapperRepo + `","workId":"w","admin":true}`)
	code, body := s.do(http.MethodPost, "/workspaces/api/agents", s.desk(projectID), create)
	expect(t, "a desk", code, body, http.StatusForbidden, "may not create an admin agent")
	code, body = s.do(http.MethodPost, "/workspaces/api/agents", s.bearer, create)
	expect(t, "an admin", code, body, http.StatusBadRequest, "creates no admin agent")
	dispatch := []byte(`{"repositoryId":"` + wrapperRepo + `","wrapperBranch":"ticket/w","workId":"w","admin":true}`)
	code, body = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", s.bearer, dispatch)
	expect(t, "a dispatch", code, body, http.StatusBadRequest, "never creates an admin agent")
}

// Bad ids and bodies are refused plainly.
func TestBadInput(t *testing.T) {
	s := start(t)
	code, body := s.do(http.MethodGet, "/workspaces/api/agents/abc", s.bearer, nil)
	expect(t, "a bad id", code, body, http.StatusNotFound, "Agent not found: abc")
	code, body = s.do(http.MethodPost, "/workspaces/api/agent-dispatches", s.bearer, []byte(`{"workId":"w"}`))
	expect(t, "no repository", code, body, http.StatusBadRequest, "repositoryId must not be blank")
	code, body = s.do(http.MethodPost, "/workspaces/api/agent-dispatches/entity", s.bearer, []byte(`{"workId":"w"}`))
	expect(t, "no blocked", code, body, http.StatusBadRequest, "blocked must not be null")
	if code, _ := s.do(http.MethodPost, "/workspaces/api/agent-dispatches", s.bearer, []byte("{")); code != http.StatusBadRequest {
		t.Fatalf("a broken body: %d", code)
	}
	if code, _ := s.do(http.MethodPost, "/workspaces/api/agent-dispatches", s.bearer, bytes.Repeat([]byte(" "), 2<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: %d", code)
	}
	code, body = s.do(http.MethodPost, "/workspaces/api/agents", s.bearer, []byte(`{"repositoryId":"`+wrapperRepo+`","workId":"w","harness":"GPT"}`))
	if code != http.StatusBadRequest {
		t.Fatalf("an unknown harness: %d %s", code, body)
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
