-- The agent rows: AgentWorktreeRepository of the Java service, and the row reads and writes its
-- services make through Hibernate. "Live" means not REMOVED: ACTIVE or OBSOLETE.
--
-- A work item is found by its qualified id (workids.Ref, qits-4935). work_id, its UUID, decides only for a
-- row whose qualified id is not filled yet, so that such a row is never "no agent", and for a caller that
-- knows the UUID alone.
--
-- A repository is found by its UUID, as its name can change; by its project and name a row without the UUID,
-- and every row for a caller that knows the name alone (store.Repository).

-- name: InsertAgent :one
-- AgentService.create: a new ACTIVE, QUEUED agent. uq_agent_worktree_active_work refuses a second
-- ACTIVE agent of the work item (23505).
insert into agent_worktree (
  id, repository_id, work_id, entity_id, ticket_id, epic_id, wrapper_branch, harness,
  pending_text, git_refs, entity_title, entity_status, entity_blocked, block_source, block_author,
  blocked_at, created_at, queued_at, causation_id, work_qualified_id,
  repository_project, repository_name, repository_named_at
) values (
  @id, nullif(@repository_id::text, ''), @work_id, @entity_id, @ticket_id, @epic_id, @wrapper_branch, @harness,
  @pending_text, @git_refs, @entity_title, @entity_status, @entity_blocked, @block_source,
  @block_author, @blocked_at, @created_at, @queued_at, @causation_id, @work_qualified_id,
  sqlc.narg(repository_project)::text, sqlc.narg(repository_name)::text,
  case when sqlc.narg(repository_name)::text is not null then now() end
)
returning *;

-- name: GetAgent :one
select * from agent_worktree where id = $1;

-- name: LockAgent :one
-- GetAgent, locked for the rest of the transaction.
select * from agent_worktree where id = $1 for update;

-- name: UpdateAgent :execrows
-- Writes every column but the id, created_at, causation_id and admin_agent, as a Hibernate flush of a loaded row
-- does. Read the row with LockAgent first. The readable ids of V0016 and the repository are left alone too, and so is
-- the end of a session (V0044), which AskEndSession and EndSession write, and the number (V0049) and the asked removal
-- (V0056) of an ad-hoc agent, whether a turn is open (V0061), which SetAgentTurnOpen writes, and
-- whether the harness is pinned against automatic weekly-quota transitions (V0070), which SetAgentHarnessPinned writes.
-- A noted token renewal (V0054) is over with every change of the token, and else left alone.
update agent_worktree set
  workspace_id = @workspace_id,
  work_id = @work_id,
  entity_id = @entity_id,
  ticket_id = @ticket_id,
  epic_id = @epic_id,
  wrapper_branch = @wrapper_branch,
  harness = @harness,
  state = @state,
  run_state = @run_state,
  session_id = @session_id,
  command_id = @command_id,
  entity_title = @entity_title,
  entity_status = @entity_status,
  entity_blocked = @entity_blocked,
  block_source = @block_source,
  block_author = @block_author,
  pending_text = @pending_text,
  pending_compact = @pending_compact,
  said_id = @said_id,
  said_text = @said_text,
  said_at = @said_at,
  said_first_at = @said_first_at,
  said_tries = @said_tries,
  said_held_reason = @said_held_reason,
  commissioned_token_id = @commissioned_token_id,
  commissioned_token_subject = @commissioned_token_subject,
  commissioned_token = sqlc.narg(commissioned_token)::text,
  token_renewal_requested_at = case when commissioned_token is distinct from sqlc.narg(commissioned_token)::text then null else token_renewal_requested_at end,
  token_renewal_requested_by = case when commissioned_token is distinct from sqlc.narg(commissioned_token)::text then null else token_renewal_requested_by end,
  token_renewal_failures = case when commissioned_token is distinct from sqlc.narg(commissioned_token)::text then 0 else token_renewal_failures end,
  token_renewal_failed_at = case when commissioned_token is distinct from sqlc.narg(commissioned_token)::text then null else token_renewal_failed_at end,
  token_renewal_error = case when commissioned_token is distinct from sqlc.narg(commissioned_token)::text then null else token_renewal_error end,
  git_refs = @git_refs,
  waiting_since = @waiting_since,
  last_activity_at = @last_activity_at,
  cleanup_prompted_at = @cleanup_prompted_at,
  obsolete_at = @obsolete_at,
  branch_consumed_at = @branch_consumed_at,
  consumed_version = @consumed_version,
  consumed_commit = @consumed_commit,
  start_refusal = @start_refusal,
  start_refused_at = @start_refused_at,
  started_workspace_id = @started_workspace_id,
  nudged_at = @nudged_at,
  nudge_count = @nudge_count,
  blocked_at = @blocked_at,
  desk_asked_at = @desk_asked_at,
  attention_code = @attention_code,
  attention_reason = @attention_reason,
  attention_since = @attention_since,
  attention_wait_id = @attention_wait_id,
  placed_at = @placed_at,
  started_at = @started_at,
  queued_at = @queued_at,
  provision_failures = @provision_failures,
  provision_failure_cause = @provision_failure_cause,
  provision_failure_slots = @provision_failure_slots,
  removed_at = @removed_at,
  surface = @surface,
  description = @description
