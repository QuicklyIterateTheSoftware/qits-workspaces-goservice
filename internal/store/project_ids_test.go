package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The queries of the version before that name a project's UUID, as it sent them. $1 is the slug it knows, "" for
// none, $2 the UUID.
const (
	oldSlugOf = `select slug from (
		select project_slug as slug from agent_worktree where lower(project_id) = lower($1::text) and project_slug <> ''
		union all
		select project_slug from agent_wait where coalesce(desk_project_id, project_agent_project_id)::text = lower($1::text) and project_slug <> ''
	) s limit 1`
	oldAgents = `select count(*) from agent_worktree where kind = any($3) and state = 'ACTIVE' and (project_slug = nullif($1::text, '')
		or (lower(project_id) = lower($2::text) and ($1::text = '' or coalesce(project_slug, '') = '')))`
	oldDeskWaits = `select count(*) from agent_wait where agent_id is null and project_agent_subject is null and (project_slug = nullif($1::text, '')
		or (desk_project_id = $2::uuid and ($1::text = '' or project_slug is null)))`
	oldAgentWaits = `select count(*) from agent_wait where project_agent_subject = 'tok' and (project_slug = nullif($1::text, '')
		or (project_agent_project_id = $2::uuid and ($1::text = '' or project_slug is null)))`
	oldInsertStanding = `insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, surface, harness, state, run_state, created_at, queued_at)
		values (gen_random_uuid(), 'r1', 'STANDING', $1, $2, $3, 's', 'CLAUDE', 'ACTIVE', 'QUEUED', now(), now())`

	dropProjectIDs = `alter table agent_worktree drop column project_id; alter table agent_wait drop column desk_project_id, drop column project_agent_project_id`
)

// projectRows are rows of the project of every kind that names one, as this version writes them.
func projectRows(t *testing.T, pool *db.Pool, project uuid.UUID, slug string) {
	t.Helper()
	ctx := context.Background()
	q := store.New(pool)
	slot, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: slug})
	must(t, "slot", err)
	agent := func(insert func(q *store.Queries) (store.AgentWorktree, error)) {
		t.Helper()
		must(t, "agent", pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			a, err := insert(store.New(tx))
			if err != nil {
				return err
			}
			return store.New(tx).KeepAgentProjectID(ctx, a.ID, project.String())
		}))
	}
	agent(func(q *store.Queries) (store.AgentWorktree, error) {
		return q.InsertAdhocAgent(ctx, adhocAgent(slot.ID, slug, "fox", 1))
	})
	agent(func(q *store.Queries) (store.AgentWorktree, error) {
		return q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: &slug, AgentName: ptr("developer"),
			Surface: ptr("project.agent"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at(1), QueuedAt: ptr(at(1))})
	})
	for kind, context := range map[string]string{"desk-delivery": project.String(), "named-agent": project.String(), "refinement": "7"} {
		in := store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: &slug, AgentName: &kind, Surface: ptr("s"), TokenKind: &kind,
			TokenContext: &context, Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: at(1)}
		if kind == "refinement" {
			in.TokenEntityQualifiedID = ptr(slug + "-7")
		}
		agent(func(q *store.Queries) (store.AgentWorktree, error) { return q.InsertProjectAgent(ctx, in) })
	}
	for _, p := range []store.InsertWaitParams{
		{Label: "desk"}, {Label: "project agent", ProjectAgentSubject: ptr("tok"), WorkQualifiedID: ptr(slug + "-1")},
	} {
		p.ID, p.ProjectSlug, p.CreatedAt = uuid.New(), &slug, at(1)
		insertWait(t, q, p)
		must(t, "the wait's UUID", q.KeepWaitProjectID(ctx, p.ID, project))
	}
}

