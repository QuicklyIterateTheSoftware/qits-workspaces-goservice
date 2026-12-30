-- The nodes of nodes-control by their id, which never changes, with the name that each had when this service last heard of it (qits-5997).
-- workspace, workspace_directory and placement_node name a node by that name. Once a node has another one, all three follow in one
-- transaction (internal/lifecycle/nodenames.go), so a directory and a place in the list stay those of their node.
--
-- It starts empty: no row says the id of its node, and nodes-control tells all of them within seconds. The version before ignores the table
-- and finds names in the three others as before. What it writes meanwhile is right too.
set local lock_timeout = '3s';

create table node_name (
  id   text not null primary key,
  name text not null unique
);
