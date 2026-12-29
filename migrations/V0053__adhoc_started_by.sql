-- Who started an ad-hoc agent (qits-5614): agent:<id> for an admin agent, else the person's subject at qits-idp. It is
-- written with the insert, and nothing is decided by it. Null for an agent from before this column.
--
-- The version before leaves it null.
set local lock_timeout = '3s';

alter table agent_worktree
  add column started_by text;
