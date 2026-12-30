-- The usage limits of each provider (qits-5705, internal/agents/quota.go).

-- name: LockProviderQuota :one
-- One limit, locked: several agents report it at once.
select * from provider_quota
where harness = @harness and quota_group = @quota_group and quota_window = @quota_window
for update;

-- name: InsertProviderQuota :execrows
-- The first value of a limit: 0 when another report was first.
insert into provider_quota (harness, quota_group, quota_window, used_percent, resets_at, reported_at, session_id, agent_id)
values (@harness, @quota_group, @quota_window, @used_percent, @resets_at, @reported_at, @session_id, @agent_id)
on conflict do nothing;

-- name: UpdateProviderQuota :exec
update provider_quota set used_percent = @used_percent, resets_at = @resets_at, reported_at = @reported_at,
  session_id = @session_id, agent_id = @agent_id
where harness = @harness and quota_group = @quota_group and quota_window = @quota_window;

-- name: DeleteOmittedProviderQuotas :execrows
-- Drop older windows omitted by a newer report for the same harness and group.
delete from provider_quota
where harness = @harness
  and quota_group = @quota_group
  and not quota_window = any(@windows::text[])
  and reported_at < @before;

-- name: ListProviderQuotas :many
select * from provider_quota order by harness, quota_group, quota_window;

-- name: LastProviderQuotaHistory :one
select * from provider_quota_history
where harness = @harness and quota_group = @quota_group and quota_window = @quota_window
order by id desc limit 1;

-- name: InsertProviderQuotaHistory :exec
insert into provider_quota_history (harness, quota_group, quota_window, used_percent, resets_at, reported_at, agent_id)
values (@harness, @quota_group, @quota_window, @used_percent, @resets_at, @reported_at, @agent_id);

-- name: ListProviderQuotaHistory :many
-- What a harness's limits were from since on, oldest first.
select * from provider_quota_history
where harness = @harness and reported_at >= @since
order by id limit @most;

-- name: DeleteProviderQuotaHistory :execrows
delete from provider_quota_history where reported_at < @before;

-- name: SetAgentQuotaModel :exec
update agent_worktree set quota_model = @model::text, quota_model_at = @at::timestamptz where id = @id;

-- name: FindQuotaModel :one
-- The model a harness's workers use: that of the newest report of one, else of any of its agents.
select quota_model::text from agent_worktree
where harness = @harness and quota_model is not null
order by (kind = 'WORKER') desc, quota_model_at desc
limit 1;

-- name: SetAgentUsageLimit :exec
-- The agent waits for the reset of a usage limit. Not in UpdateAgent, so whoever writes the whole row leaves it.
update agent_worktree set usage_limit_since = @since::timestamptz, usage_limit_until = @until, usage_limit_window = @quota_window,
  usage_limit_command = @command
where id = @id;

-- name: EndAgentUsageLimit :exec
update agent_worktree set usage_limit_over = usage_limit_since, usage_limit_since = null, usage_limit_until = null,
  usage_limit_window = null, usage_limit_command = null
where id = @id and usage_limit_since is not null;
