-- Worker memory requests (qits-5869): per-item temporary memory grants capped at initial_memory_mb.

-- name: InsertWorkerMemoryRequest :one
insert into worker_memory_request (
  id, agent_id, item_qualified_id, item_entity_id, asked_mb, requested_mb, reason, state, created_at
) values (
  @id, @agent_id, @item_qualified_id, @item_entity_id, @asked_mb, @requested_mb, @reason, 'PENDING', @created_at
)
returning *;

-- name: GetWorkerMemoryRequest :one
select * from worker_memory_request where id = @id;

-- name: LockWorkerMemoryRequest :one
select * from worker_memory_request where id = @id for update;

-- name: FindPendingWorkerMemoryRequestByAgentAndItem :one
select * from worker_memory_request
where agent_id = @agent_id
  and state = 'PENDING'
  and (item_entity_id = @item_entity_id::text
       or (nullif(@item_qualified_id::text, '') is not null and lower(item_qualified_id) = lower(@item_qualified_id::text)))
limit 1;

-- name: MaxGrantedMemoryMbByAgent :one
select coalesce(max(granted_mb), 0)::integer
from worker_memory_request
where agent_id = @agent_id and state = 'GRANTED';

-- name: ListActiveGrantsByAgent :many
select * from worker_memory_request
where agent_id = @agent_id and state = 'GRANTED'
order by granted_mb desc nulls last, created_at desc, id desc;

-- name: ListOpenWorkerMemoryRequestsByAgent :many
select * from worker_memory_request
where agent_id = @agent_id and state in ('PENDING', 'GRANTED')
order by created_at desc, id desc;

-- name: ListRecentWorkerMemoryRequestsByAgent :many
select * from worker_memory_request
where agent_id = @agent_id
order by created_at desc, id desc
limit @max_rows::integer;

-- name: ListWorkerMemoryRequests :many
select * from worker_memory_request
where (sqlc.narg(agent_id)::uuid is null or agent_id = sqlc.narg(agent_id)::uuid)
  and (
    (sqlc.narg(state)::text is not null and state = sqlc.narg(state)::text)
    or (sqlc.narg(state)::text is null and (@include_all::boolean or state in ('PENDING', 'GRANTED')))
  )
order by created_at desc, id desc
limit 200;

-- name: SupersedeGrantedWorkerMemoryRequests :execrows
update worker_memory_request set
  state = 'ENDED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = 'superseded'
where agent_id = @agent_id
  and state = 'GRANTED'
  and id <> @exclude_id
  and (item_entity_id = @item_entity_id::text
       or (nullif(@item_qualified_id::text, '') is not null and lower(item_qualified_id) = lower(@item_qualified_id::text)));

-- name: GrantWorkerMemoryRequest :one
update worker_memory_request set
  state = 'GRANTED',
  granted_mb = @granted_mb,
  decided_by = @decided_by,
  decided_at = @decided_at,
  decision_reason = sqlc.narg(decision_reason)::text
where id = @id
returning *;

-- name: RefuseWorkerMemoryRequest :one
update worker_memory_request set
  state = 'REFUSED',
  decided_by = @decided_by,
  decided_at = @decided_at,
  decision_reason = @decision_reason,
  waiting_for_room = false,
  ended_at = @decided_at,
  ended_reason = 'refused'
where id = @id
returning *;

-- name: MarkWorkerMemoryRequestApplied :one
update worker_memory_request set
  applied_at = @applied_at,
  waiting_for_room = false
where id = @id
  and state = 'GRANTED'
  and applied_at is null
returning *;

-- name: MarkWorkerMemoryRequestWaitingForRoom :one
update worker_memory_request set
  waiting_for_room = true,
  room_notified_at = coalesce(room_notified_at, @notified_at)
where id = @id
  and state = 'GRANTED'
  and applied_at is null
returning *;

-- name: ListUnappliedWorkerMemoryRequestsByWorkspace :many
select r.* from worker_memory_request r
join worker w on w.agent_id = r.agent_id
where w.workspace_id = @workspace_id::bigint
  and w.ended_at is null
  and r.state = 'GRANTED'
  and r.applied_at is null
order by r.created_at, r.id;

-- name: ReleaseWorkerMemoryRequestByID :execrows
update worker_memory_request set
  state = 'RELEASED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where id = @id and state in ('PENDING', 'GRANTED');

-- name: ReleaseWorkerMemoryRequestsByAgentAndItem :execrows
update worker_memory_request set
  state = 'RELEASED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where agent_id = @agent_id
  and state in ('PENDING', 'GRANTED')
  and (item_entity_id = @item_entity_id::text
       or (nullif(@item_qualified_id::text, '') is not null and lower(item_qualified_id) = lower(@item_qualified_id::text)));

-- name: ReleaseAllWorkerMemoryRequestsByAgent :execrows
update worker_memory_request set
  state = 'RELEASED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where agent_id = @agent_id and state in ('PENDING', 'GRANTED');

-- name: EndWorkerMemoryRequestsByAgentAndItem :execrows
update worker_memory_request set
  state = 'ENDED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where agent_id = @agent_id
  and state in ('PENDING', 'GRANTED')
  and (item_entity_id = @item_entity_id::text
       or (nullif(@item_qualified_id::text, '') is not null and lower(item_qualified_id) = lower(@item_qualified_id::text)));

-- name: EndWorkerMemoryRequestByID :execrows
update worker_memory_request set
  state = 'ENDED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where id = @id and state in ('PENDING', 'GRANTED');

-- name: EndWorkerMemoryRequestsByAgent :execrows
update worker_memory_request set
  state = 'ENDED',
  waiting_for_room = false,
  ended_at = @ended_at,
  ended_reason = @ended_reason
where agent_id = @agent_id and state in ('PENDING', 'GRANTED');
