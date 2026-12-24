-- An agent is told by its readable ids alone (qits-4935): its work item by work_qualified_id, its project
-- by project_slug, its repository by project and name (V0021 says how). The UUIDs may be missing; this
-- version still writes them, for the version before.
--
-- A token's context is the project of its agent when token_context is null; a refinement session's room
-- has no other id, so there it stays required.
--
-- Unique are the readable ids already (V0018). The indexes on the UUIDs stay for the version before, and
-- tell nothing of a row without them.
set local lock_timeout = '3s';

alter table agent_worktree
  alter column repository_id drop not null,
  add column repository_project text,
  add column repository_name text,
  add column repository_named_at timestamptz,
  drop constraint ck_agent_worktree_work_fields;

alter table agent_worktree
  add constraint ck_agent_worktree_repository check (
    repository_id is not null or (repository_project is not null and repository_name is not null)),
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING'
    or (kind = 'WORK' and (work_id is not null or work_qualified_id is not null) and wrapper_branch is not null)
    or (kind = 'ADHOC' and work_id is null and wrapper_branch is not null
        and (project_id is not null or project_slug is not null) and agent_name is not null)
    or (kind = 'PROJECT' and work_id is null and wrapper_branch is null
        and (project_id is not null or project_slug is not null) and agent_name is not null
        and surface is not null
        and token_kind in ('desk-delivery', 'desk-session', 'named-agent', 'refinement')
        and (token_kind <> 'refinement' or token_context is not null)
        and (token_kind = 'refinement') = (token_entity is not null or token_entity_qualified_id is not null))
  );
