-- A token renewal that waits until its agent is at rest (qits-5534, internal/agents/renew_noted.go).
--
-- token_renewal_requested_at and _requested_by are who asked for it first, and when; null when nothing is noted.
-- _failures counts the tries that failed in a row, _failed_at and _error are the last one's. UpdateAgent and
-- UpdateProjectAgent clear all of them with every change of commissioned_token.
--
-- The version before knows none of them, and leaves them as they are.
set local lock_timeout = '3s';

alter table agent_worktree
  add column token_renewal_requested_at timestamptz,
  add column token_renewal_requested_by text,
  add column token_renewal_failures     integer not null default 0,
  add column token_renewal_failed_at    timestamptz,
  add column token_renewal_error        text;
