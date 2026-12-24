-- The readable ids stored beside the UUIDs of work items and projects (qits-4935): what the
-- background pass fills (internal/readableids). A row somebody holds is left for the next pass.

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

-- name: ListWaitProjectsWithoutSlug :many
-- The projects whose slug a wait of their desk or project agent lacks.
select distinct coalesce(desk_project_id, project_agent_project_id)::uuid as project_id from agent_wait
where agent_id is null and project_slug is null and project_unknown_at is null
order by 1;

-- name: FillWaitProjectSlug :execrows
-- At most max_rows of the project's waits, the OPEN ones first.
with picked as (
  select w.id from agent_wait w
  where coalesce(w.desk_project_id, w.project_agent_project_id) = @project_id::uuid and w.project_slug is null
  order by (w.state = 'OPEN') desc, w.created_at desc
  limit @max_rows
  for update skip locked
)
update agent_wait set project_slug = @slug::text from picked where agent_wait.id = picked.id;

-- name: MarkWaitProjectUnknown :execrows
-- qits-projects lists no such project: at most max_rows of its waits are not asked for again.
with picked as (
  select w.id from agent_wait w
  where coalesce(w.desk_project_id, w.project_agent_project_id) = @project_id::uuid
    and w.project_slug is null and w.project_unknown_at is null
  order by (w.state = 'OPEN') desc, w.created_at desc
  limit @max_rows
  for update skip locked
)
update agent_wait set project_unknown_at = @at::timestamptz from picked where agent_wait.id = picked.id;

-- name: AreReadableIDsMissing :one
-- Whether an agent of a work item, or a claim, of any state is not findable by the item's qualified id
-- alone: then the item's UUID is asked for. One qits-projects does not know has no qualified id to be named by.
select (exists (
    select 1 from agent_worktree where kind = 'WORK' and work_qualified_id is null and readable_id_unknown_at is null
  ) or exists (
    select 1 from standing_agent_claim where qualified_id = entity_id or qualified_id !~ '-[1-9][0-9]*$'
  ))::boolean as missing;

-- name: ListMissingReadableKeys :many
-- The unique indexes of V0018 and V0019 that were left out because rows violated them.
select k.name::text from unnest(array['uq_agent_worktree_active_work_qualified', 'uq_agent_worktree_active_slug_name',
  'uq_standing_agent_claim_open_qualified']) as k(name)
where to_regclass(k.name) is null
order by 1;

-- name: CountWithoutReadableID :many
-- The rows of living things that lack a readable id, by what they name: agents that are not REMOVED,
-- their open claims, and OPEN waits. unknown are those qits-projects does not know. A claim always has
-- a text in qualified_id; a UUID in it, or no number at its end, is none.
select 'agent_item'::text as what, count(*) as missing, count(readable_id_unknown_at) as unknown from agent_worktree
where kind = 'WORK' and state <> 'REMOVED' and work_qualified_id is null
union all
select 'refinement_item', count(*), count(readable_id_unknown_at) from agent_worktree
where token_entity is not null and state <> 'REMOVED' and token_entity_qualified_id is null
union all
select 'agent_project', count(*), 0 from agent_worktree
where kind <> 'WORK' and state <> 'REMOVED' and coalesce(project_slug, '') = ''
union all
select 'claim_item', count(*), 0 from standing_agent_claim c join agent_worktree a on a.id = c.agent_id
where c.released_at is null and a.state <> 'REMOVED'
  and (c.qualified_id !~ '-[1-9][0-9]*$' or c.qualified_id ~* '^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$')
union all
select 'wait_project', count(*), count(project_unknown_at) from agent_wait
where state = 'OPEN' and agent_id is null and project_slug is null
union all
select 'wait_subject', count(*), 0 from agent_wait
where state = 'OPEN' and subject_kind in ('WORK_ITEM', 'COMMENTS') and subject_qualified_id is null;
