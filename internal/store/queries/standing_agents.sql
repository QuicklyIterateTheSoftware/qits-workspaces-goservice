-- Standing project agents, their claims, and event-turn deduplication (qits-4213).

-- name: InsertStandingAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_slug, agent_name, surface, description,
  harness, state, run_state, created_at, queued_at,
  repository_project, repository_name, repository_named_at
) values (
  @id, nullif(@repository_id::text, ''), 'STANDING', @project_slug, @agent_name, @surface, @description,
  @harness, 'ACTIVE', 'QUEUED', @created_at, @queued_at,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end
)
returning *;

-- name: ListActiveStandingAgents :many
select * from agent_worktree
where kind = 'STANDING' and state = 'ACTIVE'
order by project_slug, agent_name, created_at;

-- name: ListActiveNamedAgentsByProject :many
-- The agents a work item's assignee may name: standing and ad-hoc ones.
select * from agent_worktree
where kind in ('STANDING', 'ADHOC') and state = 'ACTIVE'
  and project_slug = nullif(@project_slug::text, '')
order by agent_name, created_at;

-- name: ListActiveNamedAgentsByName :many
-- The agents of that name in every project, and the worker of that name, which is of none.
select * from agent_worktree
where kind in ('STANDING', 'ADHOC', 'WORKER') and state = 'ACTIVE'
  and lower(trim(agent_name)) = lower(@agent_name::text)
order by created_at, id;

-- name: FindActiveStandingAgentByProjectAndName :one
select * from agent_worktree
where kind = 'STANDING' and state = 'ACTIVE'
  and project_slug = nullif(@project_slug::text, '')
  and lower(agent_name) = lower(@agent_name::text)
limit 1;

-- name: UpdateStandingAgentMeta :execrows
update agent_worktree set
  project_slug = @project_slug,
  surface = @surface,
  description = @description,
  repository_id = nullif(@repository_id::text, ''),
  repository_project = sqlc.narg(repository_project)::text,
  repository_name = sqlc.narg(repository_name)::text,
  repository_named_at = case when sqlc.narg(repository_name)::text is not null then now() end
where id = @id;

-- name: LockStandingReconcile :exec
-- One standing reconcile pass at a time, over every process on this schema: held until the
-- transaction ends.
select pg_advisory_xact_lock(hashtextextended('standing-reconcile:' || current_schema(), 0));

-- --- claims -----------------------------------------------------------------------------------
--
-- A claim's item is found by its qualified id (workids.Ref, qits-4935). entity_id, its UUID, decides only
-- for a claim whose qualified_id is none (it holds the UUID, or a number 0), and for a caller that knows
-- the UUID alone.

-- name: InsertStandingClaim :one
insert into standing_agent_claim (
  id, agent_id, entity_id, qualified_id, archetype, title, claimed_by, claimed_at, entity_status
) values (
  @id, @agent_id, @entity_id, @qualified_id, @archetype, @title, @claimed_by, @claimed_at, sqlc.narg(entity_status)::text
)
returning *;

-- name: ListOpenStandingClaimsByAgent :many
select * from standing_agent_claim
where agent_id = @agent_id and released_at is null
order by claimed_at, id;

-- name: ListStandingClaimsByAgent :many
-- Every claim the agent has or had.
select * from standing_agent_claim
where agent_id = @agent_id
order by claimed_at, id;

-- name: ListOpenStandingClaimsByEntity :many
select * from standing_agent_claim
where (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
  and released_at is null
order by claimed_at, id;

-- name: FindActiveAgentByClaim :one
-- The ACTIVE agent an item is assigned to. Until the event of a move is handled two may have an open
-- claim on it; the newer one is right.
select a.* from agent_worktree a
join standing_agent_claim c on c.agent_id = a.id
where (c.qualified_id = nullif(@qualified_id::text, '')
       or (c.entity_id = @entity_id::text
           and (@qualified_id::text = '' or c.qualified_id = c.entity_id or c.qualified_id !~ '-[1-9][0-9]*$')))
  and c.released_at is null
  and a.state = 'ACTIVE'
order by c.claimed_at desc, c.id
limit 1;

-- name: ListOpenOrReopenableStandingClaimsByAgent :many
select * from standing_agent_claim
where agent_id = @agent_id and (released_at is null or released_on is not null)
order by claimed_at, id;

-- name: FindOpenStandingClaimByAgentAndEntity :one
select * from standing_agent_claim
where agent_id = @agent_id and released_at is null
  and (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
limit 1;

-- name: FindLatestStandingClaimByAgentAndEntity :one
select * from standing_agent_claim
where agent_id = @agent_id
  and (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
order by claimed_at desc, id
limit 1;

-- name: FindLatestStandingClaimByEntity :one
select * from standing_agent_claim
where (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
order by claimed_at desc, id
limit 1;

-- name: CountOpenStandingClaimsByEntity :one
select count(*) from standing_agent_claim
where (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
  and released_at is null;

-- name: CountExistingStandingClaim :one
select count(*) from standing_agent_claim
where agent_id = @agent_id
  and (qualified_id = nullif(@qualified_id::text, '')
       or (entity_id = @entity_id::text
           and (@qualified_id::text = '' or qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')))
  and (released_at is null or claimed_at = @claimed_at);

-- name: ReleaseStandingClaim :execrows
update standing_agent_claim set
  released_at = @released_at,
  released_by = @released_by,
  released_on = @released_on,
  entity_status = coalesce(@released_on, entity_status)
where id = @id;

-- name: UpdateStandingClaimStatus :execrows
update standing_agent_claim set
  entity_status = sqlc.narg(entity_status)::text
where id = @id;

-- name: HasAnyStandingClaimByAgent :one
select exists (select 1 from standing_agent_claim where agent_id = @agent_id);

-- name: CountOpenWorkItemsByAgent :one
select count(*) from standing_agent_claim
where agent_id = @agent_id
  and released_at is null
  and upper(trim(archetype)) in ('EPIC', 'TICKET')
  and upper(trim(coalesce(entity_status, ''))) not in ('VERIFIED', 'DONE', 'DROPPED', 'RESOLVED', 'OBSOLETE');

-- name: ClearStandingClaimReleasedOn :execrows
update standing_agent_claim set
  released_on = null
where id = @id;

-- --- event-turn deduplication -----------------------------------------------------------------

-- name: ClaimStandingNotice :execrows
insert into standing_agent_notice (agent_id, source_event_id, noticed_at)
values (@agent_id, @source_event_id::text, @noticed_at)
on conflict (agent_id, source_event_id) do nothing;
