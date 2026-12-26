-- name: AgentGoalDue :one
insert into agent_goal (agent_id, due_at)
values (@agent_id, @due_at)
on conflict (agent_id) do update set due_at = excluded.due_at
returning told;

-- name: SetAgentGoalTold :exec
update agent_goal set told = @told where agent_id = @agent_id;

-- name: ListDueAgentGoals :many
select * from agent_goal where due_at <= @now::timestamptz order by due_at, agent_id;

-- name: SettleAgentGoal :execrows
-- Only while nothing moved since it was read.
update agent_goal set due_at = null, told = @told, said_id = coalesce(sqlc.narg(said_id), said_id)
where agent_id = @agent_id and due_at = @due_at;

-- name: PutOffAgentGoal :exec
update agent_goal set due_at = @later where agent_id = @agent_id and due_at = @due_at;

-- name: IsAgentGoal :one
select exists (select 1 from agent_goal where agent_id = @agent_id and said_id = @said_id);
