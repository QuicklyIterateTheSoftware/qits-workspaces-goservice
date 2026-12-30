-- The workers (qits-5421): agents bound to no project and no item, and their lives.

-- name: InsertWorkerAgent :one
insert into agent_worktree (
  id, repository_id, kind, agent_name, surface, description, harness, state, run_state, created_at, queued_at,
  pending_text, repository_project, repository_name, repository_named_at
) values (
  @id, nullif(@repository_id::text, ''), 'WORKER', 'worker-' || nextval('worker_number'), @surface, @description, @harness,
  'ACTIVE', 'QUEUED', @created_at, @created_at,
  sqlc.narg(pending_text)::text, sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end
)
returning *;

-- name: InsertWorker :one
insert into worker (agent_id, created_at, created_by, request_key, initial_per_worker, initial_memory_mb)
values (@agent_id, @created_at, @created_by, sqlc.narg(request_key), sqlc.narg(initial_per_worker)::integer, sqlc.narg(initial_memory_mb)::integer)
returning *;

-- name: GetWorker :one
select * from worker where agent_id = @agent_id;

-- name: GetWorkerByName :one
select w.* from worker w
join agent_worktree a on a.id = w.agent_id
where lower(trim(a.agent_name)) = lower(trim(@name::text))
order by w.created_at desc
limit 1;

-- name: GetWorkerByRequestKey :one
select * from worker where request_key = @request_key::text;

-- name: LockWorker :one
select * from worker where agent_id = @agent_id for update;

-- name: LockWorkersMovingWith :many
-- The worker, and those that share its workspace and go on, for a move to another one.
select * from worker w
where w.agent_id = @agent_id
   or (w.ending_at is null and w.workspace_id = (select o.workspace_id from worker o where o.agent_id = @agent_id))
order by w.agent_id
for update;

-- name: ListWorkerPlaces :many
-- The workspaces that one more worker may join (qits-5553), that of the oldest worker first: with fewer than
-- @allowed workers, of which an ending one counts until it has ended, and with one that is not ending. So nobody
-- joins a workspace that goes with its last worker. With @workspace_id only that one.
select s.id from worker w
join agent_worktree a on a.id = w.agent_id
join workspace s on s.id = w.workspace_id and s.status = 'ACTIVE' and s.runtime_status <> 'FAILED'
where w.ended_at is null and s.id = coalesce(sqlc.narg(workspace_id)::bigint, s.id)
group by s.id
having count(*) < @allowed::bigint and bool_or(w.ending_at is null and a.state = 'ACTIVE')
order by min(w.created_at), s.id;

-- name: CountOtherWorkers :one
-- The workers that go on in the workspace without this one.
select count(*) from worker w
join agent_worktree a on a.id = w.agent_id and a.state <> 'REMOVED'
where w.agent_id <> @agent_id and w.ended_at is null
  and (w.workspace_id = @workspace_id::bigint or a.workspace_id = @workspace_id::bigint);

-- name: CountOtherStartedWorkers :one
-- Those of CountOtherWorkers that were started in the workspace. Only they are checked at their end.
select count(*) from worker w
join agent_worktree a on a.id = w.agent_id and a.state <> 'REMOVED'
where w.agent_id <> @agent_id and w.ended_at is null and a.started_workspace_id = @workspace_id::bigint;

-- name: ListClaimsLeftToWorker :many
-- Every claim that the worker has or had, but for those of an item that another worker of the workspace holds, or
-- held after it.
select c.* from standing_agent_claim c
where c.agent_id = @agent_id and not exists (
  select 1 from standing_agent_claim o
  join worker w on w.agent_id = o.agent_id and w.ended_at is null and w.workspace_id = @workspace_id::bigint
  where o.agent_id <> c.agent_id and o.qualified_id = c.qualified_id
    and (o.released_at is null or o.claimed_at > c.claimed_at))
order by c.claimed_at, c.id;

-- name: ListLiveWorkers :many
select * from worker where ended_at is null order by created_at, agent_id;

-- name: ListLiveWorkersByWorkspace :many
select * from worker where workspace_id = @workspace_id::bigint and ended_at is null order by created_at, agent_id;

-- name: ListWorkers :many
-- The living ones, and the ended ones too, newest first, when they are asked for.
select * from worker where ended_at is null or @ended::boolean
order by created_at desc, agent_id desc
limit 200;

-- name: UpdateWorker :execrows
update worker set
  workspace_id = @workspace_id, working_at = @working_at,
  ending_at = @ending_at, ending_by = @ending_by, ending_reason = @ending_reason,
  told_at = @told_at, told_left = @told_left, checked_at = @checked_at, held_because = @held_because,
  left_over = @left_over, announced_at = @announced_at, ended_at = @ended_at
where agent_id = @agent_id;

-- name: SetWorkerWorkspace :execrows
update worker set workspace_id = @workspace_id where agent_id = @agent_id and ending_at is null;

-- name: KeepWorkerRemoval :exec
update worker set removed_event = @removed_event::text where agent_id = @agent_id;

-- name: IsWorkerWorkspace :one
select exists (select 1 from worker where workspace_id = @workspace_id::bigint);

-- name: CountWorkersWithoutRoom :one
-- The workspaces of living workers, made or still to be made, whose container does not take its memory yet: the free
-- room is theirs already. Those that share one count once.
select count(distinct coalesce(w.workspace_id::text, w.agent_id::text)) from worker w
left join workspace s on s.id = w.workspace_id and s.status = 'ACTIVE'
where w.ended_at is null and w.ending_at is null
  and coalesce(s.runtime_status, 'STOPPED') not in ('PROVISIONING', 'RUNNING');
