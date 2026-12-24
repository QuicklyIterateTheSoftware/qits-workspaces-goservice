-- The readable ids of an agent's work items, beside their UUIDs (qits-4935). This version writes them
-- and reads none: every comparison is by the UUIDs, until a later release moves the reads.
--
-- work_qualified_id is qits-projects' answer for work_id. entity_id is no such proof: an old row has it
-- from its dispatch, unchecked. token_entity_qualified_id is the same for token_entity.
-- readable_id_unknown_at: qits-projects does not know the item; it is not asked for it again.
--
-- Nullable and without a default, so no row is rewritten, and the version before this one, which names
-- its columns, runs on. A null is filled in the background (internal/readableids).
--
-- One table per file: the service locks waits before agents and agents before waits, and one
-- transaction that alters both could deadlock with it. The timeout bounds how long everybody else queues
-- behind this lock; past it the start fails and is tried again.
set local lock_timeout = '3s';

alter table agent_worktree
  add column work_qualified_id text,
  add column token_entity_qualified_id text,
  add column readable_id_unknown_at timestamptz;
