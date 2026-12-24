-- The branches agents pushed: AgentBranchRepository of the Java service. agents.sql says how a repository
-- is found.

-- name: UpdateAgentBranch :execrows
-- A later push of the same branch moves its sha and time, and brings the repository's name of today.
update agent_branch set sha = @sha, pushed_at = @pushed_at,
  repository_project = coalesce(sqlc.narg(new_project)::text, repository_project),
  repository_name = coalesce(sqlc.narg(new_name)::text, repository_name),
  repository_named_at = case when sqlc.narg(new_name)::text is not null then now() else repository_named_at end
where agent_id = @agent_id and branch = @branch
  and (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)));

-- name: InsertAgentBranch :execrows
-- Records the first push. One that another writer recorded in between changes nothing (0).
insert into agent_branch (agent_id, repository_id, branch, sha, pushed_at, repository_project, repository_name, repository_named_at)
values (@agent_id, nullif(@repository_id::text, ''), @branch, @sha, @pushed_at,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end)
on conflict do nothing;

-- name: ListAgentBranches :many
select * from agent_branch where agent_id = $1 order by pushed_at;

-- name: ListAgentBranchesOfAgents :many
select * from agent_branch where agent_id = any(@agent_ids::uuid[]) order by pushed_at;

-- name: AgentsOnBranch :many
-- The agents that pushed this branch of this repository.
select agent_id from agent_branch
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and branch = @branch
order by pushed_at;
