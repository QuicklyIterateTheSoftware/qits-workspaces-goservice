package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

const (
	workOne      = "01a250f3-0000-7000-8000-000000000001"
	workTwo      = "01a250f3-0000-7000-8000-000000000002"
	workIdle     = "01a250f3-0000-7000-8000-000000000003"
	workUnnamed  = "01a250f3-0000-7000-8000-000000000004"
	otherProject = "01a250f3-0000-7000-8000-0000000000ef"
	otherRepo    = "01a250f3-0000-7000-8000-0000000000e1"
	twinRepo     = "01a250f3-0000-7000-8000-0000000000e2"
)

// owners is qits-projects and the githost as the ids are looked up there.
type owners struct {
	agents.Projects
	down      bool
	lists     int
	lookups   int // of work items
	extra     []agents.ProjectDecl
	reposDown bool
}

var errDown = errors.New("connection refused")

func (o *owners) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	o.lookups++
	if o.down {
		return agents.WorkItem{}, false, errDown
	}
	for id, qualified := range map[string]string{workOne: "qits-1", workTwo: "ledger-2", workIdle: "qits-3", workUnnamed: "qits-4"} {
		if ref == id || strings.EqualFold(ref, qualified) {
			return agents.WorkItem{ID: id, QualifiedID: qualified, ProjectID: lt.ProjectID}, true, nil
		}
	}
	return agents.WorkItem{}, false, nil
}

func (o *owners) ReportWaiting(context.Context, string, agents.Waiting) error { return nil }

func (o *owners) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	o.lists++
	if o.down {
		return nil, errDown
	}
	return append([]agents.ProjectDecl{{ID: lt.ProjectID, Slug: "billing", Name: "Billing"},
		{ID: otherProject, Slug: "ledger", Name: "Twice"}, {ID: uuid.NewString(), Slug: "third", Name: "Twice"}}, o.extra...), nil
}

func (o *owners) Repositories(_ context.Context, project string) ([]lifecycle.Repository, error) {
	switch {
	case o.reposDown:
		return nil, errDown
	case project == lt.ProjectID:
		return []lifecycle.Repository{{ID: lt.RepoID, Name: "invoices"}, {ID: uuid.NewString(), Name: "shared"}}, nil
	case project == otherProject:
		return []lifecycle.Repository{{ID: otherRepo, Name: "ledger"}, {ID: twinRepo, Name: "shared"}}, nil
	}
	return nil, nil
}

type idsFixture struct {
	t      *testing.T
	url    string
	idp    *testkit.Idp
	q      *store.Queries
	owners *owners
	life   *lt.Env
	mine   store.AgentWorktree // on qits-1, of the project billing
	theirs store.AgentWorktree // on ledger-2, of the project ledger
}

func startIDs(t *testing.T) *idsFixture {
	env := lt.New(t, "")
	f := &idsFixture{t: t, idp: testkit.NewIdp(t), owners: &owners{}, life: env}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool := env.Service.DB.(*db.Pool)
	f.q = store.New(pool)
	env.Repos.Byid[otherRepo] = lifecycle.Repository{ID: otherRepo, Name: "ledger", ProjectID: otherProject}
	st, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := &app.Deps{Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken}, DB: pool,
		Auth: f.idp.Validator(), Bus: env.Bus, Log: log, Lifecycle: env.Service, Transcripts: st}
	d.Daemons = daemonhost.New(pool, d.Config.DaemonAPIToken, log)
	d.Agents = agents.New(&agents.Service{Settings: config.AgentDefaults(), Domain: lt.Domain, DB: pool, Lifecycle: env.Service,
		Repositories: env.Repos, Projects: f.owners, Bus: env.Bus, Log: log})
	d.Agents.Daemon = agents.DaemonHost{Host: d.Daemons}
	t.Cleanup(d.Agents.Wait)
	d.Waits = waits.New(&waits.Service{DB: pool, Bus: env.Bus, Repositories: env.Repos, Agents: d.Agents,
		Settings: waits.DefaultSettings, Log: log})
	d.Reads = &readapi.Reads{DB: pool, Repositories: env.Repos, Log: log}
	srv := httptest.NewServer(server.New(d, &health.Registry{}, api.Tables...))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.mine = f.agent(lt.RepoID, workOne, "qits-1")
	f.theirs = f.agent(otherRepo, workTwo, "ledger-2")
	return f
}

