package agents_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What an answer says of a repository (qits-4915). qits-projects closes work items by it, so what is not
// known must never read as a repository that is gone or another project's.

const strangeRepo, goneRepo, unknownRepo = "00000000-0000-4000-8000-0000000000e1", "00000000-0000-4000-8000-0000000000e2", "00000000-0000-4000-8000-0000000000e3"

// countingGithost is the git host over HTTP: it has repoID and strangeRepo, says of goneRepo that it is gone, and
// fails for unknownRepo.
type countingGithost struct {
	mu    sync.Mutex
	asked []string
	away  bool
	// deleted are the ids it had.
	deleted map[string]bool
}

func (g *countingGithost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := strings.TrimPrefix(r.URL.Path, "/githost/api/repository-records/")
	g.asked = append(g.asked, id)
	row := map[string]string{repoID: `"invoices","projectSlug":"qits"`, strangeRepo: `"ledger","projectSlug":"other"`}[id]
	switch {
	case g.away, id == unknownRepo:
		http.Error(w, "upstream", http.StatusBadGateway)
	case row == "" || g.deleted[id]:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"no-such-repository"}`)
	default:
		_, _ = io.WriteString(w, `{"repository":{"id":"`+id+`","name":`+row+`,"mainBranch":"main"}}`)
	}
}

// calls are the lookups since the last time.
func (g *countingGithost) calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	asked := g.asked
	g.asked = nil
	return asked
}

func (g *countingGithost) set(change func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change()
}

// clock is the service's, moved by hand.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func newGithostEnv(t *testing.T) (*env, *countingGithost, *clock) {
	g, c := &countingGithost{deleted: map[string]bool{}}, &clock{at: time.Now()}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	e := newEnvReading(t, &lifecycle.RepositoryClient{URL: srv.URL})
	e.svc.SetClock(c.now)
	return e, g, c
}

// stood inserts an agent of the item, not running any more, that stands in the repository and pushed a branch to it.
func (e *env) stood(repository string, item *string) string {
	e.t.Helper()
	id := uuid.New()
	work := uuid.NewString()
	e.exec(`insert into agent_worktree (id, repository_id, work_id, entity_id, work_qualified_id, wrapper_branch, state, run_state, created_at)
		values ($1, $2, $3, $4, $4, 'b', 'REMOVED', 'STOPPED', now())`, id, repository, work, item)
	if err := e.q.UpsertAgentBranch(e.t.Context(), store.UpsertAgentBranchParams{AgentID: id, RepositoryID: repository, Branch: "b-1", PushedAt: time.Now()}); err != nil {
		e.t.Fatal(err)
	}
	return id.String()
}

// facts is what the answer says of the repositories of an agent and its one branch, the same of both.
func (e *env) facts(id string) string {
	e.t.Helper()
	a, err := e.svc.Get(e.t.Context(), uuid.MustParse(id))
	if err != nil || len(a.Branches) != 1 {
		e.t.Fatalf("%+v, %v", a, err)
	}
	said := func(name, project string, gone *bool) string {
		if gone != nil && !*gone {
			e.t.Error("repositoryGone is false, not left out")
		}
		return fmt.Sprintf("%s/%s gone=%v", project, name, gone != nil)
	}
	b := a.Branches[0]
	agent, branch := said(a.RepositoryName, a.RepositoryProjectSlug, a.RepositoryGone), said(b.RepositoryName, b.RepositoryProjectSlug, b.RepositoryGone)
	if agent != branch || a.RepositoryID == "" || b.RepositoryID != a.RepositoryID {
		e.t.Errorf("the agent says %q (%s), its branch %q (%s)", agent, a.RepositoryID, branch, b.RepositoryID)
	}
	return agent
}

func (e *env) wantFacts(id, want string) {
	e.t.Helper()
	if got := e.facts(id); got != want {
		e.t.Errorf("says %q, want %q", got, want)
	}
}

const unknown = "/ gone=false"

func TestAnAnswerTellsAnotherProjectsFromGoneFromUnknown(t *testing.T) {
	e, g, _ := newGithostEnv(t)
	// Each is asked for once, for the agent and its branch.
	for repository, want := range map[string]string{repoID: "qits/invoices gone=false", strangeRepo: "other/ledger gone=false", goneRepo: "/ gone=true"} {
		id := e.stood(repository, ptr("qits-1"))
		g.calls()
		e.wantFacts(id, want)
		if n := g.calls(); len(n) != 1 {
			t.Errorf("%s: asked %v", want, n)
		}
	}
	e.wantFacts(e.stood(unknownRepo, ptr("qits-1")), unknown)
}

// What was said is kept ten minutes, and longer while the git host is away; what is gone is asked for each
// time, so a restored repository is back at once, and while the git host is away it is unknown again.
func TestTheRepositoryFactsAreKeptAndForgotten(t *testing.T) {
	e, g, c := newGithostEnv(t)
	strange, lost := e.stood(strangeRepo, ptr("qits-1")), e.stood(goneRepo, ptr("qits-2"))
	e.wantFacts(strange, "other/ledger gone=false")
	e.wantFacts(lost, "/ gone=true")
	g.calls()
	e.wantFacts(strange, "other/ledger gone=false")
	if n := g.calls(); len(n) != 0 {
		t.Errorf("a kept answer asked %v", n)
	}

	g.set(func() { g.away = true })
	c.move(11 * time.Minute)
	e.wantFacts(strange, "other/ledger gone=false")
	e.wantFacts(lost, unknown)
	if n := g.calls(); len(n) != 1 {
		t.Errorf("a git host that just failed was asked %v", n)
	}

	g.set(func() { g.away, g.deleted[strangeRepo] = false, true })
	c.move(2 * time.Minute)
	e.wantFacts(strange, "/ gone=true")
	e.wantFacts(lost, "/ gone=true")
	g.set(func() { g.away = true })
	e.wantFacts(strange, unknown) // the old name does not come back
	g.set(func() { g.away, g.deleted[strangeRepo] = false, false })
	c.move(2 * time.Minute)
	e.wantFacts(strange, "other/ledger gone=false")
}

// A list costs one call for each repository, not for each agent, and the next one within ten minutes only
// those of the repositories that are gone.
func TestAListOf250AgentsAsksForEachRepositoryOnce(t *testing.T) {
	e, g, _ := newGithostEnv(t)
	for i := range 250 {
		e.stood([]string{repoID, strangeRepo, goneRepo}[i%3], ptr(fmt.Sprintf("qits-%d", i+1)))
	}
	for _, want := range []int{3, 1} {
		g.calls()
		list, err := e.svc.List(t.Context(), nil, nil, nil, "")
		if err != nil || len(list) != 250 {
			t.Fatalf("%d agents, %v", len(list), err)
		}
		if n := g.calls(); len(n) != want {
			t.Errorf("asked %v, want %d calls", n, want)
		}
	}
}

// An agent dispatched while qits-projects was away has no qualified id of its own yet: an answer to a
// question by the item's qualified id says it, others as soon as the background pass stored it.
func TestTheItemsQualifiedIDIsFilledLater(t *testing.T) {
	e, _, _ := newGithostEnv(t)
	id := e.stood(repoID, nil)
	e.projects.mu.Lock()
	e.projects.items["qits-7"] = agents.WorkItem{ID: e.row(id).Item(), QualifiedID: "qits-7", ProjectID: projectID}
	e.projects.mu.Unlock()
	named := func(what string, list []agents.Agent, err error, want string) {
		t.Helper()
		if err != nil || len(list) != 1 || list[0].AgentID != id || deref(list[0].EntityID) != want {
			t.Errorf("%s: %+v, %v", what, list, err)
		}
	}
	list, err := e.svc.Referencing(t.Context(), []string{"qits-9", "qits-7"})
	named("the references by the qualified id", list, err, "qits-7")
	list, err = e.svc.List(t.Context(), ptr("qits-7"), nil, nil, "")
	named("the list by the qualified id", list, err, "qits-7")
	list, err = e.svc.List(t.Context(), nil, nil, ptr(apigen.AgentStateRemoved.String()), "")
	named("a list of all", list, err, "")
	e.exec("update agent_worktree set work_qualified_id = 'qits-7' where id = $1", id)
	list, err = e.svc.List(t.Context(), nil, nil, nil, "")
	named("a list of all, later", list, err, "qits-7")
	e.exec("update agent_worktree set entity_id = 'QITS-7' where id = $1", id)
	list, err = e.svc.List(t.Context(), nil, nil, nil, "")
	named("one its dispatch named", list, err, "QITS-7")
}
