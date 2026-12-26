-- The declared waits of an agent, the desk of a project or a project agent: AgentWaitRepository of the
-- Java service, and the row reads and writes its services make through Hibernate.
--
-- The project of a desk or a project agent is found by its slug, and a work item by its qualified id
-- (qits-4935), which every wait held for an item has. The UUIDs decide only for a wait whose slug is not
-- filled yet, and for a caller that knows the UUID alone. A wait of neither an agent nor a project agent is
-- a desk's.

-- name: InsertWait :one
insert into agent_wait (
  id, agent_id, desk_project_id, project_agent_subject, project_agent_project_id, work_id,
  work_qualified_id, label, selection, event_name, state, created_at, expires_at,
  expiry_is_ceiling, waiter_subject, subject_kind, subject_ref, subject_id, subject_qualified_id,
  target_states, subject_state, subject_state_at, subject_expected_by, causation_id, preset,
  project_slug
) values (
  @id, @agent_id, @desk_project_id, @project_agent_subject, @project_agent_project_id, @work_id,
  @work_qualified_id, @label, @selection, @event_name, 'OPEN', @created_at, @expires_at,
  @expiry_is_ceiling, @waiter_subject, @subject_kind, @subject_ref, @subject_id,
  @subject_qualified_id, @target_states, @subject_state, @subject_state_at, @subject_expected_by,
  @causation_id, @preset, @project_slug
)
returning *;

-- name: GetWait :one
select * from agent_wait where id = $1;

-- name: LockWait :one
-- GetWait, locked for the rest of the transaction.
select * from agent_wait where id = $1 for update;

-- name: UpdateWait :execrows
-- Writes every column that changes after the declaration, as a Hibernate flush of a loaded row
-- does. Read the row with LockWait first.
update agent_wait set
  state = @state,
  expires_at = @expires_at,
  expiry_is_ceiling = @expiry_is_ceiling,
  matched_event_id = @matched_event_id,
  closed_at = @closed_at,
  broken_reason = @broken_reason,
  closed_event_id = @closed_event_id,
  closed_turn = @closed_turn,
  announced_at = @announced_at,
  subject_kind = @subject_kind,
  subject_ref = @subject_ref,
  subject_id = @subject_id,
  subject_qualified_id = @subject_qualified_id,
  subject_project_slug = @subject_project_slug,
  target_states = @target_states,
  subject_state = @subject_state,
  subject_state_at = @subject_state_at,
  subject_expected_by = @subject_expected_by,
  subject_resolved_at = @subject_resolved_at,
  subject_error = @subject_error
where id = @id;

-- name: SetWaitSelection :exec
-- A renamed repository's new name in the wait's conditions (qits-4928). Read the row with LockWait or
-- LockOpenWaitsByEvent first.
update agent_wait set selection = @selection::text where id = @id;

-- name: ListWaitsOfAgent :many
-- An agent's waits, newest first; without by_work every item's and those of none, a null state every
-- state.
select * from agent_wait
where agent_id = @agent_id::uuid
  and (not @by_work::boolean
       or work_qualified_id = nullif(@qualified_id::text, '') or (@qualified_id::text = '' and work_id = sqlc.narg(work_id)::uuid))
  and (sqlc.narg(state)::text is null or state = sqlc.narg(state)::text)
order by created_at desc;

-- name: ListOpenWaitsOfAgents :many
-- The OPEN waits of these agents, oldest first.
select * from agent_wait
where agent_id = any(@agent_ids::uuid[]) and state = 'OPEN'
order by created_at;

-- name: CountOpenWaitsOfAgent :one
select count(*) from agent_wait where agent_id = @agent_id::uuid and state = 'OPEN';

-- name: ListWaitsOfDesk :many
-- A project desk's waits, newest first; a null state is every state.
select * from agent_wait
where agent_id is null and project_agent_subject is null
  and (project_slug = nullif(@project_slug::text, '')
       or (desk_project_id = @project_id::uuid and (@project_slug::text = '' or project_slug is null)))
  and (sqlc.narg(state)::text is null or state = sqlc.narg(state)::text)
order by created_at desc;

-- name: CountOpenWaitsOfDesk :one
select count(*) from agent_wait
where agent_id is null and project_agent_subject is null and state = 'OPEN'
  and (project_slug = nullif(@project_slug::text, '')
       or (desk_project_id = @project_id::uuid and (@project_slug::text = '' or project_slug is null)));

-- name: LockDesk :exec
-- Serialises one project desk's declarations until the transaction ends, so two cannot both pass
-- the cap. A desk has no row to lock: a transaction-scoped advisory lock keyed on the project.
-- The version before knows this lock alone, so it is taken first, and LockDeskBySlug after it.
select pg_advisory_xact_lock(hashtextextended('desk:' || cast(sqlc.arg(project_id) as uuid)::text, 0));

