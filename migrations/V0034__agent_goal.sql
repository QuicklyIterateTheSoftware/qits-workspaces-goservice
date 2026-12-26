-- The goal that names an agent's items that wait for their next phase (qits-5415). due_at is set when one
-- of its items moved, and cleared once that was looked at. told holds, by qualified id, the state the agent
-- was told of last. said_id is the message (agent_worktree.said_id) that is a goal, and said_told what told
-- becomes once the agent has taken it.
set local lock_timeout = '3s';

create table agent_goal (
  agent_id  uuid primary key references agent_worktree (id) on delete cascade,
  due_at    timestamptz,
  told      text not null default '{}',
  said_id   uuid,
  said_told text
);

create index ix_agent_goal_due on agent_goal (due_at) where due_at is not null;
