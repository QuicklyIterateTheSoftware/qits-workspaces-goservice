-- Project agents (qits-4851): a project's desk, its named agents and its refinement sessions.

-- name: InsertProjectAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, token_entity,
  description,
  session_id, harness, state, run_state, created_at, queued_at
) values (
  @id, @repository_id, 'PROJECT', @project_id, @project_slug, @agent_name, @surface, @token_kind, @token_context, @token_entity,
  @description,
  @session_id, @harness, 'ACTIVE', @run_state, @created_at, @queued_at
)
returning *;

-- name: ListActiveProjectAgents :many
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and lower(project_id) = lower(@project_id::text)
order by created_at, agent_name;

-- name: FindActiveProjectAgent :one
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and lower(project_id) = lower(@project_id::text) and agent_name = @agent_name::text;

-- name: UpdateProjectAgent :execrows
-- What its project says of it. A token of another kind, context or work item is a new one: with
-- drop_token the held one is let go, and the next start mints it.
update agent_worktree set
  repository_id = @repository_id, project_slug = @project_slug, surface = @surface, description = @description,
  token_kind = @token_kind, token_context = @token_context, token_entity = @token_entity,
  commissioned_token_id = case when @drop_token::boolean then null else commissioned_token_id end,
  commissioned_token_subject = case when @drop_token::boolean then null else commissioned_token_subject end,
  commissioned_token = case when @drop_token::boolean then null else commissioned_token end
where id = @id and kind = 'PROJECT' and state = 'ACTIVE';
