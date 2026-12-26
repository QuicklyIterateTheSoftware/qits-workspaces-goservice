-- The work volumes that a recreate left behind (qits-5400, internal/lifecycle/keptvolumes.go).

-- name: KeepWorkVolume :exec
insert into kept_work_volume (workspace_id, ended_at) values (@workspace_id, @ended_at)
on conflict (workspace_id) do update set ended_at = excluded.ended_at;

-- name: IsWorkVolumeKept :one
select exists (select 1 from kept_work_volume where workspace_id = @workspace_id);

-- name: ForgetWorkVolumesInUse :exec
-- A lease has the volume again: it is the workspace's own, and ends with it.
delete from kept_work_volume k
where exists (select 1 from workspace w where w.id = k.workspace_id and w.home = 'lease' and w.status = 'ACTIVE');

-- name: ListWorkVolumesToPurge :many
select workspace_id from kept_work_volume where ended_at <= @before::timestamptz order by ended_at;

-- name: ForgetWorkVolume :exec
delete from kept_work_volume where workspace_id = @workspace_id;
