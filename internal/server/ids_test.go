package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
	mu        sync.Mutex // the items of a list are looked up side by side
	down      bool
	lists     int
	lookups   int                           // of work items
	extra     map[string]agents.ProjectDecl // by their UUIDs
	reposDown bool
	unsaid    bool // items are answered without their UUIDs
	held      map[uuid.UUID][]agents.WorkItem
}

func (o *owners) ListHeldWork(_ context.Context, agent uuid.UUID) ([]agents.WorkItem, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.down {
		return nil, errDown
	}
	return o.held[agent], nil
}

var errDown = errors.New("connection refused")

func (o *owners) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lookups++
	if o.down {
		return agents.WorkItem{}, false, errDown
	}
	for id, qualified := range map[string]string{workOne: "qits-1", workTwo: "ledger-2", workIdle: "qits-3", workUnnamed: "qits-4"} {
		if ref == id || strings.EqualFold(ref, qualified) {
			item := agents.WorkItem{ID: id, QualifiedID: qualified, ProjectID: lt.ProjectID}
			if o.unsaid {
				item.ID, item.ProjectID, item.ProjectSlug = "", "", "billing"
			}
			return item, true, nil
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
	return slices.AppendSeq([]agents.ProjectDecl{{Slug: "billing", Name: "Billing"},
		{Slug: "ledger", Name: "Twice"}, {Slug: "third", Name: "Twice"}}, maps.Values(o.extra)), nil
}

func (o *owners) ProjectSlug(ctx context.Context, id string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.down {
		return "", errDown
	}
	return o.slugs()[id], nil
}

func (o *owners) ProjectID(_ context.Context, slug string) (string, bool, error) {
	if o.down {
		return "", false, errDown
	}
	for id, s := range o.slugs() {
		if s == slug {
			return id, true, nil
		}
	}
	return "", false, nil
}

// slugs are the projects' slugs by their UUIDs.
func (o *owners) slugs() map[string]string {
	all := map[string]string{lt.ProjectID: "billing", otherProject: "ledger"}
	for id, p := range o.extra {
		all[id] = p.Slug
	}
	return all
}

func (o *owners) Repositories(_ context.Context, project string) ([]lifecycle.Repository, error) {
	switch {
	case o.reposDown:
		return nil, errDown
	case project == "billing" || project == lt.ProjectID:
		return []lifecycle.Repository{{ID: lt.RepoID, Name: "invoices"}, {ID: uuid.NewString(), Name: "shared"}}, nil
	case project == "ledger" || project == otherProject:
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
	env.Repos.Byid[otherRepo] = lifecycle.RepositoryWithProject{ID: otherRepo, Name: "ledger", ProjectID: otherProject, ProjectSlug: "ledger"}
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
	d.Waits = waits.New(&waits.Service{DB: pool, Bus: env.Bus, Repositories: env.Repos, Agents: d.Agents, ProjectID: f.owners.ProjectID,
		ProjectSlug: f.owners.ProjectSlug,
		Settings:    waits.DefaultSettings, Log: log})
	d.Reads = &readapi.Reads{DB: pool, Repositories: env.Repos, Log: log}
	srv := httptest.NewServer(server.New(d, &health.Registry{}))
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
	p := store.InsertAgentParams{ID: uuid.New(), RepositoryID: repo, WorkID: &work, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now}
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
	f.want(admin, "GET", ws+"/agents/"+workTwo, "", 200, f.theirs.ID.String())
	f.owners.down = true
	f.want(admin, "GET", ws+"/agents/qits-1", "", 503, "qits-projects could not be asked for work item qits-1")
	f.want(admin, "GET", ws+"/agents/"+f.mine.ID.String(), "", 200, mine)
	f.want(admin, "GET", ws+"/agents/ledger-2", "", 503, "qits-projects could not be asked for work item ledger-2")
}

// worker is a worker, which no item is dispatched to.
func (f *idsFixture) worker() store.AgentWorktree {
	f.t.Helper()
	a, err := f.q.InsertWorkerAgent(f.t.Context(), store.InsertWorkerAgentParams{ID: uuid.New(), RepositoryID: lt.RepoID,
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()})
	if err == nil {
		_, err = f.q.InsertWorker(f.t.Context(), store.InsertWorkerParams{AgentID: a.ID, CreatedAt: a.CreatedAt, CreatedBy: "alice"})
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// claim is an open claim of the agent, made that many minutes from now.
func (f *idsFixture) claim(agent store.AgentWorktree, work, qualified string, minute int) store.StandingAgentClaim {
	f.t.Helper()
	c, err := f.q.InsertStandingClaim(f.t.Context(), store.InsertStandingClaimParams{ID: uuid.New(), AgentID: agent.ID, EntityID: &work,
		QualifiedID: qualified, Archetype: "TICKET", Title: "x", ClaimedAt: time.Now().Add(time.Duration(minute) * time.Minute)})
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *idsFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.life.Service.DB.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// An item that was assigned to an agent, and not dispatched, means its holder on every kind of route (qits-5592).
func TestAnAgentIsNamedByAnItemItHolds(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	worker := f.worker()
	f.claim(worker, workIdle, "qits-3", 0)
	f.claim(f.mine, workUnnamed, "qits-4", 0) // the second item of a dispatched agent
	for ref, holder := range map[string]store.AgentWorktree{"qits-3": worker, "QITS-3": worker, workIdle: worker, strings.ToUpper(workIdle): worker,
		"qits-4": f.mine, workUnnamed: f.mine} {
		id := holder.ID.String()
		f.want(admin, "GET", ws+"/agents/"+ref, "", 200, `"agentId":"`+id+`"`)
		f.want(admin, "PUT", ws+"/agents/"+ref+"/prompt-draft", `{"text":"for `+ref+`"}`, 200, "")
		f.want(admin, "GET", ws+"/agents/"+id+"/prompt-draft", "", 200, `"serializedPrompt":"for `+ref+`"`)
		f.want(admin, "POST", ws+"/agents/"+ref+"/prompt", `{"text":"go on"}`, 200, id)
		f.want(admin, "POST", ws+"/waits", `{"agent":"`+ref+`","timeout":"1h"}`, 201, `"agentId":"`+id+`"`)
		f.want(admin, "GET", ws+"/waits?agent="+ref, "", 200, `"state":"OPEN"`)
		f.want(admin, "GET", "/workspaces/agent/"+ref+"/files", "", 409, "waiting for a workspace")
	}

	// The agent dispatched on an item is asked for first, also when its row has only the other id.
	f.claim(worker, workOne, "qits-1", 5)
	for _, sql := range []string{`update agent_worktree set work_qualified_id = null, work_id = '` + workOne + `' where id = $1`,
		`update agent_worktree set work_qualified_id = 'qits-1', work_id = null where id = $1`} {
		f.exec(sql, f.mine.ID)
		for _, ref := range []string{"qits-1", workOne} {
			f.want(admin, "GET", ws+"/agents/"+ref, "", 200, `"agentId":"`+f.mine.ID.String()+`"`)
		}
	}

	// Of two open claims the newer one counts, whichever was written first.
	other := f.worker()
	older := f.claim(other, workIdle, "qits-3", -5)
	f.want(admin, "GET", ws+"/agents/qits-3", "", 200, worker.ID.String())
	f.exec(`update standing_agent_claim set claimed_at = now() + interval '1 hour' where id = $1`, older.ID)
	f.want(admin, "GET", ws+"/agents/qits-3", "", 200, other.ID.String())
	// A released claim does not count, and neither does an agent that is not ACTIVE.
	f.exec(`update standing_agent_claim set released_at = now() where id = $1`, older.ID)
	f.want(admin, "GET", ws+"/agents/qits-3", "", 200, worker.ID.String())
	f.exec(`update agent_worktree set state = 'REMOVED' where id = $1`, worker.ID)
	f.want(admin, "GET", ws+"/agents/qits-3", "", 404, "No active agent works on qits-3.")
	f.want(admin, "GET", ws+"/agents/"+workIdle, "", 404, workIdle)
}

// An agent named by one item is not ended while it holds other open ones; its own id always works (qits-5592).
func TestAnAgentIsNotEndedByOneOfItsItems(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	item := func(id, qualified, archetype, status string) agents.WorkItem {
		return agents.WorkItem{ID: id, QualifiedID: qualified, Archetype: archetype, Status: status}
	}
	open := func(numbers ...int) (out []agents.WorkItem) {
		for _, n := range numbers {
			out = append(out, item(uuid.NewString(), fmt.Sprintf("qits-%d", n), "TICKET", "IMPLEMENTING"))
		}
		return out
	}
	named := item(workIdle, "qits-3", "TICKET", "IMPLEMENTING")
	worker := f.worker()
	f.claim(worker, workIdle, "qits-3", 0)
	id := worker.ID.String()
	holds := func(a store.AgentWorktree, items ...agents.WorkItem) {
		f.owners.mu.Lock()
		defer f.owners.mu.Unlock()
		f.owners.held = map[uuid.UUID][]agents.WorkItem{a.ID: items}
	}
	message := func(path, body string, status int, code, want string) {
		t.Helper()
		got, raw := f.do(admin, "POST", ws+path, body)
		var said struct{ Code, Message string }
		if err := json.Unmarshal([]byte(raw), &said); err != nil || got != status || said.Code != code || said.Message != want {
			t.Errorf("%s: %d %s\nwant %d %s %s", path, got, raw, status, code, want)
		}
	}
	unchanged := func(a store.AgentWorktree) {
		t.Helper()
		now, err := f.q.GetAgent(t.Context(), a.ID)
		if err != nil || now.State != "ACTIVE" || now.RunState != "QUEUED" {
			t.Errorf("the agent is %s %s, %v", now.State, now.RunState, err)
		}
	}
	who := *worker.AgentName + " (" + id + ")"
	const code = "AGENT_HOLDS_OTHER_ITEMS"
	anyway := " To do it anyway, name the agent by its id: "
	const both, all = " This would end its work on both.", " This would end its work on all of them."
	for _, end := range [][2]string{{"/stop", ""}, {"/discard", `{"force":false}`}, {"/discard", `{"force":true}`}} {
		holds(worker, append(open(5574, 5576), named)...)
		message("/agents/qits-3"+end[0], end[1], 409, code, "qits-3 is held by "+who+", which also holds 2 other open items: qits-5574, qits-5576."+all+anyway+id+".")
		message("/agents/"+strings.ToUpper(workIdle)+end[0], end[1], 409, code, "qits-3 is held by "+who+", which also holds 2 other open items: qits-5574, qits-5576."+all+anyway+id+".")
		holds(worker, named, item(uuid.NewString(), "qits-9", "EPIC", "REFINED"))
		message("/agents/qits-3"+end[0], end[1], 409, code, "qits-3 is held by "+who+", which also holds another open item: qits-9."+both+anyway+id+".")
		holds(worker, open(11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23)...)
		message("/agents/qits-3"+end[0], end[1], 409, code, "qits-3 is held by "+who+
			", which also holds 13 other open items: qits-11, qits-12, qits-13, qits-14, qits-15, qits-16, qits-17, qits-18, qits-19, qits-20 and 3 more."+all+anyway+id+".")
		// The agent dispatched on the item, which has no name.
		holds(f.mine, open(8)...)
		mine := f.mine.ID.String()
		message("/agents/qits-1"+end[0], end[1], 409, code, "qits-1 is held by the agent "+mine+", which also holds another open item: qits-8."+both+anyway+mine+".")
		f.owners.down = true
		message("/agents/"+workIdle+end[0], end[1], 503, "", "It is not known which other items the agent of "+workIdle+
			" holds: qits-projects did not answer. Try again shortly, or name the agent by its id: "+id+".")
		f.owners.down = false
	}
	unchanged(worker)
	unchanged(f.mine)

	// A desk of another project is refused as such, and reads nothing of the agent.
	holds(f.theirs, open(8)...)
	desk := f.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.DeskAdmin)
	f.want(desk, "POST", ws+"/agents/ledger-2/stop", "", 403, "only within its own project")

	// Restarting it ends nothing; what is at its end and the parts of an epic do not count.
	holds(worker, append(open(5574), named)...)
	f.want(admin, "POST", ws+"/agents/qits-3/restart", "", 409, `"code":"AGENT_NOT_STARTED"`)
	f.want(admin, "POST", ws+"/agents/"+id+"/stop", "", 200, `"runState":"STOPPED"`)
	f.want(admin, "POST", ws+"/agents/qits-3/restart", "", 200, `"agentId":"`+id+`"`)
	f.owners.unsaid = true // and the item is itself, whichever id the list says
	only := []agents.WorkItem{item("", "qits-3", "TICKET", "IMPLEMENTING"), item("", "qits-5", "TICKET", "VERIFIED"), item("", "qits-6", "EPIC", "DONE"),
		item("", "qits-7", "TICKET", "DROPPED"), item("", "qits-8", "FEATURE", "IMPLEMENTING"), item("", "qits-9", "TASK", "IMPLEMENTING")}
	holds(worker, only...)
	for _, ref := range []string{"qits-3", workIdle} {
		f.want(admin, "POST", ws+"/agents/"+ref+"/stop", "", 200, `"runState":"STOPPED"`)
	}
	f.want(admin, "POST", ws+"/agents/qits-3/discard", `{"force":true}`, 200, `"state":"REMOVED"`)
	// By its id it goes through with others, and while nobody can say what it holds.
	holds(f.mine, open(8)...)
	f.owners.down = true
	f.want(admin, "POST", ws+"/agents/"+f.mine.ID.String()+"/stop", "", 200, `"runState":"STOPPED"`)
	f.owners.down = false
	f.want(admin, "POST", ws+"/agents/"+f.mine.ID.String()+"/discard", `{"force":true}`, 200, `"state":"REMOVED"`)
}

// qits-projects need not say an item's UUID (qits-4935): an agent whose row has only the one id of its item is
// reached by the other, and a dispatch by either makes no second one.
func TestAnAgentIsNamedByItsWorkItemWhoseUUIDIsNotSaid(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	f.owners.unsaid = true
	mine := `"agentId":"` + f.mine.ID.String() + `"`
	for form, sql := range map[string]string{
		"the UUID alone":         `update agent_worktree set work_qualified_id = null, work_id = '` + workOne + `' where id = $1`,
		"the qualified id alone": `update agent_worktree set work_qualified_id = 'qits-1', work_id = null where id = $1`,
	} {
		if _, err := f.life.Service.DB.Exec(t.Context(), sql, f.mine.ID); err != nil {
			t.Fatal(err)
		}
		for _, ref := range []string{"qits-1", workOne} {
			f.want(admin, "GET", ws+"/agents/"+ref, "", 200, mine)
			f.want(admin, "GET", ws+"/agents?workId="+ref, "", 200, mine)
			f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"invoices","wrapperBranch":"ticket/`+workOne+`","workId":"`+ref+`"}`, 200, mine)
		}
		if t.Failed() {
			t.Fatal(form)
		}
	}
	f.want(admin, "GET", ws+"/agents/qits-3", "", 404, "No active agent works on qits-3.")
	f.want(admin, "GET", ws+"/agents/"+workIdle, "", 404, workIdle)
	// A new agent of such an item, by its qualified id.
	f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"invoices","wrapperBranch":"ticket/qits-3","workId":"qits-3","ticketId":"qits-3"}`, 200, `"entityId":"qits-3"`)
	made, err := f.q.FindActiveAgentByWork(t.Context(), store.FindActiveAgentByWorkParams{QualifiedID: "qits-3"})
	if err != nil || made.TicketID == nil || *made.TicketID != "qits-3" {
		t.Errorf("the ticket is %v, %v", made.TicketID, err)
	}
	f.want(admin, "POST", ws+"/agents/qits-3/discard", `{"force":true}`, 200, `"state":"REMOVED"`)
	f.want(admin, "POST", ws+"/agents", `{"repositoryId":"invoices","workId":"qits-3"}`, 200, `"entityId":"qits-3"`)
	f.owners.down = true
	f.want(admin, "GET", ws+"/agents/"+workUnnamed, "", 503, "qits-projects could not be asked for work item "+workUnnamed)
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
	kept := func(work string) string {
		a, err := f.q.FindActiveAgentByWork(t.Context(), store.FindActiveAgentByWorkParams{WorkID: work})
		if err != nil {
			t.Fatal(err)
		}
		if a.WorkQualifiedID == nil {
			return ""
		}
		return *a.WorkQualifiedID
	}
	if got := kept(workIdle); got != "qits-3" {
		t.Errorf("the item is kept as %q", got)
	}
	unknown := uuid.NewString()
	if code, body := f.do(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/y","workId":"`+unknown+
		`","entityId":"ledger-2"}`); code != 200 || strings.Contains(body, "ledger-2") {
		t.Errorf("an unknown item: %d %s", code, body)
	}
	if got := kept(unknown); got != "" {
		t.Errorf("an unknown item is kept as %q", got)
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

// One request costs a bounded number of lookups. These agents' rows lack their qualified ids, so an item
// named by its own is looked up: for being there, and for its UUID, which is kept.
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
	lookups("/agents?workId=qits-1&workId=qits-3&workId=qits-99", 200, 2)
	lookups("/agent-dispatches/references?"+strings.Repeat("workId=qits-1&epicId=qits-1&", 100), 200, 0)
	many := ""
	for i := range 51 {
		many += fmt.Sprintf("workId=no-%d&", i)
	}
	lookups("/agent-dispatches/references?"+many, 400, 0)
	// What a qualified id of a list stands for is kept; what is not there is asked for again.
	lookups("/agent-dispatches/references?workId=qits-1&workId=ledger-2&workId=no-1", 200, 2)
	lookups("/agent-dispatches/references?workId=qits-1&workId=ledger-2&workId=no-1", 200, 1)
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

// The project of a branch wait must be there: a slug nobody has would be a wait that nothing ends.
func TestTheProjectOfABranchWait(t *testing.T) {
	f := startIDs(t)
	agent := f.idp.MintSubject(t, "tok-"+f.mine.ID.String(), api.Agent)
	wait := func(project string) string {
		return `{"agent":"qits-1","branch":"ticket/qits-1","repository":"shared","project":` + project + `}`
	}
	for project, refused := range map[string]int{`"nobody"`: 404, `"Twice"`: 409, `5`: 400} {
		f.want(agent, "POST", ws+"/waits", wait(project), refused, "")
	}
	f.want(agent, "POST", ws+"/waits", wait(`"nobody"`), 404, "Project not found: nobody")
	f.owners.down = true
	f.want(agent, "POST", ws+"/waits", wait(`"third-of-them"`), 503, "qits-projects could not be asked")
	f.owners.down = false
	f.want(agent, "GET", ws+"/waits?agent=qits-1", "", 200, `"waits":[]`)
	// Its slug is what the events say, whatever it was called here.
	for _, project := range []string{`"billing"`, `"Billing"`} {
		f.want(agent, "POST", ws+"/waits", wait(project), 201, `{"path":"projectSlug","op":"exact","value":"billing"}`)
	}
	f.want(agent, "POST", ws+"/waits", wait(`null`), 201, "every project counts")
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
	f.owners.reposDown = true
	f.want(admin, "GET", ws+"/workspaces?repositoryId=invoices", "", 503, "qits-githost could not be asked for repository invoices")
	f.want(admin, "GET", ws+"/workspaces", "", 200, `"workspace":{"id":`) // the git host is not asked

	// The list is kept; a project it does not hold is looked up again.
	before := f.owners.lists
	count("/agents?projectId=billing", 1)
	if f.owners.lists != before {
		t.Error("the project list was read again")
	}
	f.owners.extra = map[string]agents.ProjectDecl{uuid.NewString(): {Slug: "new", Name: "New"}}
	count("/agents?projectId=new", 0)
	f.owners.down = true
	f.want(admin, "GET", ws+"/agents?projectId=newer", "", 503, "qits-projects could not be asked for project newer")
}

// Without a repository the list is of every project's active workspaces, or of one project's (qits-5418),
// for whoever may read the list of one repository.
func TestTheWorkspacesOfAllProjects(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	slot := func(project, repository, id string) int64 {
		t.Helper()
		w, err := f.q.InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: id, RepositoryProject: &project, RepositoryName: &repository})
		if err != nil {
			t.Fatal(err)
		}
		return w.ID
	}
	slot("billing", "invoices", lt.RepoID)
	slot("ledger", "ledger", otherRepo)
	gone := slot("ledger", "ledger", otherRepo)
	if _, err := f.life.Service.DB.Exec(t.Context(), "update workspace set status = 'ABANDONED', resolved_at = now() where id = $1", gone); err != nil {
		t.Fatal(err)
	}
	list := func(bearer, query string, want ...string) {
		t.Helper()
		code, body := f.do(bearer, "GET", ws+"/workspaces"+query, "")
		var got struct {
			Entries []struct {
				Workspace struct{ ProjectSlug, Repository string }
			}
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 {
			t.Fatalf("%s: %d %s", query, code, body)
		}
		names := []string{}
		for _, e := range got.Entries {
			names = append(names, e.Workspace.ProjectSlug+"/"+e.Workspace.Repository)
		}
		if strings.Join(names, " ") != strings.Join(want, " ") {
			t.Errorf("%q: %v, want %v", query, names, want)
		}
	}
	list(admin, "", "billing/invoices", "ledger/ledger")
	list(admin, "?project=", "billing/invoices", "ledger/ledger")
	for _, blank := range []string{"?repositoryId=", "?repositoryId=%20", "?repositoryId=&project=ledger"} {
		f.want(admin, "GET", ws+"/workspaces"+blank, "", 404, "Repository not found: ")
	}
	list(admin, "?project=ledger", "ledger/ledger")
	list(admin, "?project=Billing", "billing/invoices")
	list(admin, "?repositoryId=ledger", "ledger/ledger")
	// An agent reads the list of a repository of another project, and so this one.
	agent := f.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Agent)
	list(agent, "?repositoryId=ledger", "ledger/ledger")
	list(agent, "", "billing/invoices", "ledger/ledger")
	f.want(admin, "GET", ws+"/workspaces?project=nobody", "", 404, "Project not found: nobody")
	f.want(admin, "GET", ws+"/workspaces?project="+otherProject, "", 404, "Project not found: "+otherProject)
	f.want(admin, "GET", ws+"/workspaces?project=Twice", "", 409, "Name one by its slug: ledger, third.")
}

// qits-projects asks which of the items it shows have an agent, by either id. An item it deleted
// meanwhile has none, and takes the others' agents from no answer; an item that cannot be looked up
// is not "without an agent" (qits-4935).
func TestAListOfItemsIsAnsweredWhateverIDsItNames(t *testing.T) {
	f := startIDs(t)
	service := f.idp.Mint(t, api.Admin)
	const list = ws + "/agent-dispatches/references?"
	agentsOf := func(query string, want ...store.AgentWorktree) {
		t.Helper()
		code, body := f.do(service, "GET", list+query, "")
		if n := strings.Count(body, `"agentId"`); code != 200 || n != len(want) {
			t.Errorf("%s: %d, %d agents: %s", query, code, n, body)
		}
		if strings.Contains(body, `"workId"`) || strings.Contains(body, `"repositoryId"`) { // readable ones only (qits-4915)
			t.Errorf("%s: a technical id in %s", query, body)
		}
		for _, a := range want {
			for _, part := range []string{a.ID.String(), `"entityId":"` + *a.EntityID + `"`} {
				if !strings.Contains(body, part) {
					t.Errorf("%s: no %s in %s", query, part, body)
				}
			}
		}
	}
	agentsOf("workId="+workOne, f.mine)
	agentsOf("workId=qits-1", f.mine)
	agentsOf("workId=qits-1&workId="+workOne, f.mine)
	agentsOf("workId=qits-1&workId="+workTwo+"&workId=qits-3&workId=qits-99&workId="+uuid.NewString(), f.mine, f.theirs)
	agentsOf("workId=qits-99")
	f.owners.down = true
	agentsOf("workId=qits-1&workId="+workTwo, f.mine, f.theirs) // known by now
	f.want(service, "GET", list+"workId="+workOne+"&workId=ledger-2", "", 503, "qits-projects could not be asked for work item ledger-2")
}

// A second dispatch reaches the agent the first one started, whichever id each of them names, and so
// does every message (qits-4935).
func TestADispatchFindsTheAgentTheOtherIDStarted(t *testing.T) {
	for _, ids := range [][2]string{{workIdle, "qits-3"}, {"qits-3", workIdle}, {"qits-3", "qits-3"}} {
		t.Run(ids[0]+" then "+ids[1], func(t *testing.T) {
			f := startIDs(t)
			service := f.idp.Mint(t, api.Admin)
			dispatch := func(id string) string {
				t.Helper()
				code, body := f.do(service, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/qits-3","workId":"`+id+`"}`)
				var out struct {
					Agent agents.Agent `json:"agent"`
				}
				if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 || strings.Contains(body, workIdle) ||
					!strings.Contains(body, `"entityId":"qits-3"`) {
					t.Fatalf("%s: %d %s", id, code, body)
				}
				return out.Agent.AgentID
			}
			first := dispatch(ids[0])
			if again := dispatch(ids[1]); again != first {
				t.Errorf("%s is the agent %s, %s is %s", ids[0], first, ids[1], again)
			}
			if _, body := f.do(service, "GET", ws+"/agents?state=active", ""); strings.Count(body, `"agentId"`) != 3 { // mine, theirs and this one
				t.Errorf("not one agent more: %s", body)
			}
			f.want(service, "GET", ws+"/agents?workId="+ids[1]+"&state=active", "", 200, first)
			f.want(service, "POST", ws+"/agent-dispatches/delivery", `{"workId":"`+ids[1]+`","text":"x"}`, 200, "")
			f.want(service, "POST", ws+"/agent-dispatches/blocked", `{"workId":"`+ids[1]+`","blocked":true}`, 200, "")
			f.want(service, "POST", ws+"/agent-dispatches/entity", `{"workId":"`+ids[1]+`","blocked":false}`, 200, "")
			f.owners.down = true
			f.want(service, "POST", ws+"/agent-dispatches", `{"repositoryId":"`+lt.RepoID+`","wrapperBranch":"ticket/qits-3","workId":"qits-3"}`,
				200, `"agentId":"`+first+`"`) // the agent's row has both ids of its item
			if _, err := f.life.Service.DB.Exec(t.Context(), `update agent_worktree set work_qualified_id = entity_id where work_qualified_id is null`); err != nil {
				t.Fatal(err)
			}
			f.want(service, "POST", ws+"/agent-dispatches/delivery", `{"workId":"qits-3","text":"y"}`, 200, "")
			f.want(service, "GET", ws+"/agents/QITS-3", "", 200, first)
			f.want(service, "GET", ws+"/agent-dispatches/references?workId=qits-3&workId=qits-99", "", 200, first)
			f.want(service, "GET", ws+"/agents/qits-99", "", 503, "qits-projects could not be asked for work item qits-99")
		})
	}
}

// A project's agents are stated and read by its id or its slug (qits-4935).
func TestAProjectsAgentsAreFoundByItsSlug(t *testing.T) {
	f := startIDs(t)
	service := f.idp.Mint(t, api.System)
	desk := func(context string) string {
		return `{"projectSlug":"billing","repositoryId":"` + lt.RepoID + `","agents":[{"name":"desk","surface":"project.work","state":"RUNNING",` +
			`"token":{"kind":"desk-session","context":"` + context + `"}}]}`
	}
	var before string
	for _, c := range [][2]string{{lt.ProjectID, lt.ProjectID}, {"billing", "billing"}, {lt.ProjectID, "billing"}} {
		code, body := f.do(service, "PUT", ws+"/projects/"+c[0]+"/agents", desk(c[1]))
		if code != 200 || before != "" && body != before {
			t.Errorf("%s with %s: %d %s; before %s", c[0], c[1], code, body, before)
		}
		before = body
		if code, listed := f.do(service, "GET", ws+"/projects/"+c[0]+"/agents", ""); code != 200 || listed != body {
			t.Errorf("%s lists %d %s", c[0], code, listed)
		}
		f.want(service, "GET", ws+"/projects/"+c[0]+"/agents/desk/last-answer", "", 200, `"text":null`)
	}
	f.want(service, "GET", ws+"/projects/ledger/agents", "", 200, "[]")
	f.want(service, "PUT", ws+"/projects/nobody/agents", desk("nobody"), 404, "Project not found: nobody")
	f.owners.down = true
	f.want(service, "GET", ws+"/projects/newer/agents", "", 503, "qits-projects could not be asked for project newer")
}

// A slug never means the project that only has it for its name (qits-4935).
func TestASlugIsNotAnotherProjectsName(t *testing.T) {
	f := startIDs(t)
	service := f.idp.Mint(t, api.Admin)
	named := agents.ProjectDecl{Slug: "x", Name: "New"}
	f.owners.extra = map[string]agents.ProjectDecl{lt.ProjectID: named}
	for id, slug := range map[string]string{lt.RepoID: "x", otherRepo: "new"} {
		repo := f.life.Repos.Byid[id]
		repo.ProjectSlug = slug
		f.life.Repos.Byid[id] = repo
	}
	f.want(service, "GET", ws+"/agents?projectId=new", "", 200, f.mine.ID.String()) // the list is kept from here
	f.owners.extra = map[string]agents.ProjectDecl{lt.ProjectID: named, otherProject: {Slug: "new", Name: "Newer"}}
	f.want(service, "GET", ws+"/agents?projectId=new", "", 200, f.theirs.ID.String())
}

func TestBodiesTakeReadableIDs(t *testing.T) {
	f := startIDs(t)
	admin := f.idp.Mint(t, api.Admin)
	code, body := f.do(admin, "POST", ws+"/agents", `{"repositoryId":"invoices","workId":"QITS-3","instruction":"go"}`)
	var made struct{ Agent agents.Agent }
	if json.Unmarshal([]byte(body), &made) != nil || code != 200 || strings.Contains(body, workIdle) || strings.Contains(body, lt.RepoID) ||
		made.Agent.EntityID == nil || *made.Agent.EntityID != "qits-3" ||
		made.Agent.WrapperBranch != "ticket/qits-3" || made.Agent.RepositoryName == "" || made.Agent.RepositoryName != "invoices" {
		t.Errorf("create: %d %s", code, body)
	}
	f.want(admin, "POST", ws+"/agent-dispatches", `{"repositoryId":"invoices","wrapperBranch":"ticket/qits-4","workId":"qits-4","ticketId":"qits-4"}`,
		200, `"entityId":"qits-4"`)
	unnamed := workUnnamed
	if row, err := f.q.FindActiveAgentByWork(t.Context(), store.FindActiveAgentByWorkParams{WorkID: unnamed}); err != nil || row.TicketID == nil || *row.TicketID != workUnnamed {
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
