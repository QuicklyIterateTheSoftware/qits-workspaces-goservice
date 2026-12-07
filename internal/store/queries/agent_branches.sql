-- The branches agents pushed: AgentBranchRepository of the Java service.

-- name: UpsertAgentBranch :exec
-- Records a push. A later push of the same branch moves its sha and time.
insert into agent_branch (agent_id, repository_id, branch, sha, pushed_at)
values (@agent_id, @repository_id, @branch, @sha, @pushed_at)
on conflict (agent_id, repository_id, branch) do update
set sha = excluded.sha, pushed_at = excluded.pushed_at;

-- name: ListAgentBranches :many
select * from agent_branch where agent_id = $1 order by pushed_at;

-- name: ListAgentBranchesOfAgents :many
select * from agent_branch where agent_id = any(@agent_ids::uuid[]) order by pushed_at;

-- name: AgentsOnBranch :many
-- The agents that pushed this branch of this repository.
select agent_id from agent_branch where repository_id = $1 and branch = $2 order by pushed_at;
