-- The workspace rows: WorkspaceRepository of the Java service, and the row reads and writes its
-- services make through Hibernate. A workspace is soft-deleted: a resolved row stays.
-- agents.sql says how a repository is found.

-- name: InsertSlot :one
-- WorkspaceService.createSlot: a new ACTIVE, STOPPED slot named after its own id (`ws-<id>`).
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, causation_id,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED',
       sqlc.narg(causation_id)::uuid,
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: InsertStandingSlot :one
-- A dedicated ACTIVE, STOPPED slot for a standing project agent (qits-4213).
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, standing, causation_id,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED', true,
       sqlc.narg(causation_id)::uuid,
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: InsertProjectSlot :one
-- The ACTIVE, STOPPED workspace a project's agents share (qits-4851); a repository has one.
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, project_agents, causation_id,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED', true,
       sqlc.narg(causation_id)::uuid,
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: FindProjectSlot :one
-- The ACTIVE workspace the project agents of a repository share.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and status = 'ACTIVE' and project_agents
order by id
limit 1;

-- name: InsertAdhocSlot :one
-- An ACTIVE, STOPPED workspace that runs on its leader's own machine (qits-4755).
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, adhoc, leader, causation_id, admin_agents,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED', true,
       sqlc.arg(leader)::text, sqlc.narg(causation_id)::uuid, sqlc.arg(admin_agents)::boolean,
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: InsertNodeAdhocSlot :one
-- An ACTIVE, STOPPED ad-hoc workspace placed on a cluster node via nodes-control (qits-6151).
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, adhoc, home, leader, causation_id, admin_agents,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED', true, 'nodes',
       sqlc.arg(leader)::text, sqlc.narg(causation_id)::uuid, false,
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: SetWorkspaceDaemonAPIToken :execrows
-- A start's fresh secret for an ad-hoc workspace's daemon API. The host is that of the lease to
-- come, so it is empty until somebody claims it.
update workspace set daemon_api_token = @token::text, host = null
where id = @id and adhoc and status = 'ACTIVE' and lease_id is null;

-- name: SetWorkspaceHost :execrows
-- The machine an ad-hoc workspace's lease runs on.
update workspace set host = @host::text
where id = @id and adhoc and host is distinct from @host::text;

-- name: GetWorkspace :one
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where id = $1;

-- name: LockWorkspace :one
-- GetWorkspace, locked for the rest of the transaction.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where id = $1 for update;

-- name: UpdateWorkspace :execrows
-- Writes every column that changes after the insert, as a Hibernate flush of a loaded row does.
-- Read the row with LockWorkspace first. Not agent_configuration_error: only RecordLease/RecordContainer writes it. Nor
-- daemon_connected_at: a row read before it was set would take it back (RecordDaemonConnected).
update workspace set
  status = @status,
  runtime_status = @runtime_status,
  runtime_error = @runtime_error,
  preamble = @preamble,
  result = @result,
  resolved_at = @resolved_at,
  commissioned_token_id = @commissioned_token_id,
  commissioned_token_subject = @commissioned_token_subject,
  commissioned_token = @commissioned_token,
  lease_id = @lease_id,
  oom_kills = @oom_kills,
  oom_scope = @oom_scope,
  queued_at = @queued_at,
  recreate_requested_at = @recreate_requested_at,
  recreate_requested_by = @recreate_requested_by,
  home = @home,
  container_id = @container_id,
  node = @node,
  container_generation = @container_generation,
  container_gone_at = @container_gone_at,
  container_oom_generation = @container_oom_generation,
  container_memory_mb = @container_memory_mb,
  container_memory_target_mb = @container_memory_target_mb,
  container_memory_waits = @container_memory_waits,
  last_oom_at = @last_oom_at,
  last_oom_memory_mb = @last_oom_memory_mb,
  removed_by_leader_at = @removed_by_leader_at
where id = @id;

-- name: ListWorkspacesByIDs :many
-- Every row among the ids, whatever its status.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where id = any(@ids::bigint[]) order by id;

-- name: FindActiveWorkspace :one
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where id = $1 and status = 'ACTIVE';

-- name: ListActiveWorkspacesByIDs :many
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where id = any(@ids::bigint[]) and status = 'ACTIVE' order by id;

-- name: ListActiveWorkspacesByRepository :many
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and status = 'ACTIVE'
order by id;

-- name: FindActiveWorkspaceByLabel :one
-- The ACTIVE row with this label in the repository. The label is not the identity: prefer the id.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and workspace_id = @workspace_id::text and status = 'ACTIVE'
order by id
limit 1;

-- name: ListActiveSlots :many
-- Every ACTIVE workspace: each is a slot.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where status = 'ACTIVE' order by id;

-- name: ListActiveWorkspacesOfProject :many
-- The ACTIVE workspaces of a project's repositories, by its slug; an empty one is every project (qits-5418).
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where status = 'ACTIVE' and (@project::text = '' or repository_project = @project::text)
order by id;

