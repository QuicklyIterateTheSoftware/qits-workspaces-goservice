-- The readable ids stored beside the UUIDs of work items and projects (qits-4935): what the
-- background pass fills (internal/readableids), and the names of repositories. A row somebody holds is left for the next pass.

-- name: TryLockReadableIDs :one
-- Whether this transaction is the one that fills now, over every process on this schema.
select pg_try_advisory_xact_lock(hashtextextended('readable-ids:' || current_schema(), 0));

-- name: ListItemsWithoutReadableID :many
-- The work items whose qualified id a row lacks, those of live agents first, then the newest. A removed
-- refinement session's is left out: nobody asks for it.
select m.item::text as item from (
  select work_id as item, state, created_at from agent_worktree
  where kind = 'WORK' and work_id <> '' and work_qualified_id is null and readable_id_unknown_at is null
  union all
  select token_entity, state, created_at from agent_worktree
  where state <> 'REMOVED' and token_entity <> '' and token_entity_qualified_id is null and readable_id_unknown_at is null
) m
where not m.item = any(@skip::text[])
group by m.item
order by bool_or(m.state = 'ACTIVE') desc, bool_or(m.state <> 'REMOVED') desc, max(m.created_at) desc, m.item
limit @max_items;

-- name: FillWorkQualifiedID :execrows
update agent_worktree set work_qualified_id = @qualified_id::text
where id in (
  select a.id from agent_worktree a
  where a.kind = 'WORK' and a.work_id = @item::text and a.work_qualified_id is null
  for update skip locked);

-- name: FillTokenEntityQualifiedID :execrows
update agent_worktree set token_entity_qualified_id = @qualified_id::text
where id in (
  select a.id from agent_worktree a
  where a.token_entity = @item::text and a.token_entity_qualified_id is null
  for update skip locked);

-- name: MarkItemUnknown :execrows
-- qits-projects does not know the item: its rows are not asked for again.
update agent_worktree set readable_id_unknown_at = @at::timestamptz
where id in (
  select a.id from agent_worktree a
  where a.readable_id_unknown_at is null
    and ((a.kind = 'WORK' and a.work_id = @item::text and a.work_qualified_id is null)
      or (a.token_entity = @item::text and a.token_entity_qualified_id is null))
  for update skip locked);

-- name: FillWaitProjectSlug :execrows
-- The waits are those of Queries.WaitsWithoutSlug.
update agent_wait set project_slug = @slug::text
where id in (select w.id from agent_wait w where w.id = any(@ids::uuid[]) and w.project_slug is null for update skip locked);

-- name: MarkWaitProjectUnknown :execrows
-- qits-projects lists no such project: its waits are not asked for again.
update agent_wait set project_unknown_at = @at::timestamptz
where id in (select w.id from agent_wait w
  where w.id = any(@ids::uuid[]) and w.project_slug is null and w.project_unknown_at is null for update skip locked);

-- name: ListRepositoriesToName :many
-- The repositories whose name a row lacks, those of living rows first, then those whose name was asked
-- for before asked_before: a name can change, and an event can be missed.
select m.repository_id::text as repository_id from (
  select repository_id, repository_named_at, status = 'ACTIVE' as living from workspace
  union all
  select repository_id, repository_named_at, state <> 'REMOVED' from agent_worktree
  union all
  select repository_id, repository_named_at, false from agent_branch
) m
where m.repository_id <> '' and (m.repository_named_at is null or m.repository_named_at < @asked_before::timestamptz)
  and not m.repository_id = any(@skip::text[])
group by m.repository_id
order by bool_or(m.repository_named_at is null) desc, bool_or(m.living) desc, m.repository_id
limit @max_repositories;

-- name: NameWorkspaceRepository :execrows
-- What the githost said of the repository at the time: without a name it knows none, and one that was
-- known stays. A row that was told something later is left.
update workspace set repository_project = coalesce(sqlc.narg(project)::text, repository_project),
  repository_name = coalesce(sqlc.narg(name)::text, repository_name), repository_named_at = @at::timestamptz