// A project's agents and waits are found by its slug, whether their UUIDs are there, are missing or have no
// column any more, as the next release leaves them.
func TestAProjectsRowsAreFoundByItsSlug(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]string{
		"with the UUIDs":      `select 1`,
		"without":             `update agent_worktree set project_id = null; update agent_wait set desk_project_id = null, project_agent_project_id = null`,
		"without the columns": dropProjectIDs,
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.Database(t)
			q := store.New(pool)
			projectRows(t, pool, uuid.New(), "ledger")
			_, err := pool.Exec(ctx, change)
			must(t, name, err)
			project := uuid.New()
			projectRows(t, pool, project, "qits") // the columns' absence stops no writing either

			for what, want := range map[string]struct {
				n    int
				list func() (int, error)
			}{
				"desk, UI builder, room": {3, func() (int, error) { l, err := q.ListActiveProjectAgents(ctx, "qits"); return len(l), err }},
				"developer and ad-hoc":   {2, func() (int, error) { l, err := q.ListActiveNamedAgentsByProject(ctx, "qits"); return len(l), err }},
				"desk's waits": {1, func() (int, error) {
					l, err := q.ListWaitsOfDesk(ctx, store.ListWaitsOfDeskParams{ProjectSlug: "qits"})
					return len(l), err
				}},
				"desk's open waits": {1, func() (int, error) { n, err := q.CountOpenWaitsOfDesk(ctx, "qits"); return int(n), err }},
				"project agent's waits": {1, func() (int, error) {
					l, err := q.ListWaitsOfProjectAgent(ctx, store.ListWaitsOfProjectAgentParams{Subject: "tok", ProjectSlug: "qits"})
					return len(l), err
				}},
				"of no project": {0, func() (int, error) { l, err := q.ListActiveProjectAgents(ctx, ""); return len(l), err }},
			} {
				if n, err := want.list(); err != nil || n != want.n {
					t.Errorf("%s: %d %v, want %d", what, n, err, want.n)
				}
			}
			for _, agent := range []string{"desk-delivery", "named-agent", "refinement"} {
				if a, err := q.FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: "qits", AgentName: agent}); err != nil || *a.ProjectSlug != "qits" {
					t.Errorf("%s: %v", agent, err)
				}
			}
			// The desk's row tells the two ids of its project; a room's context is no project.
			if slug, err := q.FindProjectSlug(ctx, project.String()); err != nil || slug != "qits" {
				t.Errorf("the slug is %q %v", slug, err)
			}
			if id, err := q.FindProjectIDBySlug(ctx, "qits"); err != nil || id != project.String() {
				t.Errorf("the UUID is %q %v", id, err)
			}
			if slug, err := q.FindProjectSlug(ctx, "7"); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("a room is the project %q %v", slug, err)
			}
			if w, err := q.WaitsWithoutSlug(ctx, 10); err != nil || len(w) != 0 {
				t.Errorf("without a slug: %v %v", w, err)
			}
		})
	}
}

// The version before finds the rows of this one, by the slug and by the UUID alone.
func TestTheVersionBeforeFindsWhatThisOneWrites(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	project := uuid.New()
	projectRows(t, pool, uuid.New(), "ledger")
	projectRows(t, pool, project, "qits")
	// With a named agent or a wait alone, too.
	for _, rows := range []string{"select 1", "delete from agent_worktree", "delete from agent_wait where project_agent_subject is null"} {
		tx, err := pool.Begin(ctx)
		must(t, "begin", err)
		_, err = tx.Exec(ctx, rows)
		must(t, rows, err)
		var slug string
		if err := tx.QueryRow(ctx, oldSlugOf, project).Scan(&slug); err != nil || slug != "qits" {
			t.Errorf("%s: the slug is %q %v", rows, slug, err)
		}
		must(t, "rollback", tx.Rollback(ctx))
	}
	count := func(what string, want int, sql string, args ...any) {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil || n != want {
			t.Errorf("%s of %q: %d %v, want %d", what, args[0], n, err, want)
		}
	}
	for _, slug := range []string{"qits", ""} {
		count("project agents", 3, oldAgents, slug, project, []string{"PROJECT"})
		count("named agents", 2, oldAgents, slug, project, []string{"STANDING", "ADHOC"})
		count("the desk's waits", 1, oldDeskWaits, slug, project)
		count("the project agent's", 1, oldAgentWaits, slug, project)
	}
}

// One name is ACTIVE once in a project, whichever of the two versions writes first, and while the other's
// transaction is still open.
func TestTheTwoVersionsShareTheNamesOfAProject(t *testing.T) {
	ctx := context.Background()
	project := uuid.New()
	oldInsert := func(slug string) func(tx pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, oldInsertStanding, project.String(), slug, "Developer")
			return err
		}
	}
	newInsert := func(tx pgx.Tx) error {
		q := store.New(tx)
		a, err := q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: ptr("qits"),
			AgentName: ptr("developer"), Surface: ptr("project.agent"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at(1), QueuedAt: ptr(at(1))})
		if err != nil {
			return err
		}
		return q.KeepAgentProjectID(ctx, a.ID, project.String())
	}
	for name, c := range map[string]struct {
		first, second func(pgx.Tx) error
		index         string
	}{
		"the old one first":                {oldInsert("qits"), newInsert, "uq_agent_worktree_active_slug_name"},
		"the new one first":                {newInsert, oldInsert("qits"), "uq_agent_worktree_active_name"},
		"the old one's row has no slug":    {oldInsert(""), newInsert, "uq_agent_worktree_active_name"},
		"the old one's second has no slug": {newInsert, oldInsert(""), "uq_agent_worktree_active_name"},
	} {
		t.Run(name, func(t *testing.T) {
			pool := testkit.Database(t)
			tx, err := pool.Begin(ctx)
			must(t, "begin", err)
			defer func() { _ = tx.Rollback(ctx) }() // or the pool never closes after a failure
			must(t, "first", c.first(tx))
			second := make(chan error, 1)
			go func() { second <- pgx.BeginFunc(ctx, pool, c.second) }()
			select {
			case err := <-second:
				t.Errorf("did not wait for the first: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			must(t, "commit", tx.Commit(ctx))
			select {
			case err := <-second:
				refused(t, name, err, "23505", c.index)
			case <-time.After(20 * time.Second):
				t.Fatal("never answered")
			}
		})
	}
}
