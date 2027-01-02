-- The history's own write: WorkspaceHistoryService.updateNarrative of the Java service (qits-3347).

-- name: UpdateWorkspaceNarrative :one
-- Sets the preamble and the result; a null one stays as it is.
update workspace set
  preamble = coalesce(sqlc.narg(preamble)::text, preamble),
  result = coalesce(sqlc.narg(result)::text, result)
where id = @id
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing,
  adhoc, leader, host, daemon_api_token, project_agents, admin_agents, repository_project,
  repository_name, repository_named_at, agent_configuration_error, recreate_requested_at,
  recreate_requested_by, home, container_id, node, container_generation, container_gone_at,
  container_oom_generation, daemon_connected_at, removed_by_leader_at, container_memory_mb,
  container_memory_target_mb, container_memory_waits, last_oom_at, last_oom_memory_mb, standby;
