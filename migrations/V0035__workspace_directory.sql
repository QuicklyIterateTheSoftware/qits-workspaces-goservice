-- The directories of the workspaces on the nodes (qits-5400): /srv/qits/workspaces/<workspace> on one
-- node, filled from the node's git mirror and mounted at /workspace (internal/lifecycle/directories.go).
-- nodes-control never deletes a directory, so this table says which ones there are and which have ended.
--
-- workspace_id names no row by a foreign key: a directory outlives its workspace. used_at is when a
-- container first got it: until then it holds nobody's work. ended_at is when a recreate, a
-- delete-container or the end of the workspace ended it. It is then renamed to ended_directory
-- (moved_at), and deleted a week after ended_at; the row goes with it.
--
-- The version before ignores the table.
set local lock_timeout = '3s';

create table workspace_directory (
  id              uuid        not null primary key,
  workspace_id    bigint      not null,
  node            text        not null,
  directory       text        not null,
  created_at      timestamptz not null,
  used_at         timestamptz,
  ended_at        timestamptz,
  ended_directory text,
  moved_at        timestamptz,
  constraint workspace_directory_ended check ((ended_at is null) = (ended_directory is null))
);

create unique index workspace_directory_live on workspace_directory (workspace_id, node) where ended_at is null;
