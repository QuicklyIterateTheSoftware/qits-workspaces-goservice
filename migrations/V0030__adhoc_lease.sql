-- The leases of ad-hoc workspaces this service keeps itself (qits-5350): they run on a person's own
-- machine, so no target has one. qits-system kept them all before, and still keeps those it has.
--
-- holder is the person it is for, the subject of their token. host and claimant are the machine and the
-- CLI installation that claimed it at granted_at; the claimant is never shown. spec holds secrets, so it
-- goes when the lease is ENDED.
set local lock_timeout = '3s';

create table adhoc_lease (
  id             uuid        not null,
  workspace_id   bigint      not null,
  holder         text        not null,
  state          text        not null,
  spec           jsonb,
  detail         text,
  exit_code      integer,
  host           text,
  claimant       text,
  requested_at   timestamptz not null,
  granted_at     timestamptz,
  started_at     timestamptz,
  last_report_at timestamptz,
  ending_since   timestamptz,
  ended_at       timestamptz,
  constraint pk_adhoc_lease primary key (id),
  constraint fk_adhoc_lease_workspace foreign key (workspace_id) references workspace (id) on delete cascade,
  constraint ck_adhoc_lease_state check (state in ('QUEUED', 'GRANTED', 'RUNNING', 'EXITED', 'FAILED', 'ENDING', 'ENDED')),
  constraint ck_adhoc_lease_holder check (holder <> ''),
  constraint ck_adhoc_lease_claim check (
    (claimant is null and host is null and granted_at is null and last_report_at is null and state in ('QUEUED', 'ENDED'))
    or (claimant is not null and host is not null and granted_at is not null and last_report_at is not null and state <> 'QUEUED')),
  constraint ck_adhoc_lease_spec check ((state = 'ENDED') = (spec is null)),
  constraint ck_adhoc_lease_ended check (state <> 'ENDED' or ended_at is not null)
);

-- A workspace has one lease that is not over.
create unique index uq_adhoc_lease_live on adhoc_lease (workspace_id) where state <> 'ENDED';
