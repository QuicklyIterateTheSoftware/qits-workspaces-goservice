package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// V0045 drops the technical project ids (qits-5404). What the version before runs that this one does not, as it
// sent it: it runs beside this one during the deployment, and is the way back.
const (
	oldHasColumn = `select exists (select 1 from pg_attribute
		where attrelid = to_regclass($1) and attname = $2 and not attisdropped)`
	oldKeepAgent = `update agent_worktree set project_id = $2 where id = $1`
	oldKeepWait  = `update agent_wait set
		desk_project_id = case when project_agent_subject is null then $2::uuid end,
		project_agent_project_id = case when project_agent_subject is not null then $2::uuid end
		where id = $1`
	oldFillWait = `update agent_wait set project_slug = 'qits'
		where id in (select w.id from agent_wait w where w.id = any($1::uuid[]) and w.project_slug is null for update skip locked)`
	oldMarkWait = `update agent_wait set project_unknown_at = now()
		where id in (select w.id from agent_wait w
		where w.id = any($1::uuid[]) and w.project_slug is null and w.project_unknown_at is null for update skip locked)`
	oldCountMissing = `select count(*), count(project_unknown_at) from agent_wait
		where state = 'OPEN' and agent_id is null and project_slug is null`
	oldCanGo = `select
		(select count(*) from agent_worktree where state = 'ACTIVE' and kind not in ('WORK', 'WORKER') and coalesce(project_slug, '') = '')::bigint
		+ (select count(*) from agent_wait where state = 'OPEN' and agent_id is null and coalesce(project_slug, '') = '')::bigint,
		(to_regclass('uq_agent_worktree_active_slug_name') is not null)::int::bigint`
)

// oldKeep writes the project's UUID to a new row as the version before does, in the transaction of the insert.
func oldKeep(ctx context.Context, tx pgx.Tx, table string, id, project uuid.UUID) error {
	column, update := "project_id", oldKeepAgent
	if table == "agent_wait" {
		column, update = "desk_project_id", oldKeepWait
	}
	var has bool
	if err := tx.QueryRow(ctx, oldHasColumn, table, column).Scan(&has); err != nil || !has {
		return err
	}
	_, err := tx.Exec(ctx, update, id, project.String())
	return err
}

// projectRows are rows of the project of every kind that names one, as the version before writes them, with the
// UUIDs where they have a column. Its inserts are this version's.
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
			return oldKeep(ctx, tx, "agent_worktree", a.ID, project)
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
		must(t, p.Label, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := store.New(tx).InsertWait(ctx, p); err != nil {
				return err
			}
			return oldKeep(ctx, tx, "agent_wait", p.ID, project)
		}))
	}
}

// A project's agents and waits are found by its slug.
func TestAProjectsRowsAreFoundByItsSlug(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	project := uuid.New()
	projectRows(t, pool, uuid.New(), "ledger")
	projectRows(t, pool, project, "qits")
	for what, want := range map[string]struct {
		n    int
		list func() (int, error)
	}{
		"desk, refiner, room":  {3, func() (int, error) { l, err := q.ListActiveProjectAgents(ctx, "qits"); return len(l), err }},
		"developer and ad-hoc": {2, func() (int, error) { l, err := q.ListActiveNamedAgentsByProject(ctx, "qits"); return len(l), err }},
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
	// UpdateProjectAgent renames agent_name in place when non-blank, and keeps it when nil (qits-6153).
	named, err := q.FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: "qits", AgentName: "named-agent"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{
		ID: named.ID, RepositoryID: named.Repository().RepositoryID,
		RepositoryProject: named.RepositoryProject, RepositoryName: named.RepositoryName,
		ProjectSlug: named.ProjectSlug, AgentName: ptr("refiner"), Surface: ptr("project.refiner"),
		TokenKind: named.TokenKind, TokenContext: named.TokenContext,
	}); err != nil {
		t.Fatalf("rename agent_name: %v", err)
	}
	if got, err := q.FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: "qits", AgentName: "refiner"}); err != nil || got.ID != named.ID {
		t.Fatalf("after rename: got=%+v err=%v", got, err)
	}
	if _, err := q.UpdateProjectAgent(ctx, store.UpdateProjectAgentParams{
		ID: named.ID, RepositoryID: named.Repository().RepositoryID,
		RepositoryProject: named.RepositoryProject, RepositoryName: named.RepositoryName,
		ProjectSlug: named.ProjectSlug, Surface: ptr("project.refiner"),
		TokenKind: named.TokenKind, TokenContext: named.TokenContext,
	}); err != nil {
		t.Fatalf("keep agent_name when nil: %v", err)
	}
	if got, err := q.FindActiveProjectAgent(ctx, store.FindActiveProjectAgentParams{ProjectSlug: "qits", AgentName: "refiner"}); err != nil || got.ID != named.ID {
		t.Fatalf("after nil AgentName update: got=%+v err=%v", got, err)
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
}

