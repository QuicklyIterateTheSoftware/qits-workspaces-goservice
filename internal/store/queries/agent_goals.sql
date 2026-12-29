-- name: AgentGoalFirst :exec
-- A goal is due for an agent that has none due: an item of its goes on, or one of needs is not in told yet. The agent
-- is locked first, as everywhere: the row refers to it.
with holder as materialized (select id from agent_worktree where id = @agent_id for key share)
insert into agent_goal (agent_id, due_at, due_since)
select id, @at::timestamptz, @at::timestamptz from holder
on conflict (agent_id) do update set due_at = excluded.due_at, due_since = excluded.due_since
  where agent_goal.due_at is null and agent_goal.said_id is null
    and (@goes_on::boolean or exists (select 1 from unnest(@needs::text[]) n
      where agent_goal.told::jsonb ->> n is distinct from 'NEEDS'));

-- name: AgentGoalAnew :exec
-- The agent's harness is a new one: it was told of nothing.
with holder as materialized (select id from agent_worktree where id = @agent_id for key share)
insert into agent_goal (agent_id, due_at, due_since, anew)
select id, @at::timestamptz, @at::timestamptz, true from holder
on conflict (agent_id) do update set due_at = excluded.due_at, due_since = excluded.due_since, anew = true, anew_said = null,
  told = '{}';

-- name: ListAgentGoalsDue :many
-- Since when a goal is due for each of these agents that has one due. due_since is null while due_at only says when
-- the next one may be sent, and stays until the session took the goal.
select agent_id, due_since::timestamptz as since from agent_goal
where agent_id = any(@agent_ids::uuid[]) and due_at is not null and due_since is not null and said_id is null;

-- name: ListDueAgentGoals :many
-- A worker that ends starts nothing new.
select * from agent_goal g where g.due_at <= @now::timestamptz
  and not exists (select 1 from worker w where w.agent_id = g.agent_id and w.ending_at is not null)
order by g.due_at, g.agent_id;

-- name: SettleAgentGoal :execrows
-- No goal is to be sent now. Only while nothing moved since it was read.
update agent_goal set due_at = null, due_since = null, told = @told, anew = false
where agent_id = @agent_id and due_at = @due_at;

-- name: SayAgentGoal :execrows
-- The goal is on its way, and the next one is due again.
update agent_goal set due_at = sqlc.narg(again), told = @told, said_id = sqlc.narg(said_id)::uuid, anew_said = sqlc.narg(said_id)::uuid
where agent_id = @agent_id and due_at = @due_at;

-- name: PutOffAgentGoal :exec
update agent_goal set due_at = @later where agent_id = @agent_id and due_at = @due_at;

-- name: TakeAgentGoal :execrows
-- The agent has taken the message, if it was a goal: one row then. Its row still has the text.
update agent_goal g set said_id = null,
  active = (select json_build_object('text', a.said_text)::text from agent_worktree a
    where a.id = g.agent_id and a.said_text is not null),
  anew = g.anew and g.anew_said is distinct from g.said_id,
  due_since = case when g.anew and g.anew_said is distinct from g.said_id then g.due_since end
where g.agent_id = @agent_id and g.said_id = @said_id;

-- name: DropAgentGoal :execrows
-- The message was a goal and is given up: a new one is due.
update agent_goal set due_at = @later::timestamptz, said_id = null
where agent_id = @agent_id and said_id = @said_id;

-- name: IsAgentGoal :one
select exists (select 1 from agent_goal where agent_id = @agent_id and said_id = @said_id);

-- name: ListActiveAgentGoals :many
select * from agent_goal where active is not null and said_id is null order by agent_id;

-- name: EndAgentGoal :execrows
-- The active goal is cleared, or cannot be. The next one is due as soon as an item can go on.
update agent_goal set active = null, due_at = null, due_since = null
where agent_id = @agent_id and active = sqlc.narg(active)::text and said_id is null;

-- name: ListItemsPausedByWaits :many
-- The items that the agent has an OPEN wait for on a release, on a branch's delivery or on an answer in a comment thread,
-- whether it holds the wait as an agent or, as a standing agent does, by its credential's subject. '' is a wait that names
-- no item. A wait on a delivery ends by itself when that fails, gets stuck or was never asked for, so an open one is under way.
select distinct coalesce(work_qualified_id, '')::text from agent_wait
where state = 'OPEN'
  and event_name in ('BranchDeliveryChanged', 'ReleaseRequestStateChanged', 'ReleaseRequestStepChanged', 'ReleaseRequestPhaseEnded',
    'EntityCommented')
  and (agent_id = @agent_id::uuid or project_agent_subject = sqlc.narg(subject)::text);
