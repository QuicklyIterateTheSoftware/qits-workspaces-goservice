-- qits-5060: how far a holder's branch wait has accounted for the branch's delivery in a repository.
-- An add's BranchDeliveryChanged JOINED writes the time it occurred for the wait that answers for the
-- join: the membership wait it declares, or an OPEN wait of the holder that already covers it. What
-- occurred from then on is news to that wait, however late it was declared or the event is delivered.
-- An outcome a wait closes on, and a refold a lookup finds, move the time on, so what was told or is
-- superseded is not told again, and a JOINED delivered again or late declares nothing.
--
-- accounted_at is qits-release's time (occurredAt, changedAt), never this service's clock.

create table wait_delivery (
  wait_id      uuid        not null,
  repository   text        not null,
  accounted_at timestamptz not null,
  constraint pk_wait_delivery primary key (wait_id, repository),
  constraint fk_wait_delivery_wait foreign key (wait_id) references agent_wait (id) on delete cascade
);

-- HolderAccountsForDelivery finds a holder's waits on one branch.
create index ix_agent_wait_waiter_branch on agent_wait (waiter_subject, subject_ref)
  where subject_kind = 'BRANCH';