where id = @id;

-- name: SetAgentTurnOpen :exec
-- Whether the agent's harness is in a turn (V0061). The one writer of turn_open.
update agent_worktree set turn_open = @turn_open::boolean where id = @id and turn_open <> @turn_open::boolean;

-- name: SetAgentHarnessPinned :one
-- Whether the agent's harness is pinned against automatic weekly-quota transitions (V0070).
-- The one writer of harness_pinned.
update agent_worktree set harness_pinned = @harness_pinned::boolean where id = @id returning *;

-- name: FindActiveAgentByWork :one
-- The ACTIVE agent of a work item (at most one).
select * from agent_worktree
where (work_qualified_id = nullif(@qualified_id::text, '')
       or (work_id = @work_id::text and (@qualified_id::text = '' or work_qualified_id is null)))
  and state = 'ACTIVE'
limit 1;

-- name: ListLiveAgentsByWork :many
-- Every live agent of a work item: the ACTIVE one first, then the OBSOLETE ones newest first. The
-- first row is Java's findLiveByWorkId.
select * from agent_worktree
where (work_qualified_id = nullif(@qualified_id::text, '')
       or (work_id = @work_id::text and (@qualified_id::text = '' or work_qualified_id is null)))
  and state in ('ACTIVE', 'OBSOLETE')
order by (state = 'ACTIVE') desc, created_at desc;

-- name: ListRemovedAgentsByWork :many
-- Every REMOVED agent of a work item, newest first (qits-1779).
select * from agent_worktree
where (work_qualified_id = nullif(@qualified_id::text, '')
       or (work_id = @work_id::text and (@qualified_id::text = '' or work_qualified_id is null)))
  and state = 'REMOVED'
order by created_at desc;

-- name: ListAgentsByWorks :many
-- Every agent of these work items, whatever its state, newest first. work_ids are the UUIDs of items
-- whose qualified id is among qualified_ids, bare_work_ids those of items named by nothing else.
select * from agent_worktree
where work_qualified_id = any(@qualified_ids::text[])
   or (work_id = any(@work_ids::text[]) and work_qualified_id is null)
   or work_id = any(@bare_work_ids::text[])
order by created_at desc;

-- name: FindWorkIDByQualifiedID :one
-- The UUID of the item with this qualified id, as qits-projects said it for an agent's row.
select work_id::text from agent_worktree
where kind = 'WORK' and work_qualified_id = @qualified_id::text and work_id is not null
limit 1;

-- name: ListAgentsByWorkspace :many
select * from agent_worktree where workspace_id = @workspace_id::bigint order by created_at;

-- name: ListLiveAgentsByWorkspace :many
select * from agent_worktree
where workspace_id = @workspace_id::bigint and state <> 'REMOVED'
order by created_at;

