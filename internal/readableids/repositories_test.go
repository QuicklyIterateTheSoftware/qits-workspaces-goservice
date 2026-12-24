package readableids_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// deleted is the repository of the platform that is gone and whose rows never had a name.
const wrapper, library, deleted = "00000000-0000-4000-8000-000000000013", "00000000-0000-4000-8000-000000000014", "b660ff7f-b087-41c6-a172-4cd8d049cdc0"

// githost is the git host: the names by UUID.
type githost struct {
	names map[string]string
	down  bool
	asked []string
}

func (g *githost) Find(_ context.Context, key string) (lifecycle.Repository, bool, error) {
	g.asked = append(g.asked, key)
	if g.down {
		return lifecycle.Repository{}, false, errors.New("the git host did not answer")
	}
	name, ok := g.names[key]
	return lifecycle.Repository{ID: key, Name: name, ProjectSlug: "qits"}, ok, nil
}

func (e *env) named(g *githost) *readableids.Filler {
	f := e.filler()
	f.Repositories = g
	return f
}

// inRepository inserts a live agent of a repository as the version before the columns does.
func (e *env) inRepository(repository, state string) uuid.UUID {
	e.Helper()
	id := uuid.New()
	e.exec(`insert into agent_worktree (id, repository_id, work_id, work_qualified_id, wrapper_branch, state, created_at) values ($1, $2, $3, $4, 'b', $5, now())`,
		id, repository, uuid.NewString(), "qits-"+id.String()[:4]+"-1", state)
	return id
}

func (e *env) pushed(agent uuid.UUID, repository, branch string) {
	e.Helper()
	if err := e.q.UpsertAgentBranch(e.Context(), store.UpsertAgentBranchParams{AgentID: agent, RepositoryID: repository, Branch: branch, PushedAt: time.Now()}); err != nil {
		e.Fatal(err)
	}
}

func (e *env) renamed(g *githost, id, from, to string, at time.Time) error {
	raw, _ := json.Marshal(map[string]string{"projectId": "qits", "repositoryId": id, "oldName": from, "newName": to, "renamedAt": at.UTC().Format(time.RFC3339Nano)})
	return (&readableids.Renames{DB: e.db, Repositories: g, Now: func() time.Time { return e.clock }}).Listener().
		Handle(e.Context(), nil, eventstream.Frame{ID: uuid.NewString(), Name: readableids.EventRepositoryRenamed, Payload: string(raw), OccurredAt: at})
}