// Rows of V0044 that no query of a version writes any more. $1 is the project's UUID.
var oldRows = []string{
	`insert into agent_worktree (id, repository_id, work_id, wrapper_branch, created_at) values (gen_random_uuid(), 'r1', 'w1', 'b', now()), (gen_random_uuid(), 'r1', 'w2', 'b', now())`,
	`update agent_worktree set state = 'REMOVED' where work_id = 'w2'`,
	`insert into agent_worktree (id, repository_id, kind, agent_name, created_at) values (gen_random_uuid(), 'r1', 'WORKER', 'worker-1', now())`,
	`insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, created_at)
		values (gen_random_uuid(), 'r1', 'PROJECT', $1::text, 'qits', 'session', 's', 'desk-session', $1::text, now())`,
	`insert into agent_wait (id, agent_id, label, created_at) select gen_random_uuid(), id, 'an agent', now() from agent_worktree where work_id = 'w1'`,
	// Ended, and their project was never known by a slug; one has an empty one.
	`insert into agent_worktree (id, repository_id, kind, state, project_id, agent_name, wrapper_branch, created_at)
		values (gen_random_uuid(), 'r1', 'ADHOC', 'REMOVED', $1::text, 'fox', 'b', now())`,
	`insert into agent_worktree (id, repository_id, kind, state, agent_name, created_at) values (gen_random_uuid(), 'r1', 'STANDING', 'REMOVED', 'old', now())`,
	`insert into agent_worktree (id, repository_id, kind, state, project_id, agent_name, surface, token_kind, token_context, token_entity, created_at)
		select gen_random_uuid(), 'r1', 'PROJECT', s, $1::text, 'lost', 's', k, $1::text, case when k = 'refinement' then 'w9' end, now()
		from unnest(array['desk-delivery', 'desk-session', 'named-agent', 'refinement']) k, unnest(array['OBSOLETE', 'REMOVED']) s`,
	`insert into agent_wait (id, desk_project_id, label, state, closed_at, project_unknown_at, created_at)
		select gen_random_uuid(), $1::text::uuid, 'desk', s, now(), now(), now() from unnest(array['MATCHED', 'TIMED_OUT', 'BROKEN', 'CANCELLED']) s`,
	`insert into agent_wait (id, project_agent_subject, project_agent_project_id, work_qualified_id, label, state, closed_at, created_at)
		values (gen_random_uuid(), 'tok', $1::text::uuid, 'qits-1', 'agent', 'MATCHED', now(), now())`,
	`insert into agent_wait (id, project_slug, label, state, closed_at, created_at) values (gen_random_uuid(), '', 'desk', 'MATCHED', now(), now())`,
}

// databaseInUse is a database at V0044 with rows of every kind, ended and not. The UUID of lost is known by no slug.
func databaseInUse(t *testing.T, lost uuid.UUID) *db.Pool {
	t.Helper()
	ctx := context.Background()
	pool := testkit.EmptyDatabase(t)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0045"), db.MigrateOptions{})
	must(t, "migrate to V0044", err)
	laterColumns(t, pool)
	projectRows(t, pool, uuid.New(), "qits")
	for _, sql := range oldRows {
		var args []any
		if strings.Contains(sql, "$1") {
			args = []any{lost.String()}
		}
		_, err := pool.Exec(ctx, sql, args...)
		must(t, sql, err)
	}
	return pool
}

