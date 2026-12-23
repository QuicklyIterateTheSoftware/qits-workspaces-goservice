-- Project agents (qits-4851): a project's desk, its named agents and its refinement sessions.
-- They work on the project, not on a branch, and all of a project's share one workspace
-- (workspace.project_agents), which hosts nobody else.

alter table workspace
  add column project_agents boolean not null default false;

alter table workspace
  add constraint ck_workspace_project_agents check (not project_agents or (not standing and not adhoc));

create unique index uq_workspace_active_project_agents
  on workspace (repository_id)
  where status = 'ACTIVE' and project_agents;

-- What qits-idp mints the agent's token with: token_kind is the context kind, which gives its role
-- and its guide, token_context the context id, token_entity the work item a refinement session is of.
alter table agent_worktree
  add column token_kind text,
  add column token_context text,
  add column token_entity text;

alter table agent_worktree
  drop constraint ck_agent_worktree_kind,
  drop constraint ck_agent_worktree_work_fields;

alter table agent_worktree
  add constraint ck_agent_worktree_kind check (kind in ('WORK', 'STANDING', 'ADHOC', 'PROJECT')),
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING'
    or (kind = 'WORK' and work_id is not null and wrapper_branch is not null)
    or (kind = 'ADHOC' and work_id is null and wrapper_branch is not null
        and project_id is not null and agent_name is not null)
    or (kind = 'PROJECT' and work_id is null and wrapper_branch is null
        and project_id is not null and agent_name is not null
        and surface is not null and token_context is not null
        and token_kind in ('desk-delivery', 'desk-session', 'named-agent', 'refinement')
        and (token_kind = 'refinement') = (token_entity is not null))
  );

drop index uq_agent_worktree_active_name;
create unique index uq_agent_worktree_active_name
  on agent_worktree (lower(project_id), lower(agent_name))
  where state = 'ACTIVE' and kind in ('STANDING', 'ADHOC', 'PROJECT');