// names are the names in a table, sorted, "-" for none.
func (e *env) names(table string) string {
	e.Helper()
	rows, err := e.db.Query(e.Context(), "select coalesce(repository_project || '/' || repository_name, '-') from "+table)
	if err != nil {
		e.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			e.Fatal(err)
		}
		out = append(out, n)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// Rows of all three tables get the names; each repository is asked for once. A deleted one stays without
// a name, collides with nothing and is not asked for again within the day.
func TestRepositoryNamesAreFilled(t *testing.T) {
	e := newEnv(t)
	g := &githost{names: map[string]string{wrapper: "qits-qits", library: "qits-lib"}}
	a, removed := e.inRepository(wrapper, apigen.AgentStateActive.String()), e.inRepository(deleted, apigen.AgentStateRemoved.String())
	e.pushed(a, library, "x")
	e.pushed(removed, deleted, "x")
	e.pushed(removed, deleted, "y")
	e.exec(`insert into workspace (workspace_id, repository_id) values ('ws-1', $1)`, wrapper)

	f := e.named(g)
	if n := e.count(f); n["agent_repository"] != [2]int64{1, 0} || n["workspace_repository"] != [2]int64{1, 0} || n["branch_repository"] != [2]int64{1, 0} {
		t.Errorf("before: %v", n)
	}
	e.pass(f)
	if a, w, b := e.names("agent_worktree"), e.names("workspace"), e.names("agent_branch"); a != "- qits/qits-qits" || w != "qits/qits-qits" || b != "- - qits/qits-lib" {
		t.Errorf("names: %q, %q, %q", a, w, b)
	}
	if n := e.count(f); len(n) != 0 {
		t.Errorf("after: %v", n)
	}
	e.pass(f)
	e.pass(e.named(g))
	if len(g.asked) != 3 {
		t.Errorf("asked for %v, want each of the three once", g.asked)
	}

	// A missed event is made good within a day.
	g.names[library] = "qits-newlib"
	e.clock = e.clock.Add(25 * time.Hour)
	e.pass(f)
	if b := e.names("agent_branch"); b != "- - qits/qits-newlib" {
		t.Errorf("after a day: %q", b)
	}
	// A repository deleted later keeps the name it had.
	delete(g.names, library)
	e.clock = e.clock.Add(25 * time.Hour)
	e.pass(f)
	if b := e.names("agent_branch"); b != "- - qits/qits-newlib" {
		t.Errorf("after the deletion: %q", b)
	}
}

func TestTheGitHostIsAway(t *testing.T) {
	e := newEnv(t)
	g := &githost{down: true, names: map[string]string{wrapper: "qits-qits"}}
	e.inRepository(wrapper, apigen.AgentStateActive.String())
	f := e.named(g)
	e.pass(f)
	e.clock = e.clock.Add(6 * time.Minute)
	e.pass(f)
	if n := strings.Count(e.log.String(), "could not be asked"); n != 1 || len(g.asked) != 2 {
		t.Errorf("logged %d times, asked %v", n, g.asked)
	}
	g.down, e.clock = false, e.clock.Add(6*time.Minute)
	e.pass(f)
	if a := e.names("agent_worktree"); a != "qits/qits-qits" {
		t.Errorf("names %q", a)
	}
}

// Rows with the UUID get the name of today, whatever the order of the events; one delivered twice changes nothing.
func TestARenameIsFollowed(t *testing.T) {
	e := newEnv(t)
	g := &githost{names: map[string]string{library: "one"}}
	a := e.inRepository(wrapper, apigen.AgentStateActive.String())
	e.pushed(a, library, "x")
	e.pass(e.named(g))
	e.clock = e.clock.Add(time.Minute)
	g.names[library] = "three"
	for _, ev := range [][2]string{{"two", "three"}, {"one", "two"}, {"one", "two"}} {
		e.clock = e.clock.Add(time.Second)
		if err := e.renamed(g, library, ev[0], ev[1], e.clock); err != nil {
			t.Fatal(err)
		}
	}
	if b := e.names("agent_branch"); b != "qits/three" {
		t.Errorf("names %q", b)
	}
	g.down = true
	if err := e.renamed(g, library, "three", "four", e.clock); err == nil {
		t.Error("an event nobody could be asked about is not delivered again")
	}
}

// Rows without the UUID follow by the old name; one written after the rename has it from another
// repository and stays; the rows of a repository that is gone and had the new name make way.
func TestARenameIsFollowedWithoutUUIDs(t *testing.T) {
	e := newEnv(t)
	g := &githost{names: map[string]string{library: "new"}}
	a := e.inRepository(wrapper, apigen.AgentStateActive.String())
	at := time.Now()
	row := func(name, branch string, named time.Time) {
		e.exec(`insert into agent_branch (agent_id, repository_project, repository_name, repository_named_at, branch, pushed_at) values ($1, 'qits', $2, $3, $4, now())`, a, name, named, branch)
	}
	row("old", "x", at.Add(-time.Hour))
	row("old", "later", at.Add(time.Hour))
	row("new", "x", at.Add(-2*time.Hour))
	row("other", "x", at.Add(-time.Hour))
	e.exec(`insert into agent_worktree (id, repository_project, repository_name, work_id, wrapper_branch, created_at) values ($1, 'qits', 'old', 'w', 'b', now())`, uuid.New())
	e.exec(`insert into workspace (workspace_id, repository_project, repository_name) values ('ws-1', 'qits', 'old')`)
	e.exec(`insert into workspace (workspace_id, repository_project, repository_name) values ('ws-2', 'other', 'old')`)
	for range 2 {
		if err := e.renamed(g, library, "old", "new", at); err != nil {
			t.Fatal(err)
		}
	}
	if a, w, b := e.names("agent_worktree"), e.names("workspace"), e.names("agent_branch"); a != "- qits/new" || w != "other/old qits/new" || b != "qits/new qits/old qits/other" {
		t.Errorf("names: %q, %q, %q", a, w, b)
	}
}

// A row somebody holds is not waited for: the event comes again.
func TestARenameOfABusyRowComesAgain(t *testing.T) {
	e := newEnv(t)
	g := &githost{names: map[string]string{wrapper: "qits-qits"}}
	id := e.inRepository(wrapper, apigen.AgentStateActive.String())
	tx, err := e.db.Begin(e.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(e.Context(), "select 1 from agent_worktree where id = $1 for update", id); err != nil {
		t.Fatal(err)
	}
	if err := e.renamed(g, wrapper, "old", "qits-qits", time.Now()); err == nil {
		t.Error("the busy row was passed over in silence")
	}
	if err := tx.Rollback(e.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.renamed(g, wrapper, "old", "qits-qits", e.clock); err != nil {
		t.Fatal(err)
	}
	if n := e.names("agent_worktree"); n != "qits/qits-qits" {
		t.Errorf("names %q", n)
	}
}
