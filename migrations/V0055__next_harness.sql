-- A project's agent starts anew on a chosen harness, at rest or at once (qits-5859, internal/agents/new_session.go).
--
-- next_harness is the harness of its next new conversation; null keeps the one it has. end_session_force ends the
-- session whatever the agent does, and also restarts an agent that has no session yet: then end_session_id is null
-- and end_session_asked_at alone is the request. After the end it stays true until the next request, and says that the
-- ended session is cut off wherever it still runs. ended_session_asked_at is the request that was done last, so that
-- one which is stated again is not done twice.
--
-- The version before knows none of them, and leaves them as they are. It does not see a request without a session.
set local lock_timeout = '3s';

alter table agent_worktree
  add column next_harness           text,
  add column end_session_force      boolean not null default false,
  add column ended_session_asked_at timestamptz,
  drop constraint ck_agent_worktree_end_session,
  add constraint ck_agent_worktree_end_session check (
    (end_session_id is null or end_session_asked_at is not null) and
    (end_session_asked_at is null or (kind = 'PROJECT' and (end_session_id is not null or end_session_force))));