func lines(t *testing.T, pool *db.Pool, sql string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), sql)
	must(t, sql, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(t, sql, err)
	return out
}

// schemaOf is all that hangs on the tables of the schema, a line each.
func schemaOf(t *testing.T, pool *db.Pool) []string {
	return lines(t, pool, `with r as (select oid, relname, relkind from pg_class where relnamespace = current_schema()::regnamespace)
		select 'constraint ' || conname || ' ' || pg_get_constraintdef(oid) from pg_constraint where connamespace = current_schema()::regnamespace
		union all select 'index ' || indexname || ' ' || indexdef from pg_indexes where schemaname = current_schema()
		union all select 'column ' || r.relname || '.' || attname || ' ' || format_type(atttypid, atttypmod) || ' ' || attnotnull || ' '
			|| coalesce(pg_get_expr(adbin, adrelid), '') from r join pg_attribute on attrelid = r.oid and attnum > 0 and not attisdropped
			left join pg_attrdef on adrelid = r.oid and adnum = attnum where relkind = 'r'
		union all select 'relation ' || relname || ' ' || relkind::text from r
		union all select 'trigger ' || tgname from pg_trigger join r on r.oid = tgrelid where not tgisinternal
		union all select 'function ' || proname from pg_proc where pronamespace = current_schema()::regnamespace
		order by 1`)
}

// rowsOf are the rows without the dropped columns, each with its place in the table: a row that was written has another.
func rowsOf(t *testing.T, pool *db.Pool) []string {
	return lines(t, pool, `select 'agent ' || xmin || ctid::text || (to_jsonb(a) - 'project_id')::text from agent_worktree a
		union all select 'wait ' || xmin || ctid::text || (to_jsonb(w) - 'desk_project_id' - 'project_agent_project_id')::text from agent_wait w order by 1`)
}

func without(all, those []string) (out []string) {
	for _, s := range all {
		if !slices.Contains(those, s) {
			out = append(out, s)
		}
	}
	return out
}

// Only what names the columns goes, each check and index of it has its successor on the slug, and no row is touched.
func TestTheProjectIDsAreDroppedAndNothingElse(t *testing.T) {
	ctx := context.Background()
	lost := uuid.New()
	pool := databaseInUse(t, lost)
	schema, rows := schemaOf(t, pool), rowsOf(t, pool)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0046"), db.MigrateOptions{})
	must(t, "migrate", err)
	after := schemaOf(t, pool)

	names := func(lines []string) (out []string) {
		for _, l := range lines {
			f := strings.Fields(l)
			out = append(out, f[0]+" "+f[1])
		}
		return out
	}
	checks := []string{"constraint ck_agent_wait_holder", "constraint ck_agent_wait_project_agent", "constraint ck_agent_worktree_work_fields"}
	gone := append(slices.Clone(checks), "column agent_wait.desk_project_id", "column agent_wait.project_agent_project_id", "column agent_worktree.project_id",
		"index ix_agent_wait_desk", "index uq_agent_worktree_active_name", "relation ix_agent_wait_desk", "relation uq_agent_worktree_active_name")
	slices.Sort(gone)
	if got := names(without(schema, after)); !slices.Equal(got, gone) {
		t.Errorf("gone or changed are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(gone, "\n"))
	}
	if got := names(without(after, schema)); !slices.Equal(got, checks) {
		t.Errorf("new are %q, want %q", got, checks)
	}
	for _, successor := range []string{"uq_agent_worktree_active_slug_name", "ix_agent_wait_project"} {
		if !slices.Contains(names(after), "index "+successor) {
			t.Errorf("no index %s", successor)
		}
	}
	if got := rowsOf(t, pool); !slices.Equal(got, rows) {
		t.Errorf("the rows are\n%s\nbefore\n%s", strings.Join(got, "\n"), strings.Join(rows, "\n"))
	}
	// The project of the ended rows has no slug, and above all not its UUID.
	if slug, err := store.New(pool).FindProjectSlug(ctx, lost.String()); err != nil || slug != "qits" {
		t.Errorf("the slug is %q %v", slug, err)
	}
	_, err = pool.Exec(ctx, "delete from agent_worktree where agent_name = 'session'")
	must(t, "delete", err)
	if slug, err := store.New(pool).FindProjectSlug(ctx, lost.String()); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a project nobody knows has the slug %q %v", slug, err)
	}
}

