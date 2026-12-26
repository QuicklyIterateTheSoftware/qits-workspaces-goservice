-- Where a workspace's container is placed (qits-5341), its home: a lease of qits-system ('lease'), or a
-- container that nodes-control places on a node ('nodes'). Not the column placement, which Java's
-- DIRECT/TARGET was and which V0002 dropped. Null is a row that has no placement yet, which its next
-- start chooses by placement_node below. Every row there is today holds its work volume on a runner, so it
-- stays on leases until a person gives that volume up (delete-container) or the row ends.
--
-- container_id is the id this service chose for its container at nodes-control, written before it is
-- requested, so a lost answer is asked again with the same id. node is the node's name as nodes-control
-- answered it, null until a request was taken; container_generation is the generation last seen.
-- container_gone_at is when the watch last found the container gone and started it again: a second gone
-- soon after fails the row.
--
-- The version before knows none of this and reads a 'nodes' row as one without a lease: roll back only
-- while no row is placed on nodes.
set local lock_timeout = '3s';

alter table workspace
  add column home text,
  add column container_id uuid,
  add column node text,
  add column container_generation bigint,
  add column container_gone_at timestamptz,
  add constraint ck_workspace_home check (home in ('lease', 'nodes'));

update workspace set home = 'lease';

create unique index uq_workspace_container on workspace (container_id) where container_id is not null;

-- The nodes a new placement goes to, in the order they are tried (qits-5341). Empty: every new
-- placement is a lease, as before. A single row '*' is every node nodes-control has. The desk changes it
-- through PUT /workspaces/api/placement-nodes, and each new placement reads it.
create table placement_node (
  name     text        not null,
  position integer     not null,
  added_at timestamptz not null,
  added_by text,
  constraint pk_placement_node primary key (name),
  constraint uq_placement_node_position unique (position),
  constraint ck_placement_node_name check (name <> '')
);
