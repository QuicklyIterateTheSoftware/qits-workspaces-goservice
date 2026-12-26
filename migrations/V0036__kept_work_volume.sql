-- The work volumes of qits-system's leases that a recreate left behind (qits-5400): the workspace went on
-- in a container of nodes-control, so nothing mounts its volume any more, and it is purged a week after
-- ended_at (internal/lifecycle/keptvolumes.go). Until then somebody can save work from it. nodes-control
-- keeps the volumes of its own containers as long by itself.
--
-- workspace_id names no row by a foreign key: a volume outlives its workspace. The version before ignores
-- the table, and leaves the volumes in it for good.
set local lock_timeout = '3s';

create table kept_work_volume (
  workspace_id bigint      not null primary key,
  ended_at     timestamptz not null
);