// What a living row without a slug, or a slug without the index, stops: nothing is changed then.
func TestTheProjectIDsStayWhileTheyAreNeeded(t *testing.T) {
	const agent = `insert into agent_worktree (id, repository_id, kind, project_id, project_slug, agent_name, wrapper_branch, surface, token_kind, created_at) values `
	for name, c := range map[string]struct{ change, says string }{
		"an ad-hoc agent":  {agent + `(gen_random_uuid(), 'r1', 'ADHOC', 'p', null, 'x', 'b', null, null, now())`, "1 ACTIVE agents and 0 OPEN waits have no project_slug, and the unique index on the slug is there"},
		"a standing agent": {agent + `(gen_random_uuid(), 'r1', 'STANDING', 'p', '', 'x', null, null, null, now())`, "1 ACTIVE agents and 0 OPEN waits"},
		"two project agents and a desk's wait": {agent + `(gen_random_uuid(), 'r1', 'PROJECT', 'p', null, 'x', null, 's', 'desk-session', now()), (gen_random_uuid(), 'r1', 'PROJECT', 'p', null, 'y', null, 's', 'named-agent', now());
			insert into agent_wait (id, desk_project_id, label, created_at) values (gen_random_uuid(), gen_random_uuid(), 'w', now())`, "2 ACTIVE agents and 1 OPEN waits"},
		"a project agent's wait":           {`insert into agent_wait (id, project_agent_subject, project_agent_project_id, work_qualified_id, label, created_at) values (gen_random_uuid(), 'tok', gen_random_uuid(), 'qits-1', 'w', now())`, "0 ACTIVE agents and 1 OPEN waits"},
		"a desk's wait with an empty slug": {`insert into agent_wait (id, desk_project_id, project_slug, label, created_at) values (gen_random_uuid(), gen_random_uuid(), '', 'w', now())`, "0 ACTIVE agents and 1 OPEN waits"},
		"no index":                         {`drop index uq_agent_worktree_active_slug_name`, "0 ACTIVE agents and 0 OPEN waits have no project_slug, and the unique index on the slug is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			pool := databaseInUse(t, uuid.New())
			_, err := pool.Exec(ctx, c.change)
			must(t, "change", err)
			const ids = `select concat_ws('|', id, project_id) from agent_worktree union all select concat_ws('|', id, desk_project_id, project_agent_project_id) from agent_wait order by 1`
			schema, rows, uuids := schemaOf(t, pool), rowsOf(t, pool), lines(t, pool, ids)
			_, err = db.Migrate(ctx, pool, migrationsUntil(t, "V0046"), db.MigrateOptions{})
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("migrated with %v, want %q", err, c.says)
			}
			if !slices.Equal(schemaOf(t, pool), schema) || !slices.Equal(rowsOf(t, pool), rows) || !slices.Equal(lines(t, pool, ids), uuids) {
				t.Error("something was changed")
			}
			if n := lines(t, pool, `select version::text from schema_migrations where version = 45`); len(n) != 0 {
				t.Error("the migration counts as applied")
			}
		})
	}
}

// The new checks ask of a living row what the old ones asked, with the slug for either id.
func TestALivingRowNamesItsProjectByTheSlug(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	for name, c := range map[string]struct{ sql, constraint string }{
		"an ad-hoc agent":        {`insert into agent_worktree (id, repository_id, kind, agent_name, wrapper_branch, created_at) values (gen_random_uuid(), 'r1', 'ADHOC', 'x', 'b', now())`, "ck_agent_worktree_work_fields"},
		"a worker of a project":  {`insert into agent_worktree (id, repository_id, kind, agent_name, project_slug, created_at) values (gen_random_uuid(), 'r1', 'WORKER', 'x', 'qits', now())`, "ck_agent_worktree_work_fields"},
		"a project agent's wait": {`insert into agent_wait (id, project_agent_subject, work_qualified_id, label, created_at) values (gen_random_uuid(), 'tok', 'qits-1', 'w', now())`, "ck_agent_wait_project_agent"},
		"a desk's wait":          {`insert into agent_wait (id, label, created_at) values (gen_random_uuid(), 'w', now())`, "ck_agent_wait_holder"},
	} {
		_, err := pool.Exec(ctx, c.sql)
		refused(t, name, err, checkViolation, c.constraint)
	}
}