-- name: ListWorkspacesByRepository :many
-- Every row of a repository, ACTIVE and resolved, newest first: the history.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
order by id desc;

-- name: LiveWorkspaceTokenIDs :many
-- The token ids an ACTIVE row holds for a container, which the commission reconcile keeps: a row
-- with a lease, or one that reads neither STOPPED nor FAILED.
select commissioned_token_id::varchar from workspace
where status = 'ACTIVE' and commissioned_token_id is not null
  and (lease_id is not null or runtime_status not in ('STOPPED', 'FAILED'))
order by id;

-- name: FindWorkspaceByLease :one
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where lease_id = @lease_id::uuid order by id limit 1;

-- name: LockWorkspaceByLease :one
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where lease_id = @lease_id::uuid order by id limit 1 for update;

-- name: ListWorkspacesWithLease :many
-- Every row that names a lease, whatever its status: what the lease reconcile compares.
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where lease_id is not null order by id;

-- name: ListLeaselessLive :many
-- ACTIVE rows that read RUNNING or PROVISIONING and name no lease (qits-1592), nor a container on
-- nodes-control, which the container watch follows (qits-5341).
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where status = 'ACTIVE' and lease_id is null and container_id is null and runtime_status in ('RUNNING', 'PROVISIONING')
order by id;

-- name: StopLeaseless :execrows
-- A ListLeaselessLive row written STOPPED with a detail, on the same condition, so a start that
-- recorded a lease in between changes nothing. Answers 0 or 1.
update workspace set runtime_status = 'STOPPED', runtime_error = @detail, queued_at = null,
  recreate_requested_at = null, recreate_requested_by = null
where id = @id and status = 'ACTIVE' and lease_id is null and container_id is null
  and runtime_status in ('RUNNING', 'PROVISIONING');

-- name: RecordLease :execrows
-- An ad-hoc start's write once the lease was kept (qits-5350): the row names the lease and
-- waits QUEUED. Only on an ACTIVE ad-hoc row with no lease that still holds the token the lease
-- was asked with. Answers 0 or 1.
update workspace set
  lease_id = @lease_id::uuid,
  runtime_status = 'QUEUED',
  runtime_error = @detail,
  queued_at = @queued_at,
  oom_kills = null,
  oom_scope = null,
  agent_configuration_error = @agent_configuration_error,
  recreate_requested_at = null,
  recreate_requested_by = null,
  daemon_connected_at = null,
  home = 'lease'
where id = @id and status = 'ACTIVE' and adhoc and lease_id is null and container_id is null
  and runtime_status in ('STOPPED', 'FAILED', 'QUEUED', 'RUNNING', 'PROVISIONING')
  and commissioned_token_id = @token_id::varchar;

-- name: ListActiveAdhocWorkspaceIDs :many
select id from workspace where status = 'ACTIVE' and adhoc order by id;

-- name: ClaimContainerID :execrows
-- The id a start chose for the row's container at nodes-control (qits-5341), written before the request,
-- so a lost answer is asked again with the same id. Only on an ACTIVE row with no lease and no container
-- id yet. Answers 0 or 1.
update workspace set container_id = @container_id::uuid
where id = @id and status = 'ACTIVE' and lease_id is null and container_id is null;

-- name: RecordContainer :execrows
-- A start's write once nodes-control took the request of the row's container (qits-5341): the row is
-- placed on nodes, names the node and the generation, and is PROVISIONING until the container runs and
-- its daemon dials home. The OOM reading starts again, and so do RecordLease's other columns.
-- Only on an ACTIVE row with no lease, that names this container and still holds the token it
-- was requested with. Answers 0 or 1.
update workspace set
  home = 'nodes',
  node = @node::text,
  container_generation = @generation::bigint,
  container_gone_at = null,
  daemon_connected_at = null,
  runtime_status = 'PROVISIONING',
  runtime_error = null,
  queued_at = null,
  oom_kills = null,
  oom_scope = null,
  agent_configuration_error = @agent_configuration_error,
  recreate_requested_at = null,
  recreate_requested_by = null
where id = @id and status = 'ACTIVE' and lease_id is null and container_id = @container_id::uuid
  and runtime_status in ('STOPPED', 'FAILED', 'QUEUED', 'RUNNING', 'PROVISIONING')
  and commissioned_token_id = @token_id::varchar;

-- name: RecordDaemonConnected :execrows
-- The row's daemon connected to a process of this service (qits-5492): its start is not one whose daemon
-- is missing, whichever process waits for it. Answers 0 or 1.
update workspace set daemon_connected_at = now()
where id = @id and status = 'ACTIVE' and runtime_status = 'PROVISIONING';

-- name: ListWorkspacesWithContainer :many
-- Every row that names a container at nodes-control, whatever its status: what the container watch
-- compares (qits-5341).
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where container_id is not null order by id;

-- name: LockWorkspaceByContainer :one
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace where container_id = @container_id::uuid for update;

