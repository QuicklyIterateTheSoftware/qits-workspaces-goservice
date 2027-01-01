-- Project agents (qits-4851): a project's desk, its named agents and its refinement sessions.
--
-- A project is found by its slug (qits-4935, qits-5404). Its UUID stands in token_context, which every
-- project agent but a refinement session has for its token's context.

-- name: FindProjectSlug :one
-- The slug of the project with the UUID, as far as a project agent's row says it.
select project_slug::text as slug from agent_worktree
where kind = 'PROJECT' and token_kind <> 'refinement' and lower(token_context) = lower(@project_id::text) and project_slug <> ''
order by created_at desc
limit 1;

-- name: FindProjectIDBySlug :one
-- The UUID of the project with the slug, from the newest such row.
select token_context::text as id from agent_worktree
where kind = 'PROJECT' and token_kind <> 'refinement' and project_slug = @project_slug::text
  and token_context ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
order by created_at desc
limit 1;

-- name: InsertProjectAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_slug, agent_name, surface, token_kind, token_context, token_entity,
  token_entity_qualified_id, description,
  session_id, ended_session_id, ended_session_asked_at, harness, next_harness, model, effort, next_model, next_effort, state, run_state, created_at, queued_at,
  repository_project, repository_name, repository_named_at
) values (
  @id, nullif(@repository_id::text, ''), 'PROJECT', @project_slug, @agent_name, @surface, @token_kind, @token_context, @token_entity,
  @token_entity_qualified_id, @description,
  @session_id, sqlc.narg(ended_session_id)::text, sqlc.narg(ended_session_asked_at)::timestamptz, @harness, sqlc.narg(next_harness)::text, sqlc.narg(model)::text, sqlc.narg(effort)::text, sqlc.narg(next_model)::text, sqlc.narg(next_effort)::text, 'ACTIVE', @run_state, @created_at, @queued_at,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end
)
returning *;

-- name: ListActiveProjectAgents :many
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE'
  and project_slug = nullif(@project_slug::text, '')
order by created_at, agent_name;

-- name: FindActiveProjectAgent :one
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and agent_name = @agent_name::text
  and project_slug = nullif(@project_slug::text, '')
limit 1;

-- name: UpdateProjectAgent :execrows
-- What its project says of it. A token of another kind, context or work item is a new one: with
-- drop_token the held one is let go, and the next start mints it. Whether it is another work item says
-- the caller, for the same one may be named by either id; it takes the readable id of the one before with it.
update agent_worktree set
  repository_id = nullif(@repository_id::text, ''), repository_project = sqlc.narg(repository_project)::text,
  repository_name = sqlc.narg(repository_name)::text,
  repository_named_at = case when sqlc.narg(repository_name)::text is not null then now() end,
  project_slug = @project_slug,
  agent_name = coalesce(nullif(sqlc.narg(agent_name)::text, ''), agent_name),
  surface = @surface, description = @description,
  token_kind = @token_kind, token_context = @token_context,
  token_entity = case when @new_item::boolean then sqlc.narg(token_entity)::text
    else coalesce(sqlc.narg(token_entity)::text, token_entity) end,
  token_entity_qualified_id = case when @new_item::boolean then sqlc.narg(token_entity_qualified_id)::text
    else coalesce(token_entity_qualified_id, sqlc.narg(token_entity_qualified_id)::text) end,
  readable_id_unknown_at = case when @new_item::boolean then null else readable_id_unknown_at end,
  commissioned_token_id = case when @drop_token::boolean then null else commissioned_token_id end,
  commissioned_token_subject = case when @drop_token::boolean then null else commissioned_token_subject end,
  commissioned_token = case when @drop_token::boolean then null else commissioned_token end,
  token_renewal_requested_at = case when @drop_token::boolean then null else token_renewal_requested_at end,
  token_renewal_requested_by = case when @drop_token::boolean then null else token_renewal_requested_by end,
  token_renewal_failures = case when @drop_token::boolean then 0 else token_renewal_failures end,
  token_renewal_failed_at = case when @drop_token::boolean then null else token_renewal_failed_at end,
  token_renewal_error = case when @drop_token::boolean then null else token_renewal_error end
