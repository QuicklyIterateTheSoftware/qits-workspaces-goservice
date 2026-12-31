-- Drop the WORKSPACE lease-home schema that Release 1 of qits-5398 (2026.1231.232701) stopped
-- reading and writing: workspace.target_id (qits-system execution target UUID) and
-- kept_work_volume (kept work volumes of qits-system leases left behind on recreate).
--
-- workspace.lease_id, workspace.home, workspace.queued_at and adhoc_lease remain in use for
-- ad-hoc workspaces. Release 1 already stopped referencing workspace.target_id and
-- kept_work_volume, so this migration is safe alongside Release 1 under start-first deploys.
-- Versions older than 2026.1231.232701 still read them; rollback_floor in
-- .config/qits/deployments.yml is raised to 2026.1231.232701.
set local lock_timeout = '3s';

alter table workspace
  drop column if exists target_id;

drop table if exists kept_work_volume;
