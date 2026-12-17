-- qits-4036: the branch-delivery notices an agent was given (Java BranchDeliveryNotices, qits-1722 /
-- qits-1725). qits-release-service publishes BranchDeliveryChanged when a tracked branch takes a step;
-- the ACTIVE workspace agent owning the branch is told when it FAILED its build, was missing at the
-- fold, CONFLICTED or MOVED. One row per notice, claimed in the transaction that appends the turn to
-- the agent's pending_text, so a redelivered or replayed event tells nobody twice.
--
-- notice_key is the notice, not the event: FAILED:<requestId>:<foldSha>:<repoId>:<branch>,
-- FAILED:<requestId>:<foldAttempt>:<repoId>:<branch> (a missing source),
-- CONFLICTED:<requestId>:<foldAttempt>:<repoId>:<branch> and MOVED:<repoId>:<branch>:<from>:<to>, as
-- the Java table keyed them. agent_id is who was told, for the record; it has no foreign key, so the
-- row outlives the agent and its key still holds.

create table branch_delivery_notice (
  notice_key text        not null,
  agent_id   uuid        not null,
  event_id   text        not null,
  noticed_at timestamptz not null,
  constraint pk_branch_delivery_notice primary key (notice_key)
);
