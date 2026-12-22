-- Ad-hoc workspaces and agents (qits-4755): a person runs the workspace container on their own
-- machine and leads the agents in it.
--
-- leader is the person's qits-idp subject, host the name of their machine as its claim said it.
-- daemon_api_token is the secret of this one workspace's daemon API: the service's own token never
-- reaches a person's machine.

alter table workspace
  add column adhoc boolean not null default false,
  add column leader text,
  add column host text,
  add column daemon_api_token text;

alter table workspace
  add constraint ck_workspace_adhoc check (
    (adhoc and leader is not null and leader <> '' and not standing)
    or (not adhoc and leader is null and host is null and daemon_api_token is null)
  );

-- An ad-hoc agent names its project and itself, as a standing agent does, and always has a branch.
-- work_id stays null: it holds no work item exclusively.
alter table agent_worktree
  drop constraint ck_agent_worktree_kind,
  drop constraint ck_agent_worktree_work_fields;

alter table agent_worktree
  add constraint ck_agent_worktree_kind check (kind in ('WORK', 'STANDING', 'ADHOC')),
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING'
    or (kind = 'WORK' and work_id is not null and wrapper_branch is not null)
    or (kind = 'ADHOC' and work_id is null and wrapper_branch is not null
        and project_id is not null and agent_name is not null)
  );

-- A name may be a work item's assignee, so one ACTIVE agent has it in a project, standing or ad-hoc.
drop index uq_agent_worktree_active_standing;
create unique index uq_agent_worktree_active_name
  on agent_worktree (lower(project_id), lower(agent_name))
  where state = 'ACTIVE' and kind in ('STANDING', 'ADHOC');
