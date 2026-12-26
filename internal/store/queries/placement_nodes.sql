-- The nodes a new workspace placement goes to, in the order they are tried (qits-5341). Empty: every
-- new placement is a lease of qits-system, as before. A single row '*' is every node.

-- name: ListPlacementNodes :many
select * from placement_node order by position;

-- name: DeletePlacementNodes :exec
-- The whole list goes before a new one is written, in the same transaction.
delete from placement_node;

-- name: InsertPlacementNode :exec
insert into placement_node (name, position, added_at, added_by)
values (@name::text, @position::integer, @added_at, sqlc.narg(added_by)::text);

-- name: LockNodePlacement :exec
-- Serialises the room check and the container request on one node, across processes (qits-5341): a
-- transaction-scoped advisory lock keyed on the node, released by the commit.
select pg_advisory_xact_lock(hashtextextended('qits-workspaces placement ' || @node::text, 0));
