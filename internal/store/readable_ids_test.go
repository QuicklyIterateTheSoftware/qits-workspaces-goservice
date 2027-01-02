package store_test

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

// migrationsUntil are the migration files before the one named.
func migrationsUntil(t *testing.T, name string) fs.FS {
	t.Helper()
	files, err := fs.ReadDir(migrations.FS, ".")
	must(t, "read", err)
	out := fstest.MapFS{}
	for _, f := range files {
		if f.Name() < name {
			raw, err := fs.ReadFile(migrations.FS, f.Name())
			must(t, "read", err)
			out[f.Name()] = &fstest.MapFile{Data: raw}
		}
	}
	return out
}

// laterColumns puts migrations before those that a test is about: the queries of this version read their columns.
func laterColumns(t *testing.T, pool *db.Pool) {
	t.Helper()
	for _, file := range []string{"V0046__provider_quota.sql", "V0048__adhoc_removal.sql", "V0049__adhoc_number.sql", "V0053__adhoc_started_by.sql",
		"V0054__token_renewal.sql", "V0055__next_harness.sql", "V0056__adhoc_removal_asked.sql", "V0057__worker_memory.sql", "V0061__agent_turn_open.sql",
		"V0067__agent_model_effort.sql", "V0069__workspace_standby.sql", "V0070__agent_harness_pinned.sql"} {
		raw, err := fs.ReadFile(migrations.FS, file)
		must(t, "read", err)
		_, err = pool.Exec(context.Background(), string(raw))
		must(t, file, err)
	}
}

// The readable ids come to a database with rows without touching one of them, the version before may go
// on writing (it names its columns), and a lock somebody holds fails the start after 3 s and holds nobody
// up for longer (qits-4935).
func TestTheReadableIDsMigrateADatabaseInUse(t *testing.T) {
	ctx := context.Background()
	pool := testkit.EmptyDatabase(t)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0016"), db.MigrateOptions{})
	must(t, "migrate to V0015", err)
	old := func(id uuid.UUID, work string) {
		t.Helper()
		_, err := pool.Exec(ctx, `insert into agent_worktree (id, repository_id, work_id, entity_id, wrapper_branch, created_at)
			values ($1, 'r1', $2, 'qits-1', 'ticket/qits-1', now())`, id, work)
		must(t, "insert an agent as V0015 does", err)
		_, err = pool.Exec(ctx, `insert into agent_wait (id, desk_project_id, label, expiry_is_ceiling, created_at) values ($1, $2, 'w', false, now())`,
			uuid.New(), uuid.New())
		must(t, "insert a wait as V0015 does", err)
	}
	agent := uuid.New()
	old(agent, "w1")
	tuples := func() (out []string) {
		t.Helper()
		rows, err := pool.Query(ctx, `select 'a' || xmin || ctid::text || pg_relation_filenode('agent_worktree') from agent_worktree
			union all select 'w' || xmin || ctid::text || pg_relation_filenode('agent_wait') from agent_wait order by 1`)
		must(t, "tuples", err)
		defer rows.Close()
		for rows.Next() {
			var s string
			must(t, "scan", rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}
	before := tuples()

	reader, err := pool.Begin(ctx)
	must(t, "begin", err)
	_, err = reader.Exec(ctx, "select 1 from agent_worktree")
	must(t, "read", err)
	started := time.Now()
	_, err = db.Migrate(ctx, pool, migrationsUntil(t, "V0045"), db.MigrateOptions{})
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "55P03" || time.Since(started) > 10*time.Second {
		t.Fatalf("a held table: %v after %s", err, time.Since(started))
	}
	must(t, "rollback", reader.Rollback(ctx))
	if n, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0045"), db.MigrateOptions{}); err != nil || n < 2 {
		t.Fatalf("migrated %d: %v", n, err)
	}
	if after := tuples(); !slices.Equal(before, after) {
		t.Errorf("rows were rewritten: %v, before %v", after, before)
	}

	old(uuid.New(), "w2")
	laterColumns(t, pool)
	q := store.New(pool)
	a, err := q.GetAgent(ctx, agent)
	must(t, "get", err)
	if a.WorkQualifiedID != nil || a.TokenEntityQualifiedID != nil || a.ReadableIDUnknownAt != nil {
		t.Errorf("an old row says %+v", a)
	}
}

// A write of the whole agent row leaves the readable id alone, whoever filled it meanwhile, and a project
// agent of another item does not keep the one before's (qits-4935).
func TestTheReadableIDsOfARowThatChanges(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w1", 1)
	n, err := q.FillWorkQualifiedID(ctx, store.FillWorkQualifiedIDParams{Item: "w1", QualifiedID: "qits-1"})
	if err != nil || n != 1 {
		t.Fatalf("filled %d: %v", n, err)
	}
	_, err = q.UpdateAgent(ctx, agentUpdate(a)) // read before the fill
	must(t, "update", err)
	if a, _ = q.GetAgent(ctx, a.ID); a.WorkQualifiedID == nil || *a.WorkQualifiedID != "qits-1" {
		t.Errorf("after an update: %v", a.WorkQualifiedID)
	}

	p, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1",
		ProjectSlug: ptr("qits"), AgentName: ptr("room"), Surface: ptr("refinement"), TokenKind: ptr("refinement"), TokenContext: ptr("7"),
		TokenEntity: ptr("w1"), Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: at(1)})
	must(t, "project agent", err)
	for _, c := range []struct {
		entity, qualified, want string
		newItem                 bool
	}{
		{"w1", "", "", false}, {"w1", "qits-1", "qits-1", false}, {"w1", "", "qits-1", false}, {"w2", "qits-2", "qits-2", true}, {"w3", "", "", true},
	} {
		in := store.UpdateProjectAgentParams{ID: p.ID, RepositoryID: "r1", ProjectSlug: ptr("qits"), Surface: ptr("refinement"),
			TokenKind: ptr("refinement"), TokenContext: ptr("7"), TokenEntity: &c.entity, NewItem: c.newItem}
		if c.qualified != "" {
			in.TokenEntityQualifiedID = &c.qualified
		}
		_, err := q.UpdateProjectAgent(ctx, in)
		must(t, "update", err)
		got, err := q.GetAgent(ctx, p.ID)
		must(t, "get", err)
		if (got.TokenEntityQualifiedID == nil) != (c.want == "") || c.want != "" && *got.TokenEntityQualifiedID != c.want {
			t.Errorf("%+v: %v", c, got.TokenEntityQualifiedID)
		}
	}
}
