-- The first goal of a harness that was launched anew also names the items whose phase was running (qits-5509).
-- anew holds from the launch until the harness has heard of all of them. anew_said is the message
-- (agent_goal.said_id) that names them all, so that taking it ends anew; a goal that was on its way at the
-- launch does not. due_since is since when a goal is due, where due_at moves with each event.
--
-- The version before does not know the columns and leaves them alone: anew then stays for the next goal of this
-- version, and due_since counts only while due_at is set.
set local lock_timeout = '3s';

alter table agent_goal add column anew boolean not null default false, add column anew_said uuid,
  add column due_since timestamptz;
