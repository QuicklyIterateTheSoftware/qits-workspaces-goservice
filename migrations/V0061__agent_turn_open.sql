-- turn_open (qits-5925): the agent's harness was in a turn when it was last heard of. It outlives the harness, so that a start knows whether
-- the one before was stopped in the middle of a turn; waiting_since cannot tell, as the end of a harness is reported as a wait for input.
--
-- The version before leaves it as it is, false for a new row.
set local lock_timeout = '3s';

alter table agent_worktree add column turn_open boolean not null default false;
