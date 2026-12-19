-- No YIELDED run state (qits-4237).
--
-- A yield kept the agent's workspace lease, so it freed nothing since workspaces became leases.
-- The yield and its run state are gone; an agent whose workspace stopped stays RUNNING there,
-- lease-less, until a turn restarts that workspace.
--
-- run_state: QUEUED -> RUNNING, and STOPPED by a person, the desk or the removal
--
-- A YIELDED row always has a workspace (ck_agent_worktree_placed), so RUNNING is valid for it;
-- a REMOVED one holds no harness and becomes STOPPED.

update agent_worktree
   set run_state = case when state = 'REMOVED' then 'STOPPED' else 'RUNNING' end
 where run_state = 'YIELDED';

alter table agent_worktree drop constraint ck_agent_worktree_run_state;

alter table agent_worktree
  add constraint ck_agent_worktree_run_state check (run_state in ('QUEUED','RUNNING','STOPPED'));
