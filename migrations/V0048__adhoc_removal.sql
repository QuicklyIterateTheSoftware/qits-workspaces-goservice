-- When the leader of an ad-hoc workspace removed it with its last agent (qits-5784). Their CLI deletes the
-- workspace's files on their machine only by this. Null for every other end, and for one before this column.
--
-- The version before does not know it, and leaves it as it is.
set local lock_timeout = '3s';

alter table workspace
  add column removed_by_leader_at timestamptz;