// agent is a QUEUED agent whose credential's subject is tok-<its id>; qualified may be "".
func (f *idsFixture) agent(repo, work, qualified string) store.AgentWorktree {
	f.t.Helper()
	now, branch := time.Now(), "ticket/"+work
	p := store.InsertAgentParams{ID: uuid.New(), RepositoryID: repo, WorkID: &work, WrapperBranch: &branch, Harness: store.HarnessClaude, CreatedAt: now, QueuedAt: &now}
	if qualified != "" {
		p.EntityID = &qualified
	}
	a, err := f.q.InsertAgent(f.t.Context(), p)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.life.Service.DB.Exec(f.t.Context(), `update agent_worktree set commissioned_token_subject = $2 where id = $1`,
		a.ID, "tok-"+a.ID.String()); err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *idsFixture) do(bearer, method, path, body string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(method, f.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(bytes.TrimSpace(raw))
}

// want asserts an answer's status and a part of its body.
func (f *idsFixture) want(bearer, method, path, body string, status int, part string) {
	f.t.Helper()
	if code, got := f.do(bearer, method, path, body); code != status || !strings.Contains(got, part) {
		f.t.Errorf("%s %s %s: %d %s; want %d with %s", method, path, body, code, got, status, part)
	}
}

const ws = "/workspaces/api"

// An agent is named by its id, or by the item it works on: its qualified id, in any case, or its id.
func TestAnAgentIsNamedByItsWorkItem(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	mine := `"agentId":"` + f.mine.ID.String() + `"`
	for _, ref := range []string{f.mine.ID.String(), "qits-1", "QITS-1", workOne, strings.ToUpper(workOne)} {
		f.want(admin, "GET", ws+"/agents/"+ref, "", 200, mine)
	}
	// Every kind of route: a write, a session read, a draft, a wait and the proxy.
	f.want(admin, "PUT", ws+"/agents/qits-1/prompt-draft", `{"text":" say it "}`, 200, `"content":"{\"text\":\" say it \",\"picked\":[]}"`)
	f.want(admin, "GET", ws+"/agents/"+f.mine.ID.String()+"/prompt-draft", "", 200, `"serializedPrompt":"say it"`)
	f.want(admin, "GET", ws+"/agents/qits-1/sessions", "", 200, `"sessions":[]`)
	f.want(admin, "GET", ws+"/agents/qits-1/waits", "", 200, `"waits":[]`)
	f.want(admin, "GET", "/workspaces/agent/qits-1/files", "", 409, "waiting for a workspace")
	// The agent here holds no token: the renewal reached it, by its item, and refused (qits-4742).
	f.want(admin, "POST", ws+"/agents/qits-1/renew-token", "", 409, `"code":"AGENT_NO_TOKEN"`)
	f.want(admin, "POST", ws+"/agents/qits-1/stop", "", 200, `"runState":"STOPPED"`)

	// An agent that does not know its item's qualified id is found through qits-projects.
	unnamed := f.agent(lt.RepoID, workUnnamed, "")
	f.want(admin, "GET", ws+"/agents/qits-4", "", 200, unnamed.ID.String())

	unknown := uuid.NewString()
	f.want(admin, "GET", ws+"/agents/"+unknown, "", 404, unknown)
	f.want(admin, "GET", ws+"/agents/qits-99", "", 404, "Work item not found: qits-99")
	f.want(admin, "GET", "/workspaces/agent/qits-99/files", "", 404, "Work item not found: qits-99")
	f.want(admin, "GET", ws+"/agents/qits-3", "", 404, "No active agent works on qits-3.")
	// Only an ACTIVE agent counts; a discarded one keeps its own id.
	f.want(admin, "POST", ws+"/agents/qits-1/discard", `{"force":true}`, 200, `"state":"REMOVED"`)
	f.want(admin, "GET", ws+"/agents/qits-1", "", 404, "No active agent works on qits-1.")
	f.want(admin, "GET", ws+"/agents/"+f.mine.ID.String(), "", 200, mine)

	// Without the githost an answer only lacks the repository's name.
	f.life.Repos.Down = true
	f.want(admin, "GET", ws+"/agents/"+workTwo, "", 200, `"repositoryId":"`+otherRepo+`"`)
	f.owners.down = true
	f.want(admin, "GET", ws+"/agents/qits-1", "", 503, "qits-projects could not be asked for work item qits-1")
	f.want(admin, "GET", ws+"/agents/"+f.mine.ID.String(), "", 200, mine)
	f.want(admin, "GET", ws+"/agents/ledger-2", "", 503, "qits-projects could not be asked for work item ledger-2")
}

// The qualified id an agent carries selects nothing: only its item's id does.
func TestAnAgentThatCarriesAForeignQualifiedIDReceivesNothingOfIt(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	f.agent(lt.RepoID, workIdle, "ledger-2")
	f.want(admin, "GET", ws+"/agents/ledger-2", "", 200, `"agentId":"`+f.theirs.ID.String()+`"`)
	f.want(admin, "POST", ws+"/agents/ledger-2/discard", `{"force":true}`, 200, `"agentId":"`+f.theirs.ID.String()+`"`)
	f.want(admin, "GET", ws+"/agents/ledger-2", "", 404, "No active agent works on ledger-2.")
}

// A dispatch cannot give its agent another item's qualified id.
func TestADispatchKeepsTheQualifiedIDOfItsItem(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	for _, work := range []string{workIdle, "qits-3"} {
		f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"invoices","wrapperBranch":"ticket/x","workId":"`+work+`","entityId":"ledger-2"}`,
			400, "is qits-3, not ledger-2")
		f.want(admin, "POST", ws+"/agents", `{"repositoryId":"invoices","workId":"`+work+`","entityId":"ledger-2"}`, 400, "is qits-3, not ledger-2")
	}
	f.owners.down = true
	f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/x","workId":"`+workIdle+`","entityId":"qits-3"}`,
		503, "qits-projects could not be asked for work item "+workIdle)
	f.owners.down = false
	f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/x","workId":"`+workIdle+`"}`, 200, `"entityId":"qits-3"`)
	unknown := uuid.NewString()
	if code, body := f.do(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/y","workId":"`+unknown+
		`","entityId":"ledger-2"}`); code != 200 || strings.Contains(body, "ledger-2") {
		t.Errorf("an unknown item: %d %s", code, body)
	}
}

