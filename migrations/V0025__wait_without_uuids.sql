-- A wait names the project of its desk or project agent by the slug, and the work item it is held for by
-- the qualified id, without the UUIDs (qits-4935); this version still writes them. A wait without an
-- agent and without a project agent is a desk's.
set local lock_timeout = '3s';

alter table agent_wait
  drop constraint ck_agent_wait_holder,
  drop constraint ck_agent_wait_project_agent;

alter table agent_wait
  add constraint ck_agent_wait_holder check (
    (case when agent_id is not null then 1 else 0 end)
    + (case when project_agent_subject is not null then 1 else 0 end)
    + (case when desk_project_id is not null
              or (agent_id is null and project_agent_subject is null and project_slug is not null) then 1 else 0 end) = 1),
  add constraint ck_agent_wait_project_agent check (
    project_agent_subject is null
    or ((project_agent_project_id is not null or project_slug is not null) and work_qualified_id is not null));