where id = @id and kind = 'PROJECT' and state = 'ACTIVE';

-- name: AskEndSession :execrows
-- What the project states of the agent's next conversation: its harness, null to keep the one it has, and the session
-- to end, null to withdraw that. Only the session the agent has now can be ended. With force the request also stands
-- for an agent without a session, and when it names none; one that was done is not done again.
with asked as (
  select w.id as agent, coalesce(w.session_id = sqlc.narg(session_id)::text, false) or (
      @force::boolean and coalesce(w.ended_session_asked_at < sqlc.narg(asked_at)::timestamptz, sqlc.narg(asked_at)::timestamptz is not null)
      and (w.session_id is null or sqlc.narg(session_id)::text is null)) as stands
  from agent_worktree w
  where w.id = @id and w.kind = 'PROJECT' and w.state = 'ACTIVE'
  for update
)
update agent_worktree a set
  next_harness = sqlc.narg(next_harness)::text,
  next_model = sqlc.narg(next_model)::text,
  next_effort = sqlc.narg(next_effort)::text,
  end_session_id = case when asked.stands then a.session_id end,
  end_session_asked_at = case when asked.stands then sqlc.narg(asked_at)::timestamptz end,
  end_session_force = case when asked.stands then @force::boolean else a.end_session_force and a.end_session_asked_at is null end
from asked
where a.id = asked.agent
  and (asked.stands or a.end_session_asked_at is not null
       or a.next_harness is distinct from sqlc.narg(next_harness)::text
       or a.next_model is distinct from sqlc.narg(next_model)::text
       or a.next_effort is distinct from sqlc.narg(next_effort)::text);

-- name: ListEndSessions :many
-- The agents whose session is to end, the longest asked for first.
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and end_session_asked_at is not null
order by end_session_asked_at, id;

-- name: EndSession :execrows
-- The harness of the session was stopped: the agent has no session, and its next start begins an empty one, on the
-- harness that was asked for. What it still has to hear, its token and all the rest stay; a usage limit was the old
-- harness's. A blank session_id is an agent without a session: its ended_session_id is then 'none', if it has no other,
-- so that the next start begins an empty one all the same. Lock the row first.
update agent_worktree set
  ended_session_id = coalesce(nullif(@session_id::text, ''), ended_session_id, 'none'),
  ended_session_asked_at = end_session_asked_at, end_session_id = null, end_session_asked_at = null,
  harness = coalesce(next_harness, harness),
  model = next_model,
  effort = next_effort,
  session_id = null, command_id = null, started_at = null, waiting_since = null,
  start_refusal = null, start_refused_at = null,
  usage_limit_over = coalesce(usage_limit_since, usage_limit_over), usage_limit_since = null, usage_limit_until = null,
  usage_limit_window = null, usage_limit_command = null
where id = @id and kind = 'PROJECT' and coalesce(session_id, '') = @session_id::text;

-- name: FindSessionHarness :one
-- The harness that the session ran on, as far as an agent's row says it, also of one that is removed by now.
select harness from agent_worktree
where kind = 'PROJECT' and session_id = @session_id::text
order by created_at desc
limit 1;

-- name: IsSessionEnded :one
-- Whether the session was ended for a new one, also of an agent that is removed by now.
select exists (select 1 from agent_worktree where kind = 'PROJECT' and ended_session_id = @session_id::text);

-- name: ListRunningRefinementsOfItem :many
-- The running refinement sessions about a work item, which is what their token is for and never an
-- item they work on.
select * from agent_worktree
where kind = 'PROJECT' and state = 'ACTIVE' and run_state = 'RUNNING'
  and (token_entity_qualified_id = nullif(@qualified_id::text, '')
       or (token_entity = nullif(@item_id::text, '') and (@qualified_id::text = '' or token_entity_qualified_id is null)))
order by created_at;

-- name: WithdrawEndSession :execrows
-- The request of that time is about a session the agent does not have any more. A newer request stays.
update agent_worktree set end_session_id = null, end_session_asked_at = null, end_session_force = false
where id = @id and end_session_asked_at = @asked_at::timestamptz;
