-- Persistent login issue tracking for qits-egress harness credentials (qits-5829).
-- Sightings survive service restarts so confirmation windows do not reset.

create table login_issue (
    subject      text        not null,
    harness      text        not null,
    qualified_id text        not null,
    title        text        not null,
    opened_at    timestamptz not null,
    resolved_at  timestamptz,
    primary key (subject, harness)
);

create table login_issue_sighting (
    subject          text        not null,
    harness          text        not null,
    first_reading_at timestamptz not null,
    first_pass_at    timestamptz not null,
    primary key (subject, harness)
);
