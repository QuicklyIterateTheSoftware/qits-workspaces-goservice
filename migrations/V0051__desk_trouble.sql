-- What keeps a project workspace, the desk's, from running (qits-5823). It replaces desk_memory_wait, which stays for the version before
-- until a later migration drops it: that one takes a start that waits without queued_at, or a failed one, for a wait that is over.
create table desk_trouble (
  id           bigint generated always as identity,
  workspace_id bigint      not null,
  -- MEMORY: no node has the memory for it. FAILED: its container, or its start, failed.
  kind         text        not null,
  since        timestamptz not null,
  -- When somebody was told of it, once.
  told_at      timestamptz,
  -- When qits-projects was asked last for the issue, perhaps without an answer.
  filing_at    timestamptz,
  -- Its qualified id.
  issue        text,
  -- When it was over. The row stays until its issue is resolved.
  over_at      timestamptz,
  constraint pk_desk_trouble primary key (id),
  constraint ck_desk_trouble_kind check (kind in ('MEMORY', 'FAILED')),
  constraint fk_desk_trouble_workspace foreign key (workspace_id) references workspace (id) on delete cascade
);
-- One at a time, also with two processes of this service. One that is over does not stand in the way of the next.
create unique index ux_desk_trouble_open on desk_trouble (workspace_id, kind) where over_at is null;
