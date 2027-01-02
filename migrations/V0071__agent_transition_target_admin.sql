-- Support backend-driven ad-hoc agent transition targets (harness and bearer/admin transitions, qits-6212).
set local lock_timeout = '3s';

alter table agent_transition
  add column target_admin boolean,
  add column target_id text,
  add column target_label text,
  add column target_kind text,
  add constraint ck_agent_transition_target_kind check (target_kind is null or target_kind in ('HARNESS', 'BEARER'));
