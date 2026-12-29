-- Ad-hoc agents: led by a person in a workspace on that person's machine (qits-4755).

-- name: InsertAdhocAgent :one
-- Placed and RUNNING from the start: an ad-hoc agent never waits in the queue. A numbered one gets the lowest
-- number that no ACTIVE agent has, in any project.
insert into agent_worktree (
  id, workspace_id, repository_id, kind, project_slug, agent_name, entity_id, ticket_id, epic_id,
  wrapper_branch, harness, state, run_state, created_at, placed_at, causation_id, admin_agent,
  repository_project, repository_name, repository_named_at, adhoc_number, started_by
) values (
  @id, @workspace_id, nullif(@repository_id::text, ''), 'ADHOC', @project_slug, @agent_name, @entity_id, @ticket_id, @epic_id,
  @wrapper_branch, @harness, 'ACTIVE', 'RUNNING', @created_at, @placed_at, @causation_id, @admin_agent,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end,
  case when @numbered::boolean then (
    select min(n)::integer
    from generate_series(1, (select count(*) + 1 from agent_worktree where state = 'ACTIVE' and adhoc_number is not null)) n
    where not exists (select 1 from agent_worktree a where a.state = 'ACTIVE' and a.adhoc_number = n)
  ) end, @started_by
)
returning *;

-- name: ListActiveAdhocAgents :many
select * from agent_worktree where kind = 'ADHOC' and state = 'ACTIVE' order by created_at;

-- name: SetAgentSessionName :exec
-- The one writer of session_name: UpdateAgent leaves it alone.
update agent_worktree set session_name = @session_name::text where id = @id;

-- name: ListAgentsNamedForWork :many
-- Those whose session name says how much of their work is done (qits-5063, qits-5619).
select * from agent_worktree where kind in ('ADHOC', 'WORKER') and state = 'ACTIVE' order by created_at;
-- name: ListAgentIDsNamedForClaimedEntity :many
-- Those of ListAgentsNamedForWork that hold an item or held it once.
select distinct a.id from agent_worktree a
join standing_agent_claim c on c.agent_id = a.id
where a.kind in ('ADHOC', 'WORKER') and a.state = 'ACTIVE'
  and (c.qualified_id = nullif(@qualified_id::text, '')
       or (c.entity_id = @entity_id::text
           and (@qualified_id::text = '' or c.qualified_id = c.entity_id or c.qualified_id !~ '-[1-9][0-9]*$')))
order by a.id;

-- name: ListLiveAdhocAgentsByLeader :many
-- A person's own agents, newest first.
select a.* from agent_worktree a
join workspace w on w.id = a.workspace_id
where a.kind = 'ADHOC' and a.state <> 'REMOVED' and w.leader = @leader::text
order by a.created_at desc;

-- name: SetAdhocRemoval :exec
-- Begins or ends the removal that the leader asked for (V0056): UpdateAgent leaves it alone.
update agent_worktree set
  removal_asked_at = @asked_at,
  removal_asked_by = @asked_by,
  removal_prompt = @prompt,
  removal_kept_because = @kept_because,
  removal_heard_at = null,
  removal_idle_at = null,
  removal_seen_at = @seen_at,
  removal_claimed_at = @claimed_at
where id = @id and kind = 'ADHOC';

-- name: SetAdhocRemovalTurn :exec
-- What the agent's frames say of the turn in which it resolves its work.
update agent_worktree set
  removal_heard_at = @heard_at,
  removal_idle_at = @idle_at,
  removal_seen_at = @seen_at
where id = @id and kind = 'ADHOC';

-- name: SetAdhocRemovalClaim :exec
update agent_worktree set removal_claimed_at = @claimed_at where id = @id and kind = 'ADHOC';

-- name: ListAdhocRemovals :many
-- The agents whose asked removal goes on.
select * from agent_worktree
where kind = 'ADHOC' and state = 'ACTIVE' and removal_asked_at is not null and removal_kept_because is null
order by removal_asked_at;