// The version before goes on beside this one: it writes its rows, fills and counts, and is refused a name twice.
func TestTheVersionBeforeRunsWithoutTheProjectIDs(t *testing.T) {
	ctx := context.Background()
	pool := databaseInUse(t, uuid.New())
	// Its connections know the statements from the schema before.
	for _, sql := range []string{oldCountMissing, oldCanGo} {
		var a, b int64
		must(t, sql, pool.QueryRow(ctx, sql).Scan(&a, &b))
	}
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0046"), db.MigrateOptions{})
	must(t, "migrate", err)
	projectRows(t, pool, uuid.New(), "ledger")

	var missing, unknown, lack, index int64
	must(t, "count", pool.QueryRow(ctx, oldCountMissing).Scan(&missing, &unknown))
	must(t, "can they go", pool.QueryRow(ctx, oldCanGo).Scan(&lack, &index))
	if missing != 0 || lack != 0 || index != 1 {
		t.Errorf("%d waits and %d rows lack a slug, index %d", missing, lack, index)
	}
	var has bool
	must(t, "column", pool.QueryRow(ctx, oldHasColumn, "agent_wait", "desk_project_id").Scan(&has))
	if has { // it reads the waits without a slug only then
		t.Error("the column is there")
	}
	for _, sql := range []string{oldMarkWait, oldFillWait} { // with rows it read before
		_, err := pool.Exec(ctx, sql, lines(t, pool, `select id::text from agent_wait where project_slug is null and agent_id is null`))
		must(t, sql, err)
	}
	_, err = store.New(pool).InsertStandingAgent(ctx, store.InsertStandingAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: ptr("ledger"),
		AgentName: ptr("Developer"), Surface: ptr("s"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at(1)})
	refused(t, "a name twice", err, uniqueViolation, "uq_agent_worktree_active_slug_name")
}

// The migration ends no transaction of the service, whichever table that locked first; and one that does not end
// makes the start fail, with nothing changed.
func TestDroppingTheProjectIDsGivesWay(t *testing.T) {
	ctx := context.Background()
	migrate := func(pool *db.Pool) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0046"), db.MigrateOptions{})
			done <- err
		}()
		return done
	}
	const agents, waits = `update agent_worktree set nudge_count = 1`, `update agent_wait set subject_error = 'x'`
	for name, order := range map[string][2]string{"waits first": {waits, agents}, "agents first": {agents, waits}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := databaseInUse(t, uuid.New())
			tx, err := pool.Begin(ctx)
			must(t, "begin", err)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, order[0])
			must(t, "first", err)
			done := migrate(pool)
			// While it waits for the table of the first; it may hold the other one by then.
			for len(lines(t, pool, `select 'waits' from pg_locks where not granted and relation in ('agent_wait'::regclass, 'agent_worktree'::regclass)`)) == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			_, err = tx.Exec(ctx, order[1])
			must(t, "second", err)
			must(t, "commit", tx.Commit(ctx))
			must(t, "migrate", <-done)
		})
	}
	t.Run("never", func(t *testing.T) {
		t.Parallel()
		pool := databaseInUse(t, uuid.New())
		schema := schemaOf(t, pool)
		tx, err := pool.Begin(ctx)
		must(t, "begin", err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, waits)
		must(t, "hold", err)
		started := time.Now()
		var pg *pgconn.PgError
		if err := <-migrate(pool); !errors.As(err, &pg) || pg.Code != "55P03" || time.Since(started) > 15*time.Second {
			t.Errorf("a held table: %v after %s", err, time.Since(started))
		}
		must(t, "rollback", tx.Rollback(ctx))
		if !slices.Equal(schemaOf(t, pool), schema) {
			t.Error("something was changed")
		}
	})
}
