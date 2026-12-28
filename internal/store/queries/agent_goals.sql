-- name: AgentGoalDue :exec
-- The agent is locked first, as everywhere: the row refers to it.
with holder as materialized (select id from agent_worktree where id = @agent_id for key share)
insert into agent_goal (agent_id, due_at, due_since)
select id, @due_at::timestamptz, @since::timestamptz from holder
on conflict (agent_id) do update set due_at = excluded.due_at,
  due_since = case when agent_goal.due_at is null then excluded.due_since else coalesce(agent_goal.due_since, agent_goal.due_at) end;

-- name: AgentGoalFirst :exec
-- A goal is due for an agent that never had one.
with holder as materialized (select id from agent_worktree where id = @agent_id for key share)
insert into agent_goal (agent_id, due_at, due_since)
select id, @due_at::timestamptz, @since::timestamptz from holder
on conflict (agent_id) do nothing;

-- name: AgentGoalAnew :exec
-- The agent's harness is a new one: it was told of nothing, and no goal was sent to it but one on its way.
with holder as materialized (select id from agent_worktree where id = @agent_id for key share)
insert into agent_goal (agent_id, due_at, due_since, anew)
select id, @due_at::timestamptz, @since::timestamptz, true from holder
on conflict (agent_id) do update set due_at = excluded.due_at, due_since = excluded.due_since, anew = true, anew_said = null,
  told = '{}', sent = case when agent_goal.said_id is not null then agent_goal.sent end, sent_before = null;

-- name: ListAgentGoalsDue :many
-- Since when a goal is due for each of these agents that has one due.
select agent_id, coalesce(due_since, due_at)::timestamptz as since from agent_goal
where agent_id = any(@agent_ids::uuid[]) and due_at is not null;

-- name: ListDueAgentGoals :many
-- A worker that ends starts nothing new.
select * from agent_goal g where g.due_at <= @now::timestamptz
  and not exists (select 1 from worker w where w.agent_id = g.agent_id and w.ending_at is not null)
order by g.due_at, g.agent_id;

-- name: SettleAgentGoal :execrows
-- Nothing is to be sent. Only while nothing moved since it was read.
update agent_goal set due_at = null, due_since = null, told = @told, anew = false
where agent_id = @agent_id and due_at = @due_at;

-- name: SayAgentGoal :execrows
-- SettleAgentGoal with a message to send: told waits until it is taken. next is when more is due, if anything.
update agent_goal set due_at = sqlc.narg(next), said_id = sqlc.narg(said_id)::uuid, said_told = @said_told, sent_before = sent, sent = @sent,
  anew_said = sqlc.narg(said_id)::uuid
where agent_id = @agent_id and due_at = @due_at;

-- name: PutOffAgentGoal :exec
update agent_goal set due_at = @later where agent_id = @agent_id and due_at = @due_at;

-- name: TakeAgentGoal :many
-- The agent has taken the message, if it was a goal: one row then, with what it named. Its row still has the text.
update agent_goal g set told = coalesce(g.said_told, g.told), said_id = null, said_told = null,
  active = (select json_build_object('text', a.said_text, 'items', coalesce(g.sent, ''))::text from agent_worktree a
    where a.id = g.agent_id and a.said_text is not null),
  anew = g.anew and g.anew_said is distinct from g.said_id, due_since = case when g.due_at is not null then g.due_since end
where g.agent_id = @agent_id and g.said_id = @said_id
returning coalesce(g.sent, '')::text;

-- name: DropAgentGoal :execrows
-- The message was a goal and is given up: a new one is due.
update agent_goal set due_at = greatest(due_at, @later::timestamptz), said_id = null, said_told = null, sent = sent_before
where agent_id = @agent_id and said_id = @said_id;

-- name: IsAgentGoal :one
select exists (select 1 from agent_goal where agent_id = @agent_id and said_id = @said_id);

-- name: ListActiveAgentGoals :many
select * from agent_goal where active is not null and said_id is null order by agent_id;

-- name: EndAgentGoal :execrows
-- The active goal is cleared, or cannot be. What can go on is named in the next one, whatever the last one named.
update agent_goal set active = null, told = @told, sent = null, sent_before = null,
  due_at = greatest(due_at, @at::timestamptz), due_since = case when due_at is null then @at::timestamptz else coalesce(due_since, due_at) end
where agent_id = @agent_id and active = sqlc.narg(active)::text and told = @was and said_id is null;

-- name: AgentGoalAfterWait :exec
-- A wait on the item has ended, so the item counts as not told of, and the same goal may be sent again. A wait
-- without an item held back all of them. The agent is locked first, as everywhere.
with holder as materialized (
  select id from agent_worktree
  where id = sqlc.narg(agent_id)::uuid
     or (commissioned_token_subject = sqlc.narg(subject)::text and state = 'ACTIVE')
  order by id for update
)
update agent_goal g set due_at = greatest(g.due_at, @at::timestamptz),
  due_since = case when g.due_at is null then @at::timestamptz else coalesce(g.due_since, g.due_at) end,
  told = (g.told::jsonb - @qualified_id::text)::text,
  said_told = (g.said_told::jsonb - @qualified_id::text)::text,
  sent = case when g.said_id is null then null else g.sent end
from holder where g.agent_id = holder.id;

-- name: ListItemsAgentWaitsOn :many
-- The items that the agent has an OPEN wait for, whether it holds the wait as an agent or, as a standing
-- agent does, by its credential's subject. '' is a wait that names no item.
select distinct coalesce(work_qualified_id, '')::text from agent_wait
where state = 'OPEN'
  and (agent_id = @agent_id::uuid or project_agent_subject = sqlc.narg(subject)::text);
