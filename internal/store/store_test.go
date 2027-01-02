package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func ptr[T any](v T) *T { return &v }

// at is a fixed instant, at microsecond precision as Postgres stores it.
func at(minute int) time.Time {
	return time.Date(2026, 12, 7, 12, minute, 0, 0, time.UTC)
}

func must(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// refused fails unless err is the database refusing with code on the named constraint.
func refused(t *testing.T, what string, err error, code, constraint string) {
	t.Helper()
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		t.Fatalf("%s: want %s on %s, got %v", what, code, constraint, err)
	}
	if pg.Code != code || pg.ConstraintName != constraint {
		t.Fatalf("%s: want %s on %s, got %s on %s", what, code, constraint, pg.Code, pg.ConstraintName)
	}
}

const (
	checkViolation  = "23514"
	uniqueViolation = "23505"
	fkViolation     = "23503"
)

// The migrations apply to an empty schema, a second run applies nothing, and the schema has the
// tables in use and none of the columns left out on purpose.
func TestMigrationsApplyOnAnEmptyDatabase(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	if n, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil || n != 0 {
		t.Fatalf("a second run applied %d: %v", n, err)
	}
	rows, err := pool.Query(ctx, `select table_name from information_schema.tables
		where table_schema = current_schema() and table_type = 'BASE TABLE' and table_name <> $1
		order by table_name`, db.DefaultTable)
	must(t, "tables", err)
	var tables []string
	for rows.Next() {
		var name string
		must(t, "scan", rows.Scan(&name))
		tables = append(tables, name)
	}
	must(t, "rows", rows.Err())
	want := []string{"adhoc_lease", "agent_branch", "agent_goal", "agent_prompt_attachment", "agent_prompt_draft", "agent_transition", "agent_usage", "agent_wait",
		"agent_worktree", "branch_delivery_notice", "desk_failure", "desk_memory_wait", "desk_trouble", "login_issue", "login_issue_sighting", "node_name", "placement_node", "project_memory_file", "project_memory_seen",
		"project_memory_version", "provider_quota", "provider_quota_history", "standing_agent_claim", "standing_agent_notice",
		"thread_notice", "transcript_usage_message", "wait_delivery", "wait_notice", "worker", "worker_memory_request", "workspace", "workspace_directory", "workspace_event"}
	if len(tables) != len(want) {
		t.Fatalf("tables %v, want %v", tables, want)
	}
	for i := range want {
		if tables[i] != want[i] {
			t.Fatalf("tables %v, want %v", tables, want)
		}
	}
	dropped := map[string][]string{
		"workspace": {"admin", "placement", "editor", "container_trust_anchors", "adopted_volume",
			"parent_id", "branch", "ticket_id", "epic_id", "entity_id", "work_id", "entity_title",
			"entity_status", "entity_blocked", "dispatch_command_id", "runner_id", "target_id"},
		"agent_worktree": {"admin"},
	}
	for table, columns := range dropped {
		for _, column := range columns {
			var n int
			must(t, "column", pool.QueryRow(ctx, `select count(*) from information_schema.columns
				where table_schema = current_schema() and table_name = $1 and column_name = $2`,
				table, column).Scan(&n))
			if n != 0 {
				t.Errorf("%s.%s is there", table, column)
			}
		}
	}
}

// WithTx runs the queries in the transaction: a rollback undoes them.
func TestWithTxRunsInTheTransaction(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	q := store.New(pool).WithTx(tx)
	w, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	if _, err := q.LockWorkspace(ctx, w.ID); err != nil {
		t.Fatalf("the transaction does not see its own row: %v", err)
	}
	must(t, "rollback", tx.Rollback(ctx))
	if _, err := store.New(pool).GetWorkspace(ctx, w.ID); err == nil {
		t.Fatal("the row outlived the rollback")
	}
}

// The usage claim counts a session's message once.
func TestUsageMessageIsClaimedOnce(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	agent := uuid.New()
	claim := store.ClaimUsageMessageParams{SessionID: "s1", MessageID: "m1", AgentID: agent, RecordedAt: at(0)}
	if n, err := q.ClaimUsageMessage(ctx, claim); err != nil || n != 1 {
		t.Fatalf("first claim: %d %v", n, err)
	}
	claim.AgentID = uuid.New()
	if n, err := q.ClaimUsageMessage(ctx, claim); err != nil || n != 0 {
		t.Fatalf("second claim: %d %v", n, err)
	}
	claim.SessionID = "s2"
	if n, err := q.ClaimUsageMessage(ctx, claim); err != nil || n != 1 {
		t.Fatalf("the same message in another session: %d %v", n, err)
	}
}

// V0068 drops workspace.target_id and kept_work_volume without touching workspace.lease_id,
// workspace.home, workspace.queued_at, or adhoc_lease, and without rewriting existing rows.
func TestV0068DropsWorkspaceLeaseSchema(t *testing.T) {
	ctx := context.Background()
	pool := testkit.EmptyDatabase(t)
	_, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0068"), db.MigrateOptions{})
	must(t, "migrate to V0067", err)

	leaseID := uuid.New()
	targetID := uuid.New()
	var wsID int64
	must(t, "insert adhoc workspace", pool.QueryRow(ctx, `
		insert into workspace (workspace_id, repository_id, status, runtime_status, adhoc, leader, home, lease_id, target_id, queued_at)
		values ('ws-adhoc', 'r1', 'ACTIVE', 'QUEUED', true, 'alice', 'lease', $1, $2, now())
		returning id`, leaseID, targetID).Scan(&wsID))
	_, err = pool.Exec(ctx, `insert into kept_work_volume (workspace_id, ended_at) values ($1, now())`, wsID)
	must(t, "insert kept_work_volume", err)
	_, err = pool.Exec(ctx, `insert into adhoc_lease (id, workspace_id, holder, state, spec, requested_at)
		values ($1, $2, 'alice', 'QUEUED', '{}'::jsonb, now())`, leaseID, wsID)
	must(t, "insert adhoc_lease", err)

	var beforeTuple string
	must(t, "tuple before", pool.QueryRow(ctx, `select xmin || ctid::text || pg_relation_filenode('workspace') from workspace where id = $1`, wsID).Scan(&beforeTuple))

	if n, err := db.Migrate(ctx, pool, migrationsUntil(t, "V0069"), db.MigrateOptions{}); err != nil || n != 1 {
		t.Fatalf("migrate V0068 applied %d: %v", n, err)
	}

	var afterTuple string
	must(t, "tuple after", pool.QueryRow(ctx, `select xmin || ctid::text || pg_relation_filenode('workspace') from workspace where id = $1`, wsID).Scan(&afterTuple))
	if beforeTuple != afterTuple {
		t.Fatalf("workspace row rewritten: before %s, after %s", beforeTuple, afterTuple)
	}

	_, err = db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{})
	must(t, "migrate remaining", err)

	got, err := store.New(pool).GetWorkspace(ctx, wsID)
	must(t, "get workspace", err)
	if got.LeaseID == nil || *got.LeaseID != leaseID || got.Home == nil || *got.Home != "lease" || got.QueuedAt == nil {
		t.Fatalf("adhoc lease columns disturbed: lease_id=%v home=%v queued_at=%v", got.LeaseID, got.Home, got.QueuedAt)
	}
	var adhocCount int
	must(t, "adhoc_lease count", pool.QueryRow(ctx, `select count(*) from adhoc_lease where id = $1`, leaseID).Scan(&adhocCount))
	if adhocCount != 1 {
		t.Fatalf("adhoc_lease count = %d, want 1", adhocCount)
	}
}
