-- Standing project agents (qits-4213): fold qits-agents-service into qits-workspaces-goservice.
--
-- A standing agent lives in its own dedicated slot (workspace.standing = true) and holds no
-- single work item or wrapper branch. Its assigned work items are tracked in standing_agent_claim
-- and drive its IDP project-agent token's dynamic git-refs.

alter table workspace
  add column standing boolean not null default false;

alter table agent_worktree
  add column kind text not null default 'WORK',
  add column project_id text,
  add column project_slug text,
  add column agent_name text,
  add column surface text,
  add column description text,
  alter column work_id drop not null,
  alter column wrapper_branch drop not null;

alter table agent_worktree
  add constraint ck_agent_worktree_kind check (kind in ('WORK', 'STANDING')),
  add constraint ck_agent_worktree_work_fields check (
    kind = 'STANDING' or (work_id is not null and wrapper_branch is not null)
  );

-- One ACTIVE standing agent per (project_id, agent_name).
create unique index uq_agent_worktree_active_standing
  on agent_worktree (project_id, agent_name)
  where state = 'ACTIVE' and kind = 'STANDING';

-- uq_agent_worktree_active_work (work_id) where state = 'ACTIVE' stays unchanged:
-- PostgreSQL ignores NULLs in unique indexes (distinct by default), so multiple
-- ACTIVE standing agents with work_id IS NULL coexist cleanly.

-- --- standing_agent_claim: work items claimed by a standing agent -----------------------------

create table standing_agent_claim (
  id           uuid        not null,
  agent_id     uuid        not null,
  entity_id    text        not null,
  qualified_id text        not null,
  archetype    text        not null,
  title        text        not null default '',
  claimed_by   text,
  claimed_at   timestamptz not null default now(),
  released_at  timestamptz,
  released_by  text,
  released_on  text,
  constraint pk_standing_agent_claim primary key (id),
  constraint fk_standing_agent_claim_agent foreign key (agent_id)
    references agent_worktree (id) on delete cascade
);

create unique index uq_standing_agent_claim_open
  on standing_agent_claim (agent_id, entity_id)
  where released_at is null;

create index ix_standing_agent_claim_entity_open
  on standing_agent_claim (entity_id)
  where released_at is null;

create index ix_standing_agent_claim_agent
  on standing_agent_claim (agent_id, claimed_at);

-- --- standing_agent_notice: event-turn deduplication per standing agent ------------------------

create table standing_agent_notice (
  agent_id        uuid        not null,
  source_event_id text        not null,
  noticed_at      timestamptz not null,
  constraint pk_standing_agent_notice primary key (agent_id, source_event_id),
  constraint fk_standing_agent_notice_agent foreign key (agent_id)
    references agent_worktree (id) on delete cascade
);
