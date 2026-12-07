-- The timeline of a workspace: WorkspaceEventRepository of the Java service.

-- name: InsertWorkspaceEvent :one
insert into workspace_event (workspace_id_fk, type, branch, parent, target, commit_hash, note, at,
                             causation_id)
values (@workspace_id, @type, @branch, @parent, @target, @commit_hash, @note, @at, @causation_id)
returning *;

-- name: ListWorkspaceEvents :many
-- A workspace's events, oldest first.
select * from workspace_event where workspace_id_fk = $1 order by at, id;
