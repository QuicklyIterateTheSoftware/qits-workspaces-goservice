-- A project workspace, the desk's, whose start has waited for the memory of a node for more than 5 minutes (qits-5823): somebody
-- was told of it, once, also with two processes of this service or after a restart. The row goes when the wait is over.
create table desk_memory_wait (
  workspace_id bigint      not null,
  -- The workspace's queued_at: another one is another wait.
  since        timestamptz not null,
  told_at      timestamptz not null,
  -- When qits-projects was asked last for the issue, perhaps without an answer.
  filing_at    timestamptz,
  -- Its qualified id.
  issue        text,
  constraint pk_desk_memory_wait primary key (workspace_id),
  constraint fk_desk_memory_wait_workspace foreign key (workspace_id) references workspace (id) on delete cascade
);
