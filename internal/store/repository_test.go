package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

// deletedRepository is one of the platform that is gone and whose rows never had a name.
const deletedRepository = "b660ff7f-b087-41c6-a172-4cd8d049cdc0"

// What the version before runs on these tables (release 8c42f93), of the columns that changed.
const (
	oldPush = `insert into agent_branch (agent_id, repository_id, branch, sha, pushed_at) values ($1, $2, $3, $4, now())
		on conflict (agent_id, repository_id, branch) do update set sha = excluded.sha, pushed_at = excluded.pushed_at`
	oldAgent = `insert into agent_worktree (id, repository_id, work_id, entity_id, work_qualified_id, wrapper_branch, created_at)
		values ($1, 'r1', $2, $3, $3, 'b', now())`
	oldRoom = `insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, token_entity, created_at)
		values ($1, 'r1', 'PROJECT', $2, 'qits', $3, 's', $4, 'c', $5, now())`
	oldWait   = `insert into agent_wait (id, desk_project_id, project_slug, label, created_at) values ($1, $2, 'qits', 'w', now())`
	oldPaWait = `insert into agent_wait (id, project_agent_subject, project_agent_project_id, work_id, work_qualified_id, label, created_at)
		values ($1, 'tok', $2, $3, 'qits-1', 'w', now())`
	oldClaim = `insert into standing_agent_claim (id, agent_id, entity_id, qualified_id, archetype) values ($1, $2, $3, $4, 'TICKET')`
	oldSlot  = `insert into workspace (workspace_id, repository_id, project_agents) values ($1, $2, true)`
)

// A database with rows of every kind, also of a deleted repository and also twice under one readable id,
// migrates without a change to one; the version before goes on writing, and finds one row per push.
func TestTheUUIDsBecomeOptionalInADatabaseInUse(t *testing.T) {
	ctx := context.Background()
	pool := testkit.EmptyDatabase(t)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0021"), db.MigrateOptions{})
	must(t, "migrate to V0020", err)
	exec := func(what, sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		must(t, what, err)
	}
	agent, removed := uuid.New(), uuid.New()
	project := uuid.NewString()
	old := func(name string) {
		exec("a room", oldRoom, uuid.New(), project, "room-"+name, "refinement", uuid.NewString())
		exec("a desk", oldRoom, uuid.New(), project, "desk-"+name, "desk-session", nil)
		exec("a desk's wait", oldWait, uuid.New(), project)
		exec("a project agent's wait", oldPaWait, uuid.New(), project, uuid.New())
		exec("a slot", oldSlot, name, name)
		for _, repository := range []string{"r1", deletedRepository} {
			for _, branch := range []string{"x", "y", "x"} {
				exec("a push", oldPush, removed, repository, branch, name)
			}
		}
	}
	exec("an agent", oldAgent, agent, uuid.NewString(), "qits-1")
	exec("an agent", oldAgent, removed, uuid.NewString(), "qits-2")
	exec("its removal", `update agent_worktree set state = 'REMOVED', work_qualified_id = null where id = $1`, removed)
	exec("a claim", oldClaim, uuid.New(), agent, uuid.NewString(), "qits-7")
	exec("a claim without a qualified id", oldClaim, uuid.New(), agent, "e1", "e1")
	// Two open claims on one item: V0019 would have left its index out.
	exec("no index", `drop index uq_standing_agent_claim_open_qualified`)
	exec("a second claim", oldClaim, uuid.New(), agent, uuid.NewString(), "qits-7")
	old("before")

	const contents = `select (select string_agg(a::text, E'\n' order by a.id) from (select id, repository_id, work_id, project_id, token_context, token_entity, state from agent_worktree) a)
		|| (select string_agg(concat_ws('|', agent_id, repository_id, branch, sha, pushed_at), E'\n' order by agent_id, repository_id, branch) from agent_branch)
		|| (select string_agg(concat_ws('|', id, desk_project_id, project_agent_project_id, work_id), E'\n' order by id) from agent_wait)
		|| (select string_agg(concat_ws('|', id, workspace_id, repository_id), E'\n' order by id) from workspace)
		|| (select string_agg(concat_ws('|', id, entity_id, qualified_id), E'\n' order by id) from standing_agent_claim)`
	read := func() (out string) {
		t.Helper()
		must(t, "read", pool.QueryRow(ctx, contents).Scan(&out))
		return out
	}
	before := read()
	_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	must(t, "migrate", err)
	if after := read(); after != before {
		t.Errorf("the rows are\n%s\nbefore\n%s", after, before)
	}

	old("after") // the version before, beside this one or after a rollback
	q := store.New(pool)
	pushes, err := q.ListAgentBranches(ctx, removed)
	must(t, "pushes", err)
	if len(pushes) != 4 {
		t.Errorf("%d rows for four branches", len(pushes))
	}
	for _, p := range pushes {
		if *p.Sha != "after" {
			t.Errorf("%s: %s", p.Repository().Key(), *p.Sha)
		}
	}
	_, err = pool.Exec(ctx, oldAgent, uuid.New(), uuid.NewString(), "qits-1")
	refused(t, "a second agent of one item", err, "23505", "uq_agent_worktree_active_work_qualified")
	_, err = pool.Exec(ctx, oldSlot, "again", "after")
	refused(t, "a second slot", err, "23505", "uq_workspace_active_project_agents")
}