// The resolver and the handler read one value of a body and of a query.
func TestAnIDGivenTwiceOpensNothing(t *testing.T) {
	f := startIDs(t)
	desk := f.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.DeskAdmin)
	for _, ids := range []string{`"workId":"` + workIdle + `","WorkId":"ledger-2"`, `"workId":"` + workIdle + `","workId":"` + workTwo + `"`,
		`"WORKID":" ledger-2"`, `"wor\u212aId":"` + workTwo + `"`, `"workId":"` + workIdle + `","EntityID":"ledger-2"`} {
		f.want(desk, "POST", ws+"/agents", `{"repositoryId":"invoices",`+ids+`}`, 400, "once, spelled so")
	}
	f.want(desk, "POST", ws+"/agents", `{"repositoryId":"invoices","RepositoryId":"ledger","workId":"qits-3"}`, 400, "must give repositoryId once")
	f.want(desk, "GET", ws+"/history?repositoryId=ledger&repositoryId=invoices", "", 403, "only within its own project")
	if code, body := f.do(desk, "GET", ws+"/history?repositoryId=invoices&repositoryId=ledger", ""); code != 200 || strings.Contains(body, otherRepo) {
		t.Errorf("%d %s", code, body)
	}
	admin := f.idp.Mint(t, api.Admin)
	f.want(admin, "GET", ws+"/agents?workId="+strings.ToUpper(workOne), "", 200, f.mine.ID.String())
}

// One request costs a bounded number of lookups.
func TestTheLookupsOfARequestAreBounded(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	lookups := func(path string, status, want int) {
		t.Helper()
		before := f.owners.lookups
		f.want(admin, "GET", ws+path, "", status, "")
		if got := f.owners.lookups - before; got != want {
			t.Errorf("%.80s: %d lookups, want %d", path, got, want)
		}
	}
	lookups("/agents?workId=qits-1&workId=qits-3&workId=qits-99", 200, 1)
	lookups("/agent-dispatches/references?"+strings.Repeat("workId=qits-1&epicId=qits-1&", 100), 200, 1)
	many := ""
	for i := range 51 {
		many += fmt.Sprintf("workId=no-%d&", i)
	}
	lookups("/agent-dispatches/references?"+many, 400, 0)
	lookups("/agent-dispatches/references?"+strings.Repeat("workId="+uuid.NewString()+"&", 60), 200, 0)
}

