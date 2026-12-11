-- qits-3651: the branches a preset wait's holder was told joined its release request. One row per
-- wait and joined branch, claimed in the transaction that tells the holder (a workspace agent's
-- pending_text) or before ProjectAgentWaitNotice is published (a project agent), so each branch is
-- announced once per wait, however often it refolds, leaves or comes back, and a redelivered event
-- tells nobody twice. The wait stays OPEN: this is a notice, not its close.
--
-- event_id is the ProjectAgentWaitNotice's id; branch and repository are qits-projects' values,
-- read off its BranchDeliveryChanged.

create table wait_notice (
  wait_id    uuid        not null,
  repository text        not null,
  branch     text        not null,
  event_id   uuid        not null,
  noticed_at timestamptz not null,
  constraint pk_wait_notice primary key (wait_id, repository, branch),
  constraint fk_wait_notice_wait foreign key (wait_id) references agent_wait (id) on delete cascade
);
