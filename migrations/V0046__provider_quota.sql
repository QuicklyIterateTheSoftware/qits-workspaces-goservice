-- How much of each provider's usage limits is used (qits-5705), as the agents' status lines report it. One row for
-- each limit: the harness, the group of models it is for ('' for none) and its window (FIVE_HOUR, WEEKLY).
create table provider_quota (
  harness      text             not null,
  quota_group  text             not null,
  quota_window text             not null,
  used_percent double precision not null,
  -- Unknown for a limit that nobody uses.
  resets_at    timestamptz,
  reported_at  timestamptz      not null,
  -- Who reported the value: only that session may take it back within one window.
  session_id   text             not null,
  agent_id     uuid             not null,
  constraint pk_provider_quota primary key (harness, quota_group, quota_window)
);

-- A row when the used share moved by a whole point or the window changed; kept for 90 days.
create table provider_quota_history (
  id           bigint generated always as identity,
  harness      text             not null,
  quota_group  text             not null,
  quota_window text             not null,
  used_percent double precision not null,
  resets_at    timestamptz,
  reported_at  timestamptz      not null,
  agent_id     uuid             not null,
  constraint pk_provider_quota_history primary key (id)
);
create index ix_provider_quota_history_limit on provider_quota_history (harness, quota_group, quota_window, id);
create index ix_provider_quota_history_reported on provider_quota_history (harness, reported_at);

-- quota_model is the model of the agent's last report of its limits: it says which group its harness uses.
--
-- usage_limit_since: the agent's harness stopped at a usage limit then, and waits for its reset. until and window may
-- be unknown. command is the harness that said so itself, null when this service found it out by the stored limit.
-- over is the since of the last such wait that ended, so that a late word of it begins none.
--
-- The version before knows none of them, and leaves them as they are.
set local lock_timeout = '3s';

alter table agent_worktree
  add column quota_model         text,
  add column quota_model_at      timestamptz,
  add column usage_limit_since   timestamptz,
  add column usage_limit_until   timestamptz,
  add column usage_limit_window  text,
  add column usage_limit_command text,
  add column usage_limit_over    timestamptz;