// A work item passes no check that the agent's id fails: both forms are answered alike.
func TestAReadableIDOpensNothing(t *testing.T) {
	f := startIDs(t)
	desk := f.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.DeskAdmin)
	agent := f.idp.MintSubject(t, "tok-"+f.mine.ID.String(), api.Agent)
	admin := f.idp.Mint(t, api.Admin)
	for _, ref := range []string{"ledger-2", workTwo, f.theirs.ID.String()} {
		f.want(desk, "POST", ws+"/agents/"+ref+"/stop", "", 403, "only within its own project")
		f.want(desk, "PUT", ws+"/agents/"+ref+"/prompt-draft", `{"text":"x"}`, 403, "only within its own project")
		f.want(desk, "GET", ws+"/agents/"+ref+"/waits", "", 403, "only within its own project")
		f.want(agent, "GET", "/workspaces/agent/"+ref+"/files", "", 403, "")
		f.want(agent, "GET", ws+"/agents/"+ref+"/waits", "", 403, "only its own waits")
		f.want(agent, "POST", ws+"/agents/"+ref+"/stop", "", 403, "")
	}
	for _, body := range []string{`{"workId":"ledger-2","text":"x"}`, `{"workId":"` + workTwo + `","text":"x"}`} {
		f.want(desk, "POST", ws+"/agent-dispatches/delivery", body, 403, "only the agents of its own project")
	}
	for _, repo := range []string{"ledger", otherRepo} {
		f.want(desk, "POST", ws+"/agents", `{"repositoryId":"`+repo+`","workId":"qits-3"}`, 403, "only within its own project")
		f.want(desk, "GET", ws+"/history?repositoryId="+repo, "", 403, "only within its own project")
	}
	for _, project := range []string{"ledger", otherProject} {
		f.want(desk, "GET", ws+"/desks/"+project+"/waits", "", 403, "only its own project's waits")
	}
	for _, theirs := range []string{"agent=ledger-2", "agent=" + f.theirs.ID.String(), "desk=ledger"} {
		f.want(desk, "GET", ws+"/waits?"+theirs, "", 403, "only")
		f.want(agent, "GET", ws+"/waits?"+theirs, "", 403, "")
		key, name, _ := strings.Cut(theirs, "=")
		body := `{"` + key + `":"` + name + `","timeout":"1h"}`
		f.want(desk, "POST", ws+"/waits", body, 403, "only")
		f.want(agent, "POST", ws+"/waits", body, 403, "")
		f.want(desk, "DELETE", ws+"/waits/"+f.mine.ID.String()+"?"+theirs, "", 403, "only")
		f.want(agent, "DELETE", ws+"/waits/"+f.mine.ID.String()+"?"+theirs, "", 403, "")
	}
	f.want(agent, "GET", ws+"/waits?desk=billing", "", 403, "do not allow a desk's waits")
	f.want(desk, "GET", ws+"/waits?desk=billing", "", 200, `"waits":[]`)
	f.want(desk, "GET", ws+"/waits?agent=qits-1", "", 200, `"waits":[]`)
	f.want(agent, "GET", ws+"/waits?agent=QITS-1", "", 200, `"waits":[]`)
	f.want(agent, "POST", ws+"/waits", `{"agent":"qits-1","timeout":"1h"}`, 201, `"agentId":"`+f.mine.ID.String()+`"`)
	f.want(desk, "POST", ws+"/waits", `{"desk":"billing","timeout":"1h"}`, 201, `"state":"OPEN"`)
	f.want(admin, "GET", ws+"/waits?agent=qits-9", "", 404, "")
	f.want(admin, "GET", ws+"/waits?desk=nowhere", "", 404, "")
	f.want(desk, "GET", ws+"/desks/billing/waits", "", 200, `"state":"OPEN"`)
	f.want(desk, "GET", ws+"/agents/qits-1/waits", "", 200, `"state":"OPEN"`)
	f.want(agent, "GET", ws+"/agents/qits-1/waits", "", 200, `"state":"OPEN"`)
	f.want("no-token", "GET", ws+"/agents/qits-1", "", 401, "")
}

