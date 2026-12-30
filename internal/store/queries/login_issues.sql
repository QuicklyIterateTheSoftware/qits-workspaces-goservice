-- name: ListOpenLoginIssues :many
select subject, harness, qualified_id, title, opened_at, resolved_at
from login_issue
where resolved_at is null
order by subject, harness;

-- name: UpsertLoginIssue :exec
insert into login_issue (subject, harness, qualified_id, title, opened_at, resolved_at)
values ($1, $2, $3, $4, $5, null)
on conflict (subject, harness) do update
set qualified_id = excluded.qualified_id,
    title        = excluded.title,
    opened_at    = excluded.opened_at,
    resolved_at  = null;

-- name: ResolveLoginIssue :exec
update login_issue
set resolved_at = $3
where subject = $1 and harness = $2 and resolved_at is null;

-- name: ListLoginIssueSightings :many
select subject, harness, first_reading_at, first_pass_at
from login_issue_sighting
order by subject, harness;

-- name: UpsertLoginIssueSighting :exec
insert into login_issue_sighting (subject, harness, first_reading_at, first_pass_at)
values ($1, $2, $3, $4)
on conflict (subject, harness) do nothing;

-- name: DeleteLoginIssueSighting :exec
delete from login_issue_sighting
where subject = $1 and harness = $2;