// Rows without the UUIDs: what tells each apart, and what each still has to say.
func TestRowsWithoutUUIDs(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	exec := func(sql string, args ...any) error {
		_, err := pool.Exec(ctx, sql, args...)
		return err
	}
	agent := func(columns, values string, args ...any) error {
		return exec(`insert into agent_worktree (id, repository_project, repository_name, created_at, `+columns+`) values (gen_random_uuid(), 'qits', 'a', now(), `+values+`)`, args...)
	}
	const work, workRow = "work_qualified_id, wrapper_branch", "'qits-1', 'b'"
	const pa, room = "kind, project_slug, agent_name, surface, token_kind", ", token_context, token_entity_qualified_id"
	must(t, "an agent", agent(work, workRow))
	refused(t, "another of the item", agent(work, workRow), "23505", "uq_agent_worktree_active_work_qualified")
	refused(t, "an agent of no item", agent("wrapper_branch", "'b'"), "23514", "ck_agent_worktree_work_fields")
	refused(t, "an agent of no repository", exec(`insert into agent_worktree (id, created_at, work_qualified_id, wrapper_branch) values (gen_random_uuid(), now(), 'qits-2', 'b')`),
		"23514", "ck_agent_worktree_repository")
	refused(t, "a name without its project", exec(`insert into workspace (workspace_id, repository_name) values ('w', 'a')`), "23514", "ck_workspace_repository")
	must(t, "a desk", agent(pa, "'PROJECT', 'qits', 'desk', 's', 'desk-session'"))
	refused(t, "a second desk", agent(pa, "'PROJECT', 'qits', 'Desk', 's', 'desk-session'"), "23505", "uq_agent_worktree_active_slug_name")
	refused(t, "a desk of no project", agent(pa, "'PROJECT', null, 'd', 's', 'desk-session'"), "23514", "ck_agent_worktree_work_fields")
	must(t, "a room", agent(pa+room, "'PROJECT', 'qits', 'room', 's', 'refinement', '7', 'qits-9'"))
	refused(t, "a room without its context", agent(pa+", token_entity_qualified_id", "'PROJECT', 'qits', 'room-2', 's', 'refinement', 'qits-9'"), "23514", "ck_agent_worktree_work_fields")
	refused(t, "a room without its item", agent(pa+", token_context", "'PROJECT', 'qits', 'room-2', 's', 'refinement', '7'"), "23514", "ck_agent_worktree_work_fields")
	refused(t, "a desk with an item", agent(pa+", token_entity_qualified_id", "'PROJECT', 'qits', 'desk-2', 's', 'desk-session', 'qits-9'"), "23514", "ck_agent_worktree_work_fields")

	slot := `insert into workspace (workspace_id, repository_project, repository_name, project_agents) values ($1, 'qits', 'a', true)`
	must(t, "a slot", exec(slot, "w1"))
	refused(t, "a second slot", exec(slot, "w2"), "23505", "uq_workspace_active_project_agents_name")

	wait := func(columns, values string) error {
		return exec(`insert into agent_wait (id, label, created_at, ` + columns + `) values (gen_random_uuid(), 'w', now(), ` + values + `)`)
	}
	must(t, "a desk's wait", wait("project_slug", "'qits'"))
	must(t, "a project agent's", wait("project_agent_subject, project_slug, work_qualified_id", "'tok', 'qits', 'qits-1'"))
	refused(t, "a project agent's without its item", wait("project_agent_subject, project_slug", "'tok', 'qits'"), "23514", "ck_agent_wait_project_agent")
	refused(t, "nobody's", wait("subject_kind", "'OTHER'"), "23514", "ck_agent_wait_holder")
	refused(t, "a desk's and a project agent's", wait("desk_project_id, project_agent_subject, project_slug, work_qualified_id", "gen_random_uuid(), 'tok', 'qits', 'qits-1'"), "23514", "ck_agent_wait_holder")
	q := store.New(pool)
	if n, err := q.CountOpenWaitsOfDesk(ctx, store.CountOpenWaitsOfDeskParams{ProjectSlug: "qits", ProjectID: uuid.New()}); err != nil || n != 1 {
		t.Errorf("the desk has %d waits, %v", n, err)
	}

	claim := `insert into standing_agent_claim (id, agent_id, qualified_id, archetype) select gen_random_uuid(), id, 'qits-7', 'TICKET' from agent_worktree where agent_name = 'desk'`
	must(t, "a claim", exec(claim))
	refused(t, "a second claim", exec(claim), "23505", "uq_standing_agent_claim_open_qualified")
}

