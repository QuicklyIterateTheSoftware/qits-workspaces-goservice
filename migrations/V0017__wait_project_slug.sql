-- The slug of the project whose desk or project agent holds the wait, beside desk_project_id or
-- project_agent_project_id (qits-4935); null for an agent's wait. Written and not read yet, and safe for
-- the version before this one, as V0016 says. The wait's work item and subject have their qualified ids.
set local lock_timeout = '3s';

alter table agent_wait
  add column project_slug text,
  add column project_unknown_at timestamptz;
