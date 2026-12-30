-- Harness transitions and handover-only decommissions of ad-hoc agents (qits-5989, qits-5991).
-- Each row tracks one ad-hoc agent's handover turn, the final assistant handover message captured from
-- transcripthost (persisted here so it survives container teardown), and the replacement ad-hoc agent
-- spawned in the same running workspace before the old agent is removed.
set local lock_timeout = '3s';

create table agent_transition (
  source_agent_id      uuid primary key references agent_worktree(id) on delete cascade,
  target_harness       text,
  requested_by         text not null,
  reason               text,
  automatic            boolean not null default false,
  status               text not null,
  prompt               text not null,
  requested_at         timestamptz not null,
  heard_at             timestamptz,
  idle_at              timestamptz,
  seen_at              timestamptz,
  claimed_at           timestamptz,
  handover_text        text,
  handover_at          timestamptz,
  replacement_agent_id uuid references agent_worktree(id) on delete set null,
  failure_reason       text,
  completed_at         timestamptz,
  constraint ck_agent_transition_status check (status in ('HANDOVER', 'REPLACING', 'COMPLETED', 'FAILED', 'CANCELLED')),
  constraint ck_agent_transition_harness check (target_harness is null or target_harness in ('CLAUDE', 'KIMI', 'AGY'))
);

create index idx_agent_transition_active on agent_transition (requested_at)
  where status in ('HANDOVER', 'REPLACING');

create index idx_agent_transition_replacement on agent_transition (replacement_agent_id)
  where replacement_agent_id is not null;