// A repository is one, however a row and a caller name it: the UUID decides where both have one.
func TestARepositorysRowsAreFoundByEitherForm(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	both, id, name := store.Repository{RepositoryID: "r1", RepositoryProject: "qits", RepositoryName: "a"}, store.Repository{RepositoryID: "r1"}, store.Repository{RepositoryProject: "qits", RepositoryName: "a"}
	// Another repository that had the name before, and one that has it in another project.
	formerly, elsewhere := store.Repository{RepositoryID: "r0", RepositoryProject: "qits", RepositoryName: "a"}, store.Repository{RepositoryProject: "other", RepositoryName: "a"}
	insert := func(r store.Repository) {
		t.Helper()
		project, name := r.Names()
		w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name})
		must(t, "slot", err)
		if w.Repository() != r || (w.RepositoryNamedAt == nil) != (name == nil) {
			t.Errorf("%+v reads %+v, named at %v", r, w.Repository(), w.RepositoryNamedAt)
		}
	}
	for _, r := range []store.Repository{both, id, name, formerly, elsewhere} {
		insert(r)
	}
	for _, c := range []struct {
		by   store.Repository
		want int
	}{{both, 3}, {id, 2}, {name, 3}, {formerly, 2}, {elsewhere, 1}, {store.Repository{RepositoryID: "r9"}, 0}, {store.Repository{}, 0}} {
		rows, err := q.ListActiveWorkspacesByRepository(ctx, store.ListActiveWorkspacesByRepositoryParams(c.by))
		must(t, "list", err)
		if len(rows) != c.want {
			t.Errorf("%+v finds %d rows, want %d", c.by, len(rows), c.want)
		}
		for _, w := range rows {
			if !w.Repository().Is(c.by) {
				t.Errorf("%+v finds %+v, which Is not", c.by, w.Repository())
			}
		}
	}
}

// A push is one row, whichever form the row and the push have.
func TestAPushIsOneRow(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	for i, forms := range [][2]store.UpsertAgentBranchParams{
		{{RepositoryID: "r1"}, {RepositoryID: "r1", RepositoryProject: "qits", RepositoryName: "a"}},
		{{RepositoryID: "r1", RepositoryProject: "qits", RepositoryName: "a"}, {RepositoryProject: "qits", RepositoryName: "a"}},
		{{RepositoryProject: "qits", RepositoryName: "a"}, {RepositoryID: "r1", RepositoryProject: "qits", RepositoryName: "a"}},
		{{RepositoryProject: "qits", RepositoryName: "a"}, {RepositoryProject: "qits", RepositoryName: "a"}},
	} {
		a := newAgent(t, q, uuid.NewString(), i)
		for n, p := range forms {
			p.AgentID, p.Branch, p.PushedAt, p.Sha = a.ID, "b", at(n), ptr([]string{"s1", "s2"}[n])
			must(t, "push", q.UpsertAgentBranch(ctx, p))
		}
		rows, err := q.ListAgentBranches(ctx, a.ID)
		must(t, "list", err)
		if len(rows) != 1 || *rows[0].Sha != "s2" || rows[0].RepositoryName == nil || *rows[0].RepositoryName != "a" {
			t.Errorf("%d: %+v", i, rows)
		}
	}
	// The branches of a deleted repository keep apart by its UUID.
	a := newAgent(t, q, uuid.NewString(), 9)
	for _, r := range []string{deletedRepository, "r1", deletedRepository} {
		must(t, "push", q.UpsertAgentBranch(ctx, store.UpsertAgentBranchParams{AgentID: a.ID, RepositoryID: r, Branch: "b", PushedAt: at(1)}))
	}
	if rows, err := q.ListAgentBranches(ctx, a.ID); err != nil || len(rows) != 2 {
		t.Errorf("%d rows, %v", len(rows), err)
	}
}