where id in (
  select w.id from workspace w
  where w.repository_id = @repository_id::text and (w.repository_named_at is null or w.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: NameAgentRepository :execrows
update agent_worktree set repository_project = coalesce(sqlc.narg(project)::text, repository_project),
  repository_name = coalesce(sqlc.narg(name)::text, repository_name), repository_named_at = @at::timestamptz
where id in (
  select a.id from agent_worktree a
  where a.repository_id = @repository_id::text and (a.repository_named_at is null or a.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: NameBranchRepository :execrows
update agent_branch set repository_project = coalesce(sqlc.narg(project)::text, repository_project),
  repository_name = coalesce(sqlc.narg(name)::text, repository_name), repository_named_at = @at::timestamptz
where id in (
  select b.id from agent_branch b
  where b.repository_id = @repository_id::text and (b.repository_named_at is null or b.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: RenameWorkspaceRepository :execrows
-- A repository got another name: the rows that have no UUID and got their name before that follow.
update workspace set repository_name = @new_name::text, repository_named_at = @at::timestamptz
where id in (
  select w.id from workspace w
  where w.repository_id is null and w.repository_project = @project::text and w.repository_name = @old_name::text
    and (w.repository_named_at is null or w.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: RenameAgentRepository :execrows
update agent_worktree set repository_name = @new_name::text, repository_named_at = @at::timestamptz
where id in (
  select a.id from agent_worktree a
  where a.repository_id is null and a.repository_project = @project::text and a.repository_name = @old_name::text
    and (a.repository_named_at is null or a.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: RenameBranchRepository :execrows
update agent_branch set repository_name = @new_name::text, repository_named_at = @at::timestamptz
where id in (
  select b.id from agent_branch b
  where b.repository_id is null and b.repository_project = @project::text and b.repository_name = @old_name::text
    and (b.repository_named_at is null or b.repository_named_at < @at::timestamptz)
  for update skip locked);

-- name: DropBranchesUnderTakenName :execrows
-- The new name was another repository's, which is gone: its rows without a UUID make way where an agent
-- pushed the same branch to both.
delete from agent_branch o
where o.repository_id is null and o.repository_project = @project::text and o.repository_name = @new_name::text
  and (o.repository_named_at is null or o.repository_named_at < @at::timestamptz)
  and exists (
    select 1 from agent_branch b
    where b.agent_id = o.agent_id and b.branch = o.branch and b.repository_id is null
      and b.repository_project = @project::text and b.repository_name = @old_name::text
      and (b.repository_named_at is null or b.repository_named_at < @at::timestamptz));

-- name: CountRepositoryRowsBehind :one
-- The rows of a renamed repository that were busy: they still have what was said before the time.
select ((select count(*) from workspace w
    where (w.repository_id = @repository_id::text
           or (w.repository_id is null and w.repository_project = @project::text and w.repository_name = @old_name::text))
      and (w.repository_named_at is null or w.repository_named_at < @at::timestamptz))
  + (select count(*) from agent_worktree a
    where (a.repository_id = @repository_id::text
           or (a.repository_id is null and a.repository_project = @project::text and a.repository_name = @old_name::text))
      and (a.repository_named_at is null or a.repository_named_at < @at::timestamptz))
  + (select count(*) from agent_branch b
    where (b.repository_id = @repository_id::text
           or (b.repository_id is null and b.repository_project = @project::text and b.repository_name = @old_name::text))
      and (b.repository_named_at is null or b.repository_named_at < @at::timestamptz)))::bigint as rows_behind;

-- name: AreReadableIDsMissing :one
-- Whether an agent of a work item, a claim, or a refinement session is not findable by the item's qualified
-- id alone: then the item's UUID is asked for. One qits-projects does not know has no qualified id to be named by.
select (exists (
    select 1 from agent_worktree where kind = 'WORK' and work_qualified_id is null and readable_id_unknown_at is null
  ) or exists (
    select 1 from agent_worktree
    where state <> 'REMOVED' and token_entity <> '' and token_entity_qualified_id is null and readable_id_unknown_at is null
  ) or exists (
    select 1 from standing_agent_claim where qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$'
  ))::boolean as missing;

-- name: ListItemsNamedByUUIDAlone :many
-- What the rows of AreReadableIDsMissing name their items by. qits-projects is asked for the qualified id of each when
-- it does not say the UUID of the item that is looked for.
select work_id::text as item from agent_worktree
where kind = 'WORK' and work_id <> '' and work_qualified_id is null and readable_id_unknown_at is null
union
select token_entity::text from agent_worktree
where state <> 'REMOVED' and token_entity <> '' and token_entity_qualified_id is null and readable_id_unknown_at is null
union
select entity_id::text from standing_agent_claim
where entity_id <> '' and (qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$')
order by 1;

-- name: AreUUIDsMissing :one
-- Whether such a row has the qualified id alone, so that an item named by its UUID needs its qualified id to find it.
select (exists (
    select 1 from agent_worktree where kind = 'WORK' and work_qualified_id is not null
      and (work_id is null or work_id !~* '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$')
  ) or exists (
    select 1 from agent_worktree where state <> 'REMOVED' and token_entity is null and token_entity_qualified_id is not null
  ) or exists (
    select 1 from standing_agent_claim where entity_id is null
  ))::boolean as missing;

-- name: ListMissingReadableKeys :many
-- The unique indexes of V0018 and V0019 that were left out because rows violated them.
select k.name::text from unnest(array['uq_agent_worktree_active_work_qualified', 'uq_agent_worktree_active_slug_name',
  'uq_standing_agent_claim_open_qualified']) as k(name)
where to_regclass(k.name) is null
order by 1;

-- name: CountWithoutReadableID :many
-- The rows of living things that lack a readable id, by what they name: agents that are not REMOVED,
-- their open claims, OPEN waits, and ACTIVE workspaces. unknown are those qits-projects or the githost does not know. A claim always has
-- a text in qualified_id; a UUID in it, or no number at its end, is none.
select 'agent_item'::text as what, count(*) as missing, count(readable_id_unknown_at) as unknown from agent_worktree
where kind = 'WORK' and state <> 'REMOVED' and work_qualified_id is null
union all
select 'refinement_item', count(*), count(readable_id_unknown_at) from agent_worktree
where token_entity is not null and state <> 'REMOVED' and token_entity_qualified_id is null
union all
select 'agent_project', count(*), 0 from agent_worktree
where kind not in ('WORK', 'WORKER') and state <> 'REMOVED' and coalesce(project_slug, '') = ''
union all
select 'claim_item', count(*), 0 from standing_agent_claim c join agent_worktree a on a.id = c.agent_id
where c.released_at is null and a.state <> 'REMOVED'
  and (c.qualified_id !~ '-[1-9][0-9]*$' or c.qualified_id ~* '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$')
union all
select 'wait_project', count(*), count(project_unknown_at) from agent_wait
where state = 'OPEN' and agent_id is null and project_slug is null
union all
select 'wait_subject', count(*), 0 from agent_wait
where state = 'OPEN' and subject_kind in ('WORK_ITEM', 'COMMENTS') and subject_qualified_id is null
union all
select 'workspace_repository', count(*), count(repository_named_at) from workspace
where status = 'ACTIVE' and repository_name is null
union all
select 'agent_repository', count(*), count(repository_named_at) from agent_worktree
where state <> 'REMOVED' and repository_name is null
union all
select 'branch_repository', count(*), count(b.repository_named_at) from agent_branch b
join agent_worktree a on a.id = b.agent_id
where a.state <> 'REMOVED' and b.repository_name is null;

-- name: CountWithoutProjectSlug :one
-- What has to be 0, 0 and true before the technical project ids are dropped (qits-5404): the living agents
-- and the open waits that only such an id names the project of, and the unique index that takes their place.
-- An agent of an item and a worker have no project of their own.
select
  (select count(*) from agent_worktree where state = 'ACTIVE' and kind not in ('WORK', 'WORKER') and coalesce(project_slug, '') = '')::bigint as agents,
  (select count(*) from agent_wait where state = 'OPEN' and agent_id is null and coalesce(project_slug, '') = '')::bigint as waits,
  (to_regclass('uq_agent_worktree_active_slug_name') is not null)::boolean as unique_names;
