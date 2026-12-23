-- Ad-hoc agents: led by a person in a workspace on that person's machine (qits-4755).

-- name: InsertAdhocAgent :one
-- Placed and RUNNING from the start: an ad-hoc agent never waits in the queue.
insert into agent_worktree (
  id, workspace_id, repository_id, kind, project_id, project_slug, agent_name, entity_id, ticket_id, epic_id,
  wrapper_branch, harness, state, run_state, created_at, placed_at, causation_id, admin_agent
) values (
  @id, @workspace_id, @repository_id, 'ADHOC', @project_id, @project_slug, @agent_name, @entity_id, @ticket_id, @epic_id,
  @wrapper_branch, @harness, 'ACTIVE', 'RUNNING', @created_at, @placed_at, @causation_id, @admin_agent
)
returning *;

-- name: ListActiveAdhocAgents :many
select * from agent_worktree where kind = 'ADHOC' and state = 'ACTIVE' order by created_at;

-- name: ListLiveAdhocAgentsByLeader :many
-- A person's own agents, newest first.
select a.* from agent_worktree a
join workspace w on w.id = a.workspace_id
where a.kind = 'ADHOC' and a.state <> 'REMOVED' and w.leader = @leader::text
order by a.created_at desc;
