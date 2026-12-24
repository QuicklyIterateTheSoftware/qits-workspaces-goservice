-- Why the agent's daemon holds the message said_id, as it last answered (qits-5172): DIALOG, WORKING, ...
-- Null while it does not hold it or gave no reason. The version before does not know the column and
-- leaves it alone, so it can outlive its message until the next answer.
set local lock_timeout = '3s';

alter table agent_worktree
  add column said_held_reason text;
