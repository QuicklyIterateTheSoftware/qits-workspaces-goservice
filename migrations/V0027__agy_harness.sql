-- The Antigravity CLI (agy) is a third agent harness (qits-5160). The version before refuses an AGY
-- agent at dispatch, so it never writes or reads one.
set local lock_timeout = '3s';

alter table agent_worktree
  drop constraint ck_agent_worktree_harness,
  add constraint ck_agent_worktree_harness check (harness in ('CLAUDE','KIMI','AGY'));
