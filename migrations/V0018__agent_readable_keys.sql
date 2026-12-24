-- The readable ids are what agents are found by from this version on (qits-4935), so they are unique as
-- the UUIDs are: one ACTIVE agent per work item, and one per name in a project. The indexes on the UUIDs
-- stay. Every version writes both ids, so both hold while two versions run and after a rollback.
--
-- A build holds writers up for the milliseconds a few hundred rows take, and readers not at all; past
-- the lock timeout the start fails and is tried again (V0016). Two rows that should be one do not fail
-- the start: the index is left out, the UUIDs' index holds as before, and the service logs what is
-- missing (internal/readableids).
set local lock_timeout = '3s';

do $$
begin
  create unique index uq_agent_worktree_active_work_qualified
    on agent_worktree (work_qualified_id)
    where state = 'ACTIVE';
exception when unique_violation then
  raise warning 'two ACTIVE agents have one work_qualified_id; uq_agent_worktree_active_work_qualified is left out';
end $$;

do $$
begin
  create unique index uq_agent_worktree_active_slug_name
    on agent_worktree (project_slug, lower(agent_name))
    where state = 'ACTIVE' and kind in ('STANDING', 'ADHOC', 'PROJECT') and project_slug <> '';
exception when unique_violation then
  raise warning 'two ACTIVE agents of a project have one name; uq_agent_worktree_active_slug_name is left out';
end $$;
