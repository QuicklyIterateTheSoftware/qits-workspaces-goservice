-- Worker live memory scaling and OOM visibility (qits-5866).

alter table worker
  add column initial_per_worker integer,
  add column initial_memory_mb integer;

alter table standing_agent_claim
  add column entity_status text;

alter table workspace
  add column container_memory_mb integer,
  add column container_memory_target_mb integer,
  add column container_memory_waits text,
  add column last_oom_at timestamptz,
  add column last_oom_memory_mb integer;