-- name: LockDeskBySlug :exec
-- LockDesk by the project's slug, which stays when the UUID goes. Always after LockDesk.
select pg_advisory_xact_lock(hashtextextended('desk-of:' || @project_slug::text, 0));

-- name: ListWaitsOfProjectAgent :many
-- A project agent's waits in its project, newest first; a null work item is every item, a null
-- state every state.
select * from agent_wait
where project_agent_subject = @subject::text
  and (project_slug = nullif(@project_slug::text, '')
       or (project_agent_project_id = @project_id::uuid and (@project_slug::text = '' or project_slug is null)))
  and (not @by_work::boolean
       or work_qualified_id = nullif(@qualified_id::text, '') or (@qualified_id::text = '' and work_id = sqlc.narg(work_id)::uuid))
  and (sqlc.narg(state)::text is null or state = sqlc.narg(state)::text)
order by created_at desc;

-- name: CountOpenWaitsOfProjectAgent :one
-- How many OPEN waits a project agent holds on one item: what its cap counts.
select count(*) from agent_wait
where project_agent_subject = @subject::text and state = 'OPEN'
  and (work_qualified_id = nullif(@qualified_id::text, '') or (@qualified_id::text = '' and work_id = sqlc.narg(work_id)::uuid));

-- name: ListOpenProjectAgentWaitsOnItem :many
-- Every project agent's OPEN waits on one item, oldest first.
select * from agent_wait
where project_agent_subject is not null and state = 'OPEN'
  and (work_qualified_id = nullif(@qualified_id::text, '') or (@qualified_id::text = '' and work_id = sqlc.narg(work_id)::uuid))
order by created_at;

-- name: AreWaitItemUUIDsMissing :one
-- Whether a wait has the qualified id of its item alone, so that an item named by its UUID needs its qualified id to find it.
select exists (select 1 from agent_wait where work_id is null and work_qualified_id is not null);

-- name: ListOpenWaitsNamingItems :many
-- By what the OPEN waits on an event name the work items they are on.
select selection, subject_id, subject_qualified_id from agent_wait
where state = 'OPEN' and event_name = @event_name::text and selection is not null;

-- name: LockProjectAgent :exec
-- LockDesk for one project agent on one item, and as there LockProjectAgentByItem comes after it.
select pg_advisory_xact_lock(
  hashtextextended('project-agent:' || cast(sqlc.arg(subject) as text) || ':'
    || cast(sqlc.arg(work_id) as uuid)::text, 0));

-- name: LockProjectAgentByItem :exec
select pg_advisory_xact_lock(
  hashtextextended('project-agent-on:' || @subject::text || ':' || @qualified_id::text, 0));

-- name: ListUnannouncedWaits :many
-- Closed waits whose announcement the bus never took, oldest close first: what the sweep
-- publishes again.
select * from agent_wait
where closed_event_id is not null and announced_at is null
order by closed_at;

-- name: ListOpenDueWaits :many
-- OPEN waits with a parsed subject (not OTHER, not a timer) due a lookup: never looked up, or last
-- looked up before the time. Longest unread first, at most the limit (qits-1961).
select * from agent_wait
where state = 'OPEN' and subject_kind is not null and subject_kind not in ('OTHER', 'TIMER')
  and (subject_resolved_at is null or subject_resolved_at < @resolved_before::timestamptz)
order by coalesce(subject_resolved_at, created_at), created_at
limit @max_rows;

-- name: IsWaitOwed :one
-- Whether the wait is still among ListUnannouncedWaits (qits-1867).
select exists (
  select 1 from agent_wait where id = $1 and closed_event_id is not null and announced_at is null
);

-- name: MarkWaitAnnounced :exec
-- The bus took the announcement. A second mark changes nothing.
update agent_wait set announced_at = @at::timestamptz where id = @id and announced_at is null;

-- name: LockOpenWaitsByEvent :many
-- The OPEN waits on one event name, oldest first, locked so two deliveries cannot both close one.
select * from agent_wait
where event_name = @event_name::text and state = 'OPEN'
order by created_at
for update;

-- name: OpenWaitEventNames :many
-- The event names some OPEN wait names: the listener's narrowing. A timer names none.
select distinct event_name::varchar from agent_wait
where state = 'OPEN' and event_name is not null
order by 1;

-- name: LockExpiredWaits :many
-- OPEN waits whose expiry passed, locked.
select * from agent_wait
where state = 'OPEN' and expires_at is not null and expires_at <= @now::timestamptz
order by expires_at
for update;

-- name: LockOpenWaitsOfInactiveAgents :many
-- OPEN waits of agents that are no longer ACTIVE, locked. A desk's or project agent's never is one.
select * from agent_wait
where state = 'OPEN' and agent_id is not null
  and agent_id in (select a.id from agent_worktree a where a.state <> 'ACTIVE')
order by created_at
for update;
