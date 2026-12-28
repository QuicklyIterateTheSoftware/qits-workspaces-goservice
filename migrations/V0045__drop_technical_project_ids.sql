-- The technical project ids go (qits-5404): project_slug names the project of an agent and of a wait. The
-- versions from 2026.1227.161351 on neither find nor answer anything by them, and look whether they are there
-- before they write them. There is no way back to an older one.
--
-- It alters both tables, so that either all of it is there or nothing. The service locks waits before agents and
-- agents before waits (V0016), so this takes both locks at the beginning, and lets the first go when it does not
-- get the second at once: each wait is far below deadlock_timeout (1s), and no transaction of the service is ended
-- for a deadlock. When it never gets them the start fails and is tried again.
set local lock_timeout = '300ms';

do $$
declare
  agents bigint;
  waits  bigint;
  names  regclass := to_regclass('uq_agent_worktree_active_slug_name');
begin
  for attempt in 1..10 loop
    begin
      lock table agent_worktree in access exclusive mode;
      lock table agent_wait in access exclusive mode;
      exit;
    exception when lock_not_available then
      if attempt = 10 then
        raise;
      end if;
    end;
    perform pg_sleep(0.1);
  end loop;

  -- Counted under the locks: no such row can come after it. The index was left out where two rows had one name (V0018).
  select count(*) into agents from agent_worktree
  where state = 'ACTIVE' and kind not in ('WORK', 'WORKER') and coalesce(project_slug, '') = '';
  select count(*) into waits from agent_wait
  where state = 'OPEN' and agent_id is null and coalesce(project_slug, '') = '';
  if agents > 0 or waits > 0 or names is null then
    raise exception 'the technical project ids are still needed: % ACTIVE agents and % OPEN waits have no project_slug, and the unique index on the slug is %',
      agents, waits, case when names is null then 'missing' else 'there' end;
  end if;
end $$;

-- A dropped column takes the checks and indexes that name it along, without a word. The checks are written anew.
-- The indexes have theirs on the slug already: uq_agent_worktree_active_name has uq_agent_worktree_active_slug_name
-- (V0018), and ix_agent_wait_desk has ix_agent_wait_project (V0020).
--
-- An ended row may be without a slug: qits-projects did not know its project any more. It stays as it is. The UUID
-- in the slug's place would be answered as the slug of that project (FindProjectSlug).
alter table agent_worktree
  drop constraint ck_agent_worktree_work_fields,
  drop column project_id,
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING'
    or (kind = 'WORK' and (work_id is not null or work_qualified_id is not null) and wrapper_branch is not null)
    or (kind = 'ADHOC' and work_id is null and wrapper_branch is not null
        and (project_slug is not null or state <> 'ACTIVE') and agent_name is not null)
    or (kind = 'PROJECT' and work_id is null and wrapper_branch is null
        and (project_slug is not null or state <> 'ACTIVE') and agent_name is not null
        and surface is not null
        and token_kind in ('desk-delivery', 'desk-session', 'named-agent', 'refinement')
        and (token_kind <> 'refinement' or token_context is not null)
        and (token_kind = 'refinement') = (token_entity is not null or token_entity_qualified_id is not null))
    or (kind = 'WORKER' and work_id is null and work_qualified_id is null and wrapper_branch is null
        and project_slug is null and agent_name is not null)
  );

alter table agent_wait
  drop constraint ck_agent_wait_holder,
  drop constraint ck_agent_wait_project_agent,
  drop column desk_project_id,
  drop column project_agent_project_id,
  add constraint ck_agent_wait_holder check (
    (case when agent_id is not null then 1 else 0 end)
    + (case when project_agent_subject is not null then 1 else 0 end)
    + (case when agent_id is null and project_agent_subject is null
              and (project_slug is not null or state <> 'OPEN') then 1 else 0 end) = 1),
  add constraint ck_agent_wait_project_agent check (
    project_agent_subject is null
    or ((project_slug is not null or state <> 'OPEN') and work_qualified_id is not null));
