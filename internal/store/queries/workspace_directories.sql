-- The directories of the workspaces on the nodes (qits-5400, internal/lifecycle/directories.go).

-- name: OpenWorkspaceDirectory :exec
-- Written before the directory is filled, so that none is there that the table does not know.
insert into workspace_directory (id, workspace_id, node, directory, created_at)
values (@id, @workspace_id, @node, @directory, @created_at)
on conflict (workspace_id, node) where ended_at is null do nothing;

-- name: UseWorkspaceDirectory :execrows
-- A container got it: from now on it may hold work. Answers 0 when the node has none, or without filled when the one there was never used:
-- the container is then on another machine than the directory.
update workspace_directory set used_at = coalesce(used_at, @at::timestamptz)
where workspace_id = @workspace_id and node = @node and ended_at is null and (used_at is not null or @filled::boolean);

-- name: FindUsedWorkspaceDirectory :one
-- The directory a workspace's next container gets again.
select * from workspace_directory
where workspace_id = @workspace_id and used_at is not null and ended_at is null
order by used_at desc limit 1;

-- name: IsWorkspaceBeingFilled :one
-- A start of the workspace opened a directory, and no container has it yet.
select exists (select 1 from workspace_directory where workspace_id = @workspace_id and used_at is null and ended_at is null);

-- name: WasWorkspaceFilled :one
-- Whether the workspace has a directory, or had one within the week that it is kept.
select exists (select 1 from workspace_directory where workspace_id = @workspace_id);

-- name: EndWorkspaceDirectories :exec
-- Every directory of the workspace, by an explicit end. stamp is the time in the new name, which makes it one that was never there.
update workspace_directory set
  ended_at = @at::timestamptz,
  ended_directory = directory || '.ended-' || @stamp::text
where workspace_id = @workspace_id and ended_at is null;

-- name: EndWorkspaceDirectoriesToTell :exec
-- Every directory of a desk leaving a node in maintenance (qits-6005): a used one is told of before it is deleted.
update workspace_directory set
  ended_at = @at::timestamptz,
  ended_directory = directory || '.ended-' || @stamp::text,
  tell_before_delete = (used_at is not null)
where workspace_id = @workspace_id and ended_at is null;

-- name: ListWorkspaceDirectoriesToTell :many
-- Ended directories that must be told of before they may be deleted.
select * from workspace_directory
where ended_at is not null and tell_before_delete and told_at is null
order by ended_at, id;

-- name: ClaimWorkspaceDirectoryFiling :execrows
-- 1 for the one process that asks for the issue now: nobody has since the time before.
update workspace_directory set filing_at = @filing_at::timestamptz
where id = @id and ended_at is not null and tell_before_delete and told_at is null
  and (filing_at is null or filing_at <= @before::timestamptz);

-- name: MarkWorkspaceDirectoryTold :exec
update workspace_directory set told_at = @told_at::timestamptz, issue = @issue::text
where id = @id and told_at is null;

-- name: EndUnusedWorkspaceDirectories :exec
-- Those that were filled on a node that then did not take the container. One in use never ends this way.
update workspace_directory set
  ended_at = @at::timestamptz,
  ended_directory = directory || '.ended-' || @stamp::text
where workspace_id = @workspace_id and node <> @keep_node::text and used_at is null and ended_at is null;

-- name: EndAbandonedWorkspaceDirectories :exec
-- Those of workspaces that are over and name no container any more: filled, and never used.
update workspace_directory d set
  ended_at = @at::timestamptz,
  ended_directory = directory || '.ended-' || @stamp::text
where ended_at is null and not exists (
  select 1 from workspace w where w.id = d.workspace_id and (w.status = 'ACTIVE' or w.container_id is not null));

-- name: ListUnmovedWorkspaceDirectories :many
-- What has to be renamed on the node before the workspace's directory is filled anew.
select * from workspace_directory
where workspace_id = @workspace_id and node = @node and ended_at is not null and moved_at is null
order by ended_at;

-- name: ListWorkspaceDirectoriesToClean :many
-- What the sweep has to rename, or to delete because it ended before the given time (or, when tell_before_delete is set, was told of before it).
select * from workspace_directory
where ended_at is not null and (
  moved_at is null
  or (not tell_before_delete and ended_at <= @before::timestamptz)
  or (tell_before_delete and told_at is not null and told_at <= @before::timestamptz)
)
order by node, ended_at;

-- name: MoveWorkspaceDirectories :exec
update workspace_directory set moved_at = @at::timestamptz
where id = any(@ids::uuid[]) and ended_at is not null and moved_at is null;

-- name: DeleteWorkspaceDirectories :exec
-- Only an ended one, once its directory is gone.
delete from workspace_directory where id = any(@ids::uuid[]) and ended_at is not null;
