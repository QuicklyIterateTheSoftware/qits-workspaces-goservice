-- Standing project agents, their claims, and event-turn deduplication (qits-4213).

-- name: InsertStandingAgent :one
insert into agent_worktree (
  id, repository_id, kind, project_id, project_slug, agent_name, surface, description,
  harness, state, run_state, created_at, queued_at
) values (
  @id, @repository_id, 'STANDING', @project_id, @project_slug, @agent_name, @surface, @description,
  @harness, 'ACTIVE', 'QUEUED', @created_at, @queued_at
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
  and (lower(project_id) = lower(@project::text) or lower(project_slug) = lower(@project::text))
order by agent_name, created_at;

-- name: FindActiveStandingAgentByProjectAndName :one
select * from agent_worktree
where kind = 'STANDING' and state = 'ACTIVE'
  and lower(project_id) = lower(@project_id::text)
  and lower(agent_name) = lower(@agent_name::text)
limit 1;

-- name: UpdateStandingAgentMeta :execrows
update agent_worktree set
  project_slug = @project_slug,
  surface = @surface,
  description = @description,
  repository_id = @repository_id
where id = @id;

-- name: LockStandingReconcile :exec
-- One standing reconcile pass at a time, over every process on this schema: held until the
-- transaction ends.
select pg_advisory_xact_lock(hashtextextended('standing-reconcile:' || current_schema(), 0));

-- --- claims -----------------------------------------------------------------------------------

-- name: InsertStandingClaim :one
insert into standing_agent_claim (
  id, agent_id, entity_id, qualified_id, archetype, title, claimed_by, claimed_at
) values (
  @id, @agent_id, @entity_id, @qualified_id, @archetype, @title, @claimed_by, @claimed_at
)
returning *;

-- name: ListOpenStandingClaimsByAgent :many
select * from standing_agent_claim
where agent_id = @agent_id and released_at is null
order by claimed_at, id;

-- name: ListOpenStandingClaimsByEntity :many
select * from standing_agent_claim
where entity_id = @entity_id::text and released_at is null
order by claimed_at, id;

-- name: ListOpenOrReopenableStandingClaimsByAgent :many
select * from standing_agent_claim
where agent_id = @agent_id and (released_at is null or released_on is not null)
order by claimed_at, id;

-- name: FindOpenStandingClaimByAgentAndEntity :one
select * from standing_agent_claim
where agent_id = @agent_id and entity_id = @entity_id::text and released_at is null
limit 1;

-- name: FindLatestStandingClaimByAgentAndEntity :one
select * from standing_agent_claim
where agent_id = @agent_id and entity_id = @entity_id::text
order by claimed_at desc, id
limit 1;

-- name: FindLatestStandingClaimByEntity :one
select * from standing_agent_claim
where entity_id = @entity_id::text
order by claimed_at desc, id
limit 1;

-- name: CountOpenStandingClaimsByEntity :one
select count(*) from standing_agent_claim
where entity_id = @entity_id::text and released_at is null;

-- name: CountExistingStandingClaim :one
select count(*) from standing_agent_claim
where agent_id = @agent_id and entity_id = @entity_id::text
  and (released_at is null or claimed_at = @claimed_at);

-- name: ReleaseStandingClaim :execrows
update standing_agent_claim set
  released_at = @released_at,
  released_by = @released_by,
  released_on = @released_on
where id = @id;

-- name: ClearStandingClaimReleasedOn :execrows
update standing_agent_claim set
  released_on = null
where id = @id;

-- name: ListOpenStandingClaimsByEntityAndAgents :many
select * from standing_agent_claim
where entity_id = @entity_id::text and released_at is null
  and agent_id = any(@agent_ids::uuid[])
order by claimed_at, id;

-- name: FindOpenStandingClaimByQualifiedIDInProject :many
select c.* from standing_agent_claim c
join agent_worktree a on a.id = c.agent_id
where c.released_at is null
  and a.kind in ('STANDING', 'ADHOC')
  and a.state = 'ACTIVE'
  and lower(c.qualified_id) = lower(@qualified_id::text)
  and (lower(a.project_id) = lower(@project::text) or lower(a.project_slug) = lower(@project::text))
order by c.claimed_at, c.id;

-- --- event-turn deduplication -----------------------------------------------------------------

-- name: ClaimStandingNotice :execrows
insert into standing_agent_notice (agent_id, source_event_id, noticed_at)
values (@agent_id, @source_event_id::text, @noticed_at)
on conflict (agent_id, source_event_id) do nothing;
