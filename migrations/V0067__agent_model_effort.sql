-- Optional per-agent model and effort overrides for project agents (qits-5888).
--
-- model and effort are what the current conversation was started with (null means the harness default).
-- next_model and next_effort are what the next new conversation will start with; EndSession promotes them
-- (including null, which clears back to the harness default).
set local lock_timeout = '3s';

alter table agent_worktree
  add column model       text,
  add column effort      text,
  add column next_model  text,
  add column next_effort text;
