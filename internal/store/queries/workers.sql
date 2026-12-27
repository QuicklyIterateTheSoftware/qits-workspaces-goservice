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
insert into worker (agent_id, created_at, created_by, request_key) values (@agent_id, @created_at, @created_by, sqlc.narg(request_key))
returning *;

-- name: GetWorker :one
select * from worker where agent_id = @agent_id;

-- name: GetWorkerByRequestKey :one
select * from worker where request_key = @request_key::text;

-- name: LockWorker :one
select * from worker where agent_id = @agent_id for update;

-- name: ListLiveWorkers :many
select * from worker where ended_at is null order by created_at, agent_id;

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
-- The living workers whose container does not take its memory yet: the free room is theirs already.
select count(*) from worker w
left join workspace s on s.id = w.workspace_id and s.status = 'ACTIVE'
where w.ended_at is null and w.ending_at is null
  and coalesce(s.runtime_status, 'STOPPED') not in ('PROVISIONING', 'RUNNING');
