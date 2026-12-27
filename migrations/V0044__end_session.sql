-- A project's agent gets a new, empty conversation (qits-5513, internal/agents/new_session.go).
--
-- end_session_id is the session its project asks to end, end_session_asked_at when it was asked for first. Both
-- are null again once it is done or withdrawn. ended_session_id is the last session that was ended so: nothing
-- brings it back, and while the row has no other session the next start begins an empty one.
--
-- The version before knows none of them, and leaves them as they are.
set local lock_timeout = '3s';

alter table agent_worktree
  add column end_session_id       text,
  add column end_session_asked_at timestamptz,
  add column ended_session_id     text,
  add constraint ck_agent_worktree_end_session check (
    (end_session_id is null) = (end_session_asked_at is null) and (end_session_id is null or kind = 'PROJECT'));
