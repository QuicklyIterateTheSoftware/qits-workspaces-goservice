-- Project agents (qits-4851): a project's desk, its named agents and its refinement sessions.

-- name: InsertProjectAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, token_entity,
  description,
  session_id, harness, state, run_state, created_at, queued_at
) values (
  @id, @repository_id, 'PROJECT', @project_id, @project_slug, @agent_name, @surface, @token_kind, @token_context, @token_entity,
  @description,
  @session_id, @harness, 'ACTIVE', 'QUEUED', @created_at, @queued_at
)
returning *;

-- name: ListActiveProjectAgents :many
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and lower(project_id) = lower(@project_id::text)
order by created_at, agent_name;
