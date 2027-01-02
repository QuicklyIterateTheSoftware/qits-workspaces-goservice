-- Warm standby empty workspace pool on cluster nodes (qits-6193).
--
-- A single ACTIVE standby workspace is maintained on a healthy placement node so new node-hosted
-- ad-hoc agents and workers can claim a pre-filled, daemon-connected container immediately with a
-- live cgroup memory resize and zero container restart.
--
-- Start-first deploy & rollback safety: existing binaries use explicit column lists and insert
-- without standby (receiving default false). uq_workspace_active_standby enforces at most 1 active
-- standby cluster-wide even when two instances overlap. On rollback, unclaimed standby rows have
-- adhoc = false, standing = false, project_agents = false, so the previous release's
-- removeEmptyWorkspaces discards any leftover standby after orphanSlotGrace.
set local lock_timeout = '3s';

alter table workspace
  add column standby boolean not null default false;

create unique index uq_workspace_active_standby
  on workspace ((true))
  where status = 'ACTIVE' and standby;