func TestFiltersTakeReadableIDs(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	count := func(path string, want int) {
		t.Helper()
		code, body := f.do(admin, "GET", ws+path, "")
		if n := strings.Count(body, `"agentId"`); code != 200 || n != want {
			t.Errorf("%s: %d, %d agents: %s", path, code, n, body)
		}
	}
	count("/agents", 2)
	count("/agents?workId=qits-1&state=active", 1)
	count("/agents?workId="+workOne, 1)
	count("/agents?workId="+uuid.NewString(), 0)
	count("/agents?projectId=billing", 1)
	count("/agents?projectId=Billing", 1)
	count("/agents?projectId="+otherProject, 1)
	count("/agent-dispatches/references?workId=qits-1&workId="+workTwo+"&epicId=qits-3", 2)
	f.want(admin, "GET", ws+"/agents?state=sleeping", "", 404, "Not an agent state: sleeping")
	f.want(admin, "GET", ws+"/agents?workId=qits-99", "", 404, "Work item not found: qits-99")
	f.want(admin, "GET", ws+"/agents?projectId=nobody", "", 404, "Project not found: nobody")
	f.want(admin, "GET", ws+"/agents?projectId=Twice", "", 409, "Name one by its slug: ledger, third.")

	if _, err := f.q.InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"repositoryId=invoices", "repositoryId=Invoices&project=billing", "repositoryId=" + lt.RepoID} {
		f.want(admin, "GET", ws+"/workspaces?"+q, "", 200, `"workspace":{"id":`)
		f.want(admin, "GET", ws+"/history?"+q, "", 200, `"workspace":{"id":`)
	}
	f.want(admin, "GET", ws+"/workspaces?repositoryId=shared", "", 409, "2 repositories are named shared: billing/shared, ledger/shared.")
	f.want(admin, "GET", ws+"/workspaces?repositoryId=invoices&project=ledger", "", 404, "Repository not found: invoices")
	f.want(admin, "GET", ws+"/workspaces?repositoryId=invoices&project=nobody", "", 404, "Project not found: nobody")
	f.want(admin, "GET", ws+"/workspaces", "", 404, "Repository not found")
	f.owners.reposDown = true
	f.want(admin, "GET", ws+"/workspaces?repositoryId=invoices", "", 503, "qits-githost could not be asked for repository invoices")

	// The list is kept; a project it does not hold is looked up again.
	before := f.owners.lists
	count("/agents?projectId=billing", 1)
	if f.owners.lists != before {
		t.Error("the project list was read again")
	}
	f.owners.extra = []agents.ProjectDecl{{ID: uuid.NewString(), Slug: "new", Name: "New"}}
	count("/agents?projectId=new", 0)
	f.owners.down = true
	f.want(admin, "GET", ws+"/agents?projectId=newer", "", 503, "qits-projects could not be asked for project newer")
}

func TestBodiesTakeReadableIDs(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	code, body := f.do(admin, "POST", ws+"/agents", `{"repositoryId":"invoices","workId":"QITS-3","instruction":"go"}`)
	var made struct{ Agent agents.Agent }
	if json.Unmarshal([]byte(body), &made) != nil || code != 200 || made.Agent.WorkID != workIdle || made.Agent.RepositoryID != lt.RepoID ||
		made.Agent.WrapperBranch != "ticket/qits-3" || made.Agent.RepositoryName == nil || *made.Agent.RepositoryName != "invoices" {
		t.Errorf("create: %d %s", code, body)
	}
	f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"invoices","wrapperBranch":"ticket/qits-4","workId":"qits-4","ticketId":"qits-4"}`,
		200, `"workId":"`+workUnnamed+`"`)
	unnamed := workUnnamed
	if row, err := f.q.FindActiveAgentByWork(t.Context(), &unnamed); err != nil || row.TicketID == nil || *row.TicketID != workUnnamed {
		t.Errorf("the ticket of the dispatch is stored as %v (%v)", row.TicketID, err)
	}
	f.want(admin, "POST", ws+"/agent-dispatches/blocked", `{"workId":"qits-1","blocked":true}`, 200, "")
	f.want(admin, "POST", ws+"/agent-dispatches/blocked", `{"workId":"qits-99","blocked":true}`, 404, "Work item not found: qits-99")
	f.want(admin, "POST", ws+"/agent-dispatches/blocked", `{"workId":`, 400, "cannot be read")
	f.want(admin, "POST", ws+"/agent-dispatches/blocked", `{}`, 400, "workId must not be blank")
	f.want(admin, "POST", ws+"/agents", `{"repositoryId":"nothing","workId":"qits-3"}`, 404, "Repository not found: nothing")
	f.want(admin, "POST", ws+"/agent-dispatches/blocked", `{"workId":"qits-1","blockSource":"`+strings.Repeat("x", 1<<20)+`"}`, 413, "")
	f.want(admin, "PUT", ws+"/agents/qits-1/prompt-draft", `{"text":"a","content":"{}"}`, 400, "give it alone")
}