-- name: FindAgentByCommandInWorkspace :one
-- The agent whose harness command this is, placed in or last started in the workspace (qits-1752).
select * from agent_worktree
where command_id = @command_id::text
  and (workspace_id = @workspace_id::bigint or started_workspace_id = @workspace_id::bigint)
order by created_at desc
limit 1;

-- name: ExistsLiveAgentWithTokenSubject :one
-- Whether a live agent placed in the workspace holds a token with this subject (qits-1386).
select exists (
  select 1 from agent_worktree
  where workspace_id = @workspace_id::bigint and commissioned_token_subject = @subject::text
    and state <> 'REMOVED'
);

-- name: ListQueuedAgents :many
-- ACTIVE agents waiting for a slot, oldest first.
select * from agent_worktree where state = 'ACTIVE' and run_state = 'QUEUED' order by created_at;

-- name: ListPlacedLiveAgents :many
select * from agent_worktree
where workspace_id is not null and state <> 'REMOVED'
order by created_at;

-- name: ListObsoleteAgents :many
-- The cleanup sweep's work list, oldest first.
select * from agent_worktree where state = 'OBSOLETE' and kind = 'WORK' order by obsolete_at;

-- name: ListActiveAgentsByWrapperBranch :many
select * from agent_worktree
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and wrapper_branch = @branch::text and state = 'ACTIVE'
order by created_at;

-- name: ListActiveAgentsByEntityStatus :many
-- ACTIVE agents whose item has this status, any case, oldest first (qits-1276).
select * from agent_worktree
where state = 'ACTIVE' and kind = 'WORK' and upper(entity_status) = upper(@status::text)
order by created_at;

-- name: ListActiveConsumedAgentsByEntityStatuses :many
-- ACTIVE agents whose wrapper branch a release consumed and whose item has one of the statuses (in
-- upper case), oldest first (qits-1605).
select * from agent_worktree
where state = 'ACTIVE' and kind = 'WORK' and branch_consumed_at is not null
  and upper(entity_status) = any(@statuses::text[])
order by created_at;

-- name: ListActiveUnconsumedAgentsByEntityStatuses :many
-- As ListActiveConsumedAgentsByEntityStatuses, for branches no release consumed.
select * from agent_worktree
where state = 'ACTIVE' and kind = 'WORK' and branch_consumed_at is null
  and upper(entity_status) = any(@statuses::text[])
order by created_at;

-- name: ListActiveWorkAgents :many
-- The agents dispatched on an item, whose claims on further items are settled (qits-5430).
select * from agent_worktree where state = 'ACTIVE' and kind = 'WORK' order by created_at, id;

-- name: ListAttentionCandidates :many
-- Every ACTIVE agent, and every other that still stores an attention (epic qits-1681).
select * from agent_worktree where state = 'ACTIVE' or attention_code is not null order by created_at;

