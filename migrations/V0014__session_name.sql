-- What an ad-hoc agent's Claude session is called for its assigned work (qits-5063). It is kept because
-- a session whose work is all done keeps the name it had. Null until the name was worked out once.
alter table agent_worktree
  add column session_name text;
