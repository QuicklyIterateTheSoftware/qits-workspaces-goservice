-- A desk that leaves a node in maintenance ends its directory on the old node without checking for unpushed work (qits-6005).
-- Those previously used directories are marked tell_before_delete so a project issue is filed first, and SweepDirectories keeps
-- them until a week after told_at is set.
--
-- Nullable/defaulted columns only: the version before ignores them.
set local lock_timeout = '3s';

alter table workspace_directory
  add column tell_before_delete boolean not null default false,
  add column filing_at          timestamptz,
  add column told_at            timestamptz,
  add column issue              text;
