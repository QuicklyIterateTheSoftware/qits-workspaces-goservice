-- A message counts as said only when the agent's session took it (qits-4749).
--
-- pending_text stays everything that is not known to be heard. said_text is the front of it that was
-- handed to the agent's daemon under said_id, and is cut off once the session took it. The columns are
-- written before the daemon is called, so a service that starts later asks with the same id.
alter table agent_worktree
  add column said_id uuid,
  add column said_text text,
  -- When it was last handed over; null while the daemon is known to have typed nothing.
  add column said_at timestamptz,
  add column said_first_at timestamptz,
  -- How often it was handed over, as far as this service knows; 0 while a start that carries it is unanswered.
  add column said_tries integer not null default 0;
