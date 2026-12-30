-- Which node has which name (qits-5997, internal/lifecycle/nodenames.go).

-- name: LockNodeNames :exec
select pg_advisory_xact_lock(hashtextextended('qits-workspaces node names', 0));

-- name: ListNodeNames :many
select * from node_name;

-- name: PutNodeName :exec
insert into node_name (id, name) values (@id, @name) on conflict (id) do update set name = excluded.name;

-- name: DeleteNodeName :exec
delete from node_name where name = @name;

-- name: RenameNodeOfWorkspaces :execrows
update workspace set node = @new_name::text where node = @old_name::text;

-- name: DropDoubleWorkspaceDirectories :exec
-- A start can have opened a directory under the new name already. It is the same directory on the disk, and one row of it is enough: the one
-- in use.
delete from workspace_directory d
where d.ended_at is null and d.used_at is null and d.node in (@old_name::text, @new_name::text) and exists (
  select 1 from workspace_directory o
  where o.workspace_id = d.workspace_id and o.ended_at is null and o.node in (@old_name::text, @new_name::text) and o.node <> d.node
    and (o.used_at is not null or d.node = @old_name::text));

-- name: RenameNodeOfWorkspaceDirectories :execrows
update workspace_directory set node = @new_name::text where node = @old_name::text;

-- name: DropDoublePlacementNode :execrows
delete from placement_node p
where p.name = @old_name::text and exists (select 1 from placement_node o where o.name = @new_name::text);

-- name: RenamePlacementNode :execrows
update placement_node set name = @new_name::text where name = @old_name::text;

-- name: MoveLostWorkspaceDirectories :many
-- A node was renamed before this service knew its id: the container's answer brought the new name to the workspace, and nothing to its
-- directory. The directory in use is always on the node of the workspace's container.
update workspace_directory d set node = w.node
from workspace w
where w.id = d.workspace_id and w.container_id is not null and d.used_at is not null and d.ended_at is null and w.node <> d.node
  and exists (select 1 from node_name n where n.name = w.node) and not exists (select 1 from node_name n where n.name = d.node)
  and not exists (select 1 from workspace_directory o where o.workspace_id = d.workspace_id and o.node = w.node and o.ended_at is null)
returning d.workspace_id, d.node;
