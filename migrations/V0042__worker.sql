-- A worker (qits-5421): an agent of the kind WORKER, bound to no project and no item. It takes the items
-- assigned to it, of any project, until it is ended. Its name is worker-<n>, from a sequence, so no two
-- workers ever have one name.
--
-- worker keeps the life of each: created, working_at (its harness ran), ending_at (somebody asked for its
-- end), ended_at (it is removed, and its workspace discarded). The row stays.
--
-- The version before makes no worker, and knows none: workers are off until
-- QITS_WORKSPACES_WORKERS_ENABLED is set.
set local lock_timeout = '3s';

alter table agent_worktree
  drop constraint ck_agent_worktree_kind,
  drop constraint ck_agent_worktree_work_fields;

alter table agent_worktree
  add constraint ck_agent_worktree_kind check (kind in ('WORK', 'STANDING', 'ADHOC', 'PROJECT', 'WORKER')),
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
    or (kind = 'WORKER' and work_id is null and work_qualified_id is null and wrapper_branch is null
        and project_id is null and project_slug is null and agent_name is not null)
  );

create sequence worker_number;

create table worker (
  agent_id      uuid        not null,
  -- Its workspace, from when that is made; another one when the first never came up or is gone.
  workspace_id  bigint,
  created_at    timestamptz not null,
  created_by    text        not null,
  -- What the caller names its request with: sent again, it is answered with this worker.
  request_key   text,
  working_at    timestamptz,
  ending_at     timestamptz,
  ending_by     text,
  ending_reason text,
  -- When it was last told something for its end, and the leftover work it was told of then.
  told_at       timestamptz,
  told_left     text,
  -- When its worktrees were last checked for the end, and why it has not ended yet.
  checked_at    timestamptz,
  held_because  text,
  -- What an end by force left behind.
  left_over     text,
  -- Its AgentRemoved, written with the removal, and when it was published: qits-projects takes the items back by it.
  removed_event text,
  announced_at  timestamptz,
  ended_at      timestamptz,
  constraint pk_worker primary key (agent_id),
  constraint fk_worker_agent foreign key (agent_id) references agent_worktree (id),
  constraint fk_worker_workspace foreign key (workspace_id) references workspace (id),
  constraint uq_worker_request_key unique (request_key),
  constraint ck_worker_ending check ((ending_at is null) = (ending_by is null)),
  constraint ck_worker_ended check (ended_at is null or ending_at is not null)
);

create index ix_worker_live on worker (created_at) where ended_at is null;
create index ix_worker_workspace on worker (workspace_id);
