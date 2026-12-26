-- Project agents (qits-4851): a project's desk, its named agents and its refinement sessions.
--
-- A project is found by its slug (qits-4935). project_id, its UUID, decides only for a row without a slug
-- and for a caller that knows the UUID alone.

-- name: FindProjectSlug :one
-- The slug this service holds of a project, from its named agents or its waits.
select s.slug::text as slug from (
  select project_slug as slug from agent_worktree
  where lower(project_id) = lower(@project_id::text) and project_slug <> ''
  union all
  select project_slug from agent_wait
  where coalesce(desk_project_id, project_agent_project_id)::text = lower(@project_id::text) and project_slug <> ''
) s
limit 1;

-- name: FindProjectIDBySlug :one
-- The UUID this service holds of the project with the slug, from its named agents, else its waits: the
-- newest row's.
select s.id::text as id from (
  (select 1 as preferred, project_id as id from agent_worktree
   where project_slug = @project_slug::text
     and project_id ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
   order by created_at desc limit 1)
  union all
  (select 2, coalesce(desk_project_id, project_agent_project_id)::text from agent_wait
   where project_slug = @project_slug::text and coalesce(desk_project_id, project_agent_project_id) is not null
   order by created_at desc limit 1)
) s
order by s.preferred
limit 1;

-- name: InsertProjectAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_id, project_slug, agent_name, surface, token_kind, token_context, token_entity,
  token_entity_qualified_id, description,
  session_id, harness, state, run_state, created_at, queued_at,
  repository_project, repository_name, repository_named_at
) values (
  @id, nullif(@repository_id::text, ''), 'PROJECT', @project_id, @project_slug, @agent_name, @surface, @token_kind, @token_context, @token_entity,
  @token_entity_qualified_id, @description,
  @session_id, @harness, 'ACTIVE', @run_state, @created_at, @queued_at,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end
)
returning *;

-- name: ListActiveProjectAgents :many
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE'
  and (project_slug = nullif(@project_slug::text, '')
       or (lower(project_id) = lower(@project_id::text) and (@project_slug::text = '' or coalesce(project_slug, '') = '')))
order by created_at, agent_name;

-- name: FindActiveProjectAgent :one
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and agent_name = @agent_name::text
  and (project_slug = nullif(@project_slug::text, '')
       or (lower(project_id) = lower(@project_id::text) and (@project_slug::text = '' or coalesce(project_slug, '') = '')))
limit 1;

-- name: UpdateProjectAgent :execrows
-- What its project says of it. A token of another kind, context or work item is a new one: with
-- drop_token the held one is let go, and the next start mints it. Whether it is another work item says
-- the caller, for the same one may be named by either id; it takes the readable id of the one before with it.
update agent_worktree set
  repository_id = nullif(@repository_id::text, ''), repository_project = sqlc.narg(repository_project)::text,
  repository_name = sqlc.narg(repository_name)::text,
  repository_named_at = case when sqlc.narg(repository_name)::text is not null then now() end,
  project_slug = @project_slug, surface = @surface, description = @description,
  token_kind = @token_kind, token_context = @token_context,
  token_entity = case when @new_item::boolean then sqlc.narg(token_entity)::text
    else coalesce(sqlc.narg(token_entity)::text, token_entity) end,
  token_entity_qualified_id = case when @new_item::boolean then sqlc.narg(token_entity_qualified_id)::text
    else coalesce(token_entity_qualified_id, sqlc.narg(token_entity_qualified_id)::text) end,
  readable_id_unknown_at = case when @new_item::boolean then null else readable_id_unknown_at end,
  commissioned_token_id = case when @drop_token::boolean then null else commissioned_token_id end,
  commissioned_token_subject = case when @drop_token::boolean then null else commissioned_token_subject end,
  commissioned_token = case when @drop_token::boolean then null else commissioned_token end
where id = @id and kind = 'PROJECT' and state = 'ACTIVE';

-- name: ListRunningRefinementsOfItem :many
-- The running refinement sessions about a work item, which is what their token is for and never an
-- item they work on.
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and run_state = 'RUNNING'
  and (token_entity_qualified_id = nullif(@qualified_id::text, '')
       or (token_entity = nullif(@item_id::text, '') and (@qualified_id::text = '' or token_entity_qualified_id is null)))
order by created_at;