-- name: SearchAgents :many
-- The agent list API's query. Each filter is optional (null); archived queries order newest-first by
-- removal/obsolescence/activity/creation time, active and unfiltered queries by created_at desc.
select * from agent_worktree
where (not @by_work::boolean
       or work_qualified_id = nullif(@qualified_id::text, '')
       or (work_id = @work_id::text and (@qualified_id::text = '' or work_qualified_id is null)))
  and (sqlc.narg(workspace_id)::bigint is null or workspace_id = sqlc.narg(workspace_id)::bigint)
  and (sqlc.narg(state)::text is null
       or (sqlc.narg(state)::text = 'ARCHIVED' and state in ('REMOVED', 'OBSOLETE'))
       or state = sqlc.narg(state)::text)
  and (sqlc.narg(kind)::text is null or kind = sqlc.narg(kind)::text)
  and (sqlc.narg(harness)::text is null or harness = sqlc.narg(harness)::text)
  and (sqlc.narg(search_pattern)::text is null
       or coalesce(agent_name, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or coalesce(session_name, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or coalesce(entity_id, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or coalesce(work_qualified_id, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or coalesce(entity_title, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or coalesce(wrapper_branch, '') ilike sqlc.narg(search_pattern)::text escape '\'
       or id::text ilike sqlc.narg(search_pattern)::text escape '\')
order by
  case when sqlc.narg(state)::text in ('ARCHIVED', 'REMOVED', 'OBSOLETE')
       then coalesce(removed_at, obsolete_at, last_activity_at, created_at)
  end desc,
  created_at desc,
  id desc
limit sqlc.narg(row_limit)::int
offset coalesce(sqlc.narg(row_offset)::int, 0);

-- name: ListPlacedAgentsByWorkRef :many
-- Every placed agent of a work item, newest first. entity_id is the item an ad-hoc agent was created for;
-- of a dispatched agent it counts only while the row has no proven qualified id.
select * from agent_worktree
where workspace_id is not null
  and (work_qualified_id = nullif(@qualified_id::text, '')
       or (work_qualified_id is null and entity_id in (nullif(@qualified_id::text, ''), nullif(@work_id::text, '')))
       or (work_id = @work_id::text and (@qualified_id::text = '' or work_qualified_id is null)))
order by created_at desc;

-- name: LiveAgentTokenIDs :many
-- The token ids live agents hold, which the commission reconcile keeps.
select commissioned_token_id::varchar from agent_worktree
where state <> 'REMOVED' and commissioned_token_id is not null
order by created_at;

-- name: FindActiveAgentByTokenSubject :one
-- The ACTIVE agent whose own credential has this subject: who added a branch to a release request
-- (qits-3636). Newest first, should a subject ever be reused.
select * from agent_worktree
where commissioned_token_subject = @subject::text and state = 'ACTIVE'
order by created_at desc
limit 1;

-- name: ListActiveAgentsOwningBranch :many
-- The ACTIVE agents whose pushable refs hold the branch (qits-4036): their wrapper branch is the
-- branch, or the branch starts with it and a '-' (refs/heads/<wrapper> and refs/heads/<wrapper>-*,
-- as gitRefsFor grants them). The narrowest claim, the longest wrapper branch, first.
select * from agent_worktree
where state = 'ACTIVE' and kind in ('WORK', 'ADHOC') and wrapper_branch is not null and wrapper_branch <> ''
  and (wrapper_branch = @branch::text
       or left(@branch::text, length(wrapper_branch) + 1) = wrapper_branch || '-')
order by length(wrapper_branch) desc, created_at;

-- name: AskTokenRenewal :one
-- Notes that the agent gets a new token once it is at rest (V0054). Asked again, the first request stays.
update agent_worktree set
  token_renewal_requested_at = coalesce(token_renewal_requested_at, @asked_at::timestamptz),
  token_renewal_requested_by = case when token_renewal_requested_at is null then @asked_by::text else token_renewal_requested_by end
where id = @id and state <> 'REMOVED' and commissioned_token is not null
returning *;

-- name: CancelTokenRenewal :execrows
-- Takes a noted token renewal back.
update agent_worktree set
  token_renewal_requested_at = null, token_renewal_requested_by = null, token_renewal_failures = 0,
  token_renewal_failed_at = null, token_renewal_error = null
where id = @id and token_renewal_requested_at is not null;

-- name: ListTokenRenewals :many
-- The agents with a noted token renewal, the longest asked for first.
select * from agent_worktree
where token_renewal_requested_at is not null and state <> 'REMOVED'
order by token_renewal_requested_at, id;

-- name: FailTokenRenewal :one
-- A try to renew failed, and the request stands: how many did in a row. No row when it does not stand any more.
update agent_worktree set
  token_renewal_failures = token_renewal_failures + 1, token_renewal_failed_at = @failed_at::timestamptz,
  token_renewal_error = @error::text
where id = @id and token_renewal_requested_at is not null and state <> 'REMOVED'
returning token_renewal_failures;

-- name: FindOtherActiveAgentBySessionID :one
-- Another non-REMOVED agent that already owns this session_id (qits-6028).
select * from agent_worktree
where session_id = @session_id::text and id <> @id and state <> 'REMOVED'
order by created_at desc
limit 1;
