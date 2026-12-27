-- The technical project ids go (qits-5404): project_slug names the project of an agent and of a wait. The
-- version before this one neither finds nor answers anything by them, and looks whether they are there before it
-- writes them. There is no way back to an older one.
--
-- It refuses, and changes nothing, while a living agent or an open wait names its project by such an id alone, or
-- while the unique index on the slug, which takes the place of the one on the id, is missing.
set local lock_timeout = '3s';

do $$
declare
  agents bigint;
  waits  bigint;
begin
  select count(*) into agents from agent_worktree
  where state = 'ACTIVE' and kind not in ('WORK', 'WORKER') and coalesce(project_slug, '') = '';
  select count(*) into waits from agent_wait
  where state = 'OPEN' and agent_id is null and coalesce(project_slug, '') = '';
  if agents > 0 or waits > 0 then
    raise exception 'the technical project ids are still needed: % ACTIVE agents and % OPEN waits have no project_slug', agents, waits;
  end if;
  if to_regclass('uq_agent_worktree_active_slug_name') is null then
    raise exception 'the index uq_agent_worktree_active_slug_name is missing: nothing else keeps the agent names of a project apart';
  end if;
end $$;

-- Ended rows keep the only name of their project that they have.
update agent_worktree set project_slug = project_id
where kind not in ('WORK', 'WORKER') and coalesce(project_slug, '') = '' and project_id is not null;
update agent_wait set project_slug = coalesce(desk_project_id, project_agent_project_id)::text
where agent_id is null and coalesce(project_slug, '') = '';

-- Dropping a column drops the checks that name it, without a word, so they are written anew.
alter table agent_worktree
  drop constraint if exists ck_agent_worktree_work_fields,
  drop column project_id;
alter table agent_worktree
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING'
    or (kind = 'WORK' and (work_id is not null or work_qualified_id is not null) and wrapper_branch is not null)
    or (kind = 'ADHOC' and work_id is null and wrapper_branch is not null
        and project_slug is not null and agent_name is not null)
    or (kind = 'PROJECT' and work_id is null and wrapper_branch is null
        and project_slug is not null and agent_name is not null
        and surface is not null
        and token_kind in ('desk-delivery', 'desk-session', 'named-agent', 'refinement')
        and (token_kind <> 'refinement' or token_context is not null)
        and (token_kind = 'refinement') = (token_entity is not null or token_entity_qualified_id is not null))
    or (kind = 'WORKER' and work_id is null and work_qualified_id is null and wrapper_branch is null
        and project_slug is null and agent_name is not null)
  );

alter table agent_wait
  drop constraint if exists ck_agent_wait_holder,
  drop constraint if exists ck_agent_wait_project_agent,
  drop column desk_project_id,
  drop column project_agent_project_id;
alter table agent_wait
  add constraint ck_agent_wait_holder check (
    (case when agent_id is not null then 1 else 0 end)
    + (case when project_agent_subject is not null then 1 else 0 end)
    + (case when agent_id is null and project_agent_subject is null and project_slug is not null then 1 else 0 end) = 1),
  add constraint ck_agent_wait_project_agent check (
    project_agent_subject is null or (project_slug is not null and work_qualified_id is not null));
