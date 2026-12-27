package store

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The technical project ids of agents and waits (qits-5404): agent_worktree.project_id,
// agent_wait.desk_project_id and agent_wait.project_agent_project_id. Nothing is found, compared or
// answered by them any more; project_slug names the project. They are still written, for the version before
// finds a project's slug by them and has its unique index on them, and it may come back or run beside this one.
//
// The next release drops them while this version may still run. So the compiled queries do not name them
// (schema/project_ids.sql), and what is here looks first whether the column is there.

// hasColumn tells whether the table has the column now. In a transaction that wrote to the table the answer
// holds to its end: dropping a column waits for it.
func (q *Queries) hasColumn(ctx context.Context, table, column string) (has bool, _ error) {
	err := q.db.QueryRow(ctx, `select exists (select 1 from pg_attribute
		where attrelid = to_regclass($1) and attname = $2 and not attisdropped)`, table, column).Scan(&has)
	return has, err
}

// KeepAgentProjectID writes the project's UUID to an agent's new row, in the transaction that inserted it.
// It fails with a unique violation when another ACTIVE agent of the project has the name.
func (q *Queries) KeepAgentProjectID(ctx context.Context, agent uuid.UUID, project string) error {
	has, err := q.hasColumn(ctx, "agent_worktree", "project_id")
	if err != nil || !has || project == "" {
		return err
	}
	_, err = q.db.Exec(ctx, `update agent_worktree set project_id = $2 where id = $1`, agent, project)
	return err
}

// KeepWaitProjectID is KeepAgentProjectID for the new wait of a desk or a project agent.
func (q *Queries) KeepWaitProjectID(ctx context.Context, wait, project uuid.UUID) error {
	has, err := q.hasColumn(ctx, "agent_wait", "desk_project_id")
	if err != nil || !has || project == uuid.Nil {
		return err
	}
	_, err = q.db.Exec(ctx, `update agent_wait set
		desk_project_id = case when project_agent_subject is null then $2::uuid end,
		project_agent_project_id = case when project_agent_subject is not null then $2::uuid end
		where id = $1`, wait, project)
	return err
}

// WaitWithoutSlug is a wait of a desk or a project agent whose project is known by its UUID alone.
type WaitWithoutSlug struct{ ID, ProjectID uuid.UUID }

// WaitsWithoutSlug are at most limit of them, the OPEN ones first. This version writes none; the one before
// does for a project it holds no slug of. The background pass gives them their slug (internal/readableids).
func (q *Queries) WaitsWithoutSlug(ctx context.Context, limit int) ([]WaitWithoutSlug, error) {
	if has, err := q.hasColumn(ctx, "agent_wait", "desk_project_id"); err != nil || !has {
		return nil, err
	}
	rows, err := q.db.Query(ctx, `select id, coalesce(desk_project_id, project_agent_project_id) from agent_wait
		where agent_id is null and project_slug is null and project_unknown_at is null
		  and coalesce(desk_project_id, project_agent_project_id) is not null
		order by (state = 'OPEN') desc, created_at desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[WaitWithoutSlug])
}
