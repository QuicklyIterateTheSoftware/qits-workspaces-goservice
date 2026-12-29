-- The removal of an ad-hoc agent that its leader asked for, with the agent resolving first what it has that is not
-- pushed (qits-5852). It goes on while removal_asked_at is set and removal_kept_because is null; that column says why
-- the agent stayed. removal_prompt is what the agent is told, to know it again in its pending_text.
--
-- The version before leaves all of them as they are, and removes nothing by them.
set local lock_timeout = '3s';

alter table agent_worktree
  add column removal_asked_at timestamptz,
  add column removal_asked_by text,
  add column removal_prompt text,
  add column removal_kept_because text,
  add constraint ck_agent_worktree_removal_asked check (removal_asked_at is null or kind = 'ADHOC');
