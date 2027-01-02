-- Ad-hoc agent harness transitions and handover persistence (V0063, qits-5989, qits-5991).

-- name: UpsertAgentTransition :one
-- Begins a new handover transition for an ad-hoc agent, replacing any earlier CANCELLED or FAILED row.
insert into agent_transition (
  source_agent_id, target_harness, target_admin, target_id, target_label, target_kind,
  requested_by, reason, automatic, status,
  prompt, requested_at, seen_at
) values (
  @source_agent_id, @target_harness, @target_admin, @target_id, @target_label, @target_kind,
  @requested_by, @reason, @automatic, 'HANDOVER',
  @prompt, @requested_at, @seen_at
)
on conflict (source_agent_id) do update set
  target_harness = excluded.target_harness,
  target_admin = excluded.target_admin,
  target_id = excluded.target_id,
  target_label = excluded.target_label,
  target_kind = excluded.target_kind,
  requested_by = excluded.requested_by,
  reason = excluded.reason,
  automatic = excluded.automatic,
  status = 'HANDOVER',
  prompt = excluded.prompt,
  requested_at = excluded.requested_at,
  heard_at = null,
  idle_at = null,
  seen_at = excluded.seen_at,
  claimed_at = null,
  handover_text = null,
  handover_at = null,
  replacement_agent_id = null,
  failure_reason = null,
  completed_at = null
where agent_transition.status in ('CANCELLED', 'FAILED')
returning *;

-- name: GetAgentTransition :one
select * from agent_transition where source_agent_id = @source_agent_id;

-- name: LockAgentTransition :one
select * from agent_transition where source_agent_id = @source_agent_id for update;

-- name: ListAgentTransitionsByAgents :many
select * from agent_transition where source_agent_id = any(@agent_ids::uuid[]);

-- name: ListActiveAgentTransitions :many
select * from agent_transition
where status in ('HANDOVER', 'REPLACING')
order by requested_at, source_agent_id;

-- name: SetAgentTransitionTurn :exec
update agent_transition set
  heard_at = @heard_at,
  idle_at = @idle_at,
  seen_at = @seen_at
where source_agent_id = @source_agent_id and status = 'HANDOVER';

-- name: ClaimAgentTransition :execrows
update agent_transition set
  status = 'REPLACING',
  claimed_at = @claimed_at
where source_agent_id = @source_agent_id and status = 'HANDOVER' and claimed_at is null;

-- name: SetAgentTransitionClaim :exec
update agent_transition set
  claimed_at = @claimed_at
where source_agent_id = @source_agent_id and status = 'REPLACING';

-- name: SetAgentTransitionHandover :exec
update agent_transition set
  handover_text = @handover_text,
  handover_at = @handover_at
where source_agent_id = @source_agent_id;

-- name: SetAgentTransitionReplacement :exec
update agent_transition set
  replacement_agent_id = @replacement_agent_id
where source_agent_id = @source_agent_id;

-- name: CompleteAgentTransition :exec
update agent_transition set
  status = 'COMPLETED',
  completed_at = @completed_at
where source_agent_id = @source_agent_id;

-- name: FailAgentTransition :exec
update agent_transition set
  status = 'FAILED',
  failure_reason = @failure_reason,
  completed_at = @completed_at
where source_agent_id = @source_agent_id and status in ('HANDOVER', 'REPLACING');

-- name: CancelAgentTransition :exec
update agent_transition set
  status = 'CANCELLED',
  completed_at = @completed_at
where source_agent_id = @source_agent_id and status = 'HANDOVER' and claimed_at is null;