-- name: SetWorkspaceRuntimeError :execrows
-- Records a runtime note on an ACTIVE workspace that is not running (e.g., why a retired standing
-- workspace could not be discarded automatically; qits-5680). Answers 0 or 1.
update workspace set runtime_error = @runtime_error::text
where id = @id and status = 'ACTIVE' and runtime_status in ('STOPPED', 'FAILED');

-- name: ListWantedProjectWorkspaces :many
-- The project workspaces that go to a node and that somebody wants to run (qits-5823): they run, a start of them waits or is under
-- way, or they have an agent that is not stopped, which has them started again. After a start that failed, an agent that never ran
-- there is QUEUED without a workspace; it goes to the one of its repository, as FindProjectSlot finds it.
select w.id, w.workspace_id, w.repository_id, w.status, w.runtime_status, w.runtime_error, w.preamble, w.result,
  w.created_at, w.resolved_at, w.causation_id, w.commissioned_token_id, w.commissioned_token_subject,
  w.commissioned_token, w.lease_id, w.oom_kills, w.oom_scope, w.queued_at, w.standing, w.adhoc, w.leader, w.host,
  w.daemon_api_token, w.project_agents, w.admin_agents, w.repository_project, w.repository_name,
  w.repository_named_at, w.agent_configuration_error, w.recreate_requested_at, w.recreate_requested_by,
  w.home, w.container_id, w.node, w.container_generation, w.container_gone_at, w.container_oom_generation,
  w.daemon_connected_at, w.removed_by_leader_at, w.container_memory_mb, w.container_memory_target_mb,
  w.container_memory_waits, w.last_oom_at, w.last_oom_memory_mb, w.standby
from workspace w
where w.status = 'ACTIVE' and w.project_agents and not w.adhoc and w.lease_id is null
  and (w.runtime_status in ('QUEUED', 'PROVISIONING', 'RUNNING') or w.queued_at is not null or w.commissioned_token_id is not null
    or exists (select 1 from agent_worktree a where a.workspace_id = w.id and a.state = 'ACTIVE' and a.run_state <> 'STOPPED')
    or exists (select 1 from agent_worktree a where a.workspace_id is null and a.kind = 'PROJECT' and a.state = 'ACTIVE' and a.run_state = 'QUEUED'
      and (a.repository_id = w.repository_id or (a.repository_project = w.repository_project and a.repository_name = w.repository_name
        and (a.repository_id is null or w.repository_id is null)))))
order by w.id;

-- name: InsertStandbySlot :one
-- A warm standby ACTIVE, STOPPED empty workspace placed on a cluster node (qits-6193).
-- uq_workspace_active_standby enforces at most one ACTIVE standby workspace cluster-wide.
with next as (select nextval(pg_get_serial_sequence('workspace', 'id')) as id)
insert into workspace (id, workspace_id, repository_id, status, runtime_status, standby, home,
  repository_project, repository_name, repository_named_at)
select next.id, 'ws-' || next.id, nullif(sqlc.arg(repository_id)::text, ''), 'ACTIVE', 'STOPPED', true, 'nodes',
       sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
       case when sqlc.narg(repository_name)::text is not null then now() end
from next
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: FindActiveStandbyWorkspace :one
-- The single ACTIVE warm standby workspace (qits-6193).
select id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby
from workspace
where status = 'ACTIVE' and standby
order by id
limit 1;

-- name: PromoteStandbyToAdhoc :one
-- Atomically promotes a warm standby workspace to a node-hosted ad-hoc workspace (qits-6193).
-- Refreshes created_at so another instance's sweepAdhoc respects orphanSlotGrace while the first
-- ad-hoc agent row is inserted immediately afterwards.
update workspace set
  standby = false,
  adhoc = true,
  leader = @leader::text,
  home = 'nodes',
  container_memory_mb = @memory_mb::int,
  container_memory_target_mb = @target_mb::int,
  created_at = now()
where id = @id and status = 'ACTIVE' and standby
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;

-- name: PromoteStandbyToStanding :one
-- Atomically promotes a warm standby workspace to a standing/worker workspace (qits-6193).
update workspace set
  standby = false,
  standing = true,
  home = 'nodes',
  container_memory_mb = @memory_mb::int,
  container_memory_target_mb = @target_mb::int
where id = @id and status = 'ACTIVE' and standby
returning id, workspace_id, repository_id, status, runtime_status, runtime_error, preamble, result,
  created_at, resolved_at, causation_id, commissioned_token_id, commissioned_token_subject,
  commissioned_token, lease_id, oom_kills, oom_scope, queued_at, standing, adhoc, leader, host,
  daemon_api_token, project_agents, admin_agents, repository_project, repository_name,
  repository_named_at, agent_configuration_error, recreate_requested_at, recreate_requested_by,
  home, container_id, node, container_generation, container_gone_at, container_oom_generation,
  daemon_connected_at, removed_by_leader_at, container_memory_mb, container_memory_target_mb,
  container_memory_waits, last_oom_at, last_oom_memory_mb, standby;
