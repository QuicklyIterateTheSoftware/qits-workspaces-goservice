-- desk_failure: each time that a project workspace, the desk's, was down through a fault, so that one that runs shortly and fails again and
-- again is told of (qits-5837). A failure lasts until the workspace runs again: a start in between that fails too belongs to it.
--
-- The version before writes no failure. It takes a REPEATED for a trouble that is over: it resolves the issue and deletes the row.
set local lock_timeout = '3s';

create table desk_failure (
  id           bigint generated always as identity,
  workspace_id bigint      not null,
  failed_at    timestamptz not null,
  -- When a start in between failed last, and why; failed_at and its reason when none did.
  last_at      timestamptz not null,
  why          text        not null,
  -- When the workspace ran again, or nobody wanted it to run any more.
  over_at      timestamptz,
  constraint pk_desk_failure primary key (id),
  constraint fk_desk_failure_workspace foreign key (workspace_id) references workspace (id) on delete cascade
);
-- One at a time, also with two processes of this service.
create unique index ux_desk_failure_open on desk_failure (workspace_id) where over_at is null;

-- REPEATED: the desk failed three times within an hour, however short each was.
alter table desk_trouble drop constraint ck_desk_trouble_kind;
alter table desk_trouble add constraint ck_desk_trouble_kind check (kind in ('MEMORY', 'FAILED', 'PASSED', 'RENEWAL', 'MAINTENANCE', 'REPEATED'));
