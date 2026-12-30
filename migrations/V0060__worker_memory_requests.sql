-- Worker memory requests (qits-5869): temporary per-item memory grants capped at initial_memory_mb.

create table worker_memory_request (
  id                uuid        primary key,
  agent_id          uuid        not null references worker(agent_id) on delete cascade,
  item_qualified_id text        not null,
  item_entity_id    text        not null,
  asked_mb          integer     not null,
  requested_mb      integer     not null,
  granted_mb        integer,
  reason            text        not null,
  state             text        not null,
  decided_by        text,
  decided_at        timestamptz,
  decision_reason   text,
  waiting_for_room  boolean     not null default false,
  room_notified_at  timestamptz,
  applied_at        timestamptz,
  ended_at          timestamptz,
  ended_reason      text,
  created_at        timestamptz not null,
  constraint ck_worker_memory_request_state check (state in ('PENDING', 'GRANTED', 'REFUSED', 'RELEASED', 'ENDED'))
);

create unique index uq_worker_memory_request_pending_item
  on worker_memory_request (agent_id, item_entity_id)
  where state = 'PENDING';

create index ix_worker_memory_request_agent_state
  on worker_memory_request (agent_id, state, created_at desc);

create index ix_worker_memory_request_state_created
  on worker_memory_request (state, created_at desc);
