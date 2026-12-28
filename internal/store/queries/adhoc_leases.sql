-- The leases of ad-hoc workspaces that this service keeps (qits-5350).

-- name: InsertAdhocLease :one
insert into adhoc_lease (id, workspace_id, holder, state, spec, requested_at)
values (@id, @workspace_id, @holder, 'QUEUED', @spec, @requested_at)
returning *;

-- name: GetAdhocLease :one
select * from adhoc_lease where id = @id;

-- name: LockAdhocLease :one
select * from adhoc_lease where id = @id for update;

-- name: ListAdhocLeases :many
-- What the lease reconcile compares: the leases that are not over, and those a workspace still names.
select * from adhoc_lease l
where state <> 'ENDED' or exists (select 1 from workspace w where w.lease_id = l.id)
order by requested_at, id;

-- name: ListUnreportedAdhocLeases :many
-- The claimed leases whose CLI did not report since the given time.
select id from adhoc_lease
where state in ('GRANTED', 'RUNNING', 'ENDING') and last_report_at <= @since::timestamptz
order by last_report_at, id;

-- name: ClaimAdhocLease :one
-- The holder's CLI takes the lease. A repeated claim keeps granted_at and the state.
update adhoc_lease set
  state = case when state = 'QUEUED' then 'GRANTED' else state end,
  claimant = @claimant::text,
  host = @host::text,
  granted_at = coalesce(granted_at, @at::timestamptz),
  last_report_at = @at::timestamptz
where id = @id
returning *;

-- name: UpdateAdhocLease :one
-- Read the row with LockAdhocLease first. The spec has secrets: it goes with the end.
update adhoc_lease set
  state = @state::text,
  spec = case when @state::text = 'ENDED' then null else spec end,
  detail = @detail,
  exit_code = @exit_code,
  started_at = @started_at,
  last_report_at = @last_report_at,
  ending_since = @ending_since,
  ended_at = @ended_at
where id = @id
returning *;

-- name: DeleteEndedAdhocLeases :execrows
-- One that a workspace still names stays: its end is not applied yet. So does a claimed one of a workspace that
-- its leader may still remove, or has removed: ListRemovedAdhocLeases needs it, however late the machine asks.
delete from adhoc_lease l
where state = 'ENDED' and ended_at < @before::timestamptz
  and not exists (select 1 from workspace w where w.lease_id = l.id)
  and not (claimant is not null and exists (
    select 1 from workspace w where w.id = l.workspace_id and (w.status = 'ACTIVE' or w.removed_by_leader_at is not null)));

-- name: ListRemovedAdhocLeases :many
-- Those of the leases whose workspace its leader removed. Only for the leader, and for the installation that claimed
-- the lease. Not when another installation had the workspace too: each may have files that the other never had.
select l.id, w.workspace_id from adhoc_lease l join workspace w on w.id = l.workspace_id
where l.id = any(@ids::uuid[]) and l.holder = @holder and l.claimant = @claimant::text
  and w.adhoc and w.leader = @holder and w.status <> 'ACTIVE' and w.removed_by_leader_at is not null
  and not exists (select 1 from adhoc_lease o where o.workspace_id = l.workspace_id and o.claimant <> l.claimant)
order by l.id;
