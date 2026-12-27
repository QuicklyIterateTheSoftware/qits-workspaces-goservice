-- name: AgentGoalDue :one
insert into agent_goal (agent_id, due_at)
values (@agent_id, @due_at)
on conflict (agent_id) do update set due_at = excluded.due_at
returning *;

-- name: AgentGoalFirst :exec
-- A goal is due for an agent that never had one.
insert into agent_goal (agent_id, due_at) values (@agent_id, @due_at) on conflict (agent_id) do nothing;

-- name: SetAgentGoalTold :exec
update agent_goal set told = @told, said_told = sqlc.narg(said_told), sent = sqlc.narg(sent) where agent_id = @agent_id;

-- name: ListDueAgentGoals :many
select * from agent_goal where due_at <= @now::timestamptz order by due_at, agent_id;

-- name: SettleAgentGoal :execrows
-- Nothing is to be sent. Only while nothing moved since it was read.
update agent_goal set due_at = null, told = @told
where agent_id = @agent_id and due_at = @due_at;

-- name: SayAgentGoal :execrows
-- SettleAgentGoal with a message to send: told waits until it is taken. next is when another is due, if any.
update agent_goal set due_at = sqlc.narg(next), said_id = @said_id, said_told = @said_told, sent_before = sent, sent = @sent
where agent_id = @agent_id and due_at = @due_at;

-- name: PutOffAgentGoal :exec
update agent_goal set due_at = @later where agent_id = @agent_id and due_at = @due_at;

-- name: TakeAgentGoal :many
-- The agent has taken the message, if it was a goal: one row then, with what it named.
update agent_goal set told = coalesce(said_told, told), said_id = null, said_told = null
where agent_id = @agent_id and said_id = @said_id
returning coalesce(sent, '')::text;

-- name: DropAgentGoal :execrows
-- The message was a goal and is given up: a new one is due.
update agent_goal set due_at = greatest(due_at, @later::timestamptz), said_id = null, said_told = null, sent = sent_before
where agent_id = @agent_id and said_id = @said_id;

-- name: IsAgentGoal :one
select exists (select 1 from agent_goal where agent_id = @agent_id and said_id = @said_id);

-- name: AgentGoalAfterWait :exec
-- A wait on the item has ended, so the item counts as not told of. The agent is locked first, as everywhere.
with holder as materialized (
  select id from agent_worktree
  where id = sqlc.narg(agent_id)::uuid
     or (commissioned_token_subject = sqlc.narg(subject)::text and state = 'ACTIVE')
  order by id for update
)
update agent_goal g set due_at = greatest(g.due_at, @at::timestamptz),
  told = (g.told::jsonb - @qualified_id::text)::text,
  said_told = (g.said_told::jsonb - @qualified_id::text)::text
from holder where g.agent_id = holder.id;

-- name: ListItemsAgentWaitsOn :many
-- The items that the agent has an OPEN wait for, whether it holds the wait as an agent or, as a standing
-- agent does, by its credential's subject.
select distinct work_qualified_id::text from agent_wait
where state = 'OPEN' and work_qualified_id is not null
  and (agent_id = @agent_id::uuid or project_agent_subject = sqlc.narg(subject)::text);
