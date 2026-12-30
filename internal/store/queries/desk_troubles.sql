-- name: ListDeskTroubles :many
-- Also those that are over and whose issue is still to be resolved.
select * from desk_trouble order by id;

-- name: BeginDeskTrouble :exec
insert into desk_trouble (workspace_id, kind, since) values (@workspace_id, @kind, @since)
on conflict (workspace_id, kind) where over_at is null do nothing;

-- name: FindDeskFailure :one
-- Since when the workspace fails.
select since from desk_trouble where workspace_id = @workspace_id and kind = 'FAILED' and over_at is null;

-- name: TellDeskTrouble :execrows
-- 1 for the one process that tells of it.
update desk_trouble set told_at = @told_at::timestamptz where id = @id and told_at is null;

-- name: ClaimDeskTroubleFiling :execrows
-- 1 for the one process that asks for the issue now: nobody has since the time before. A FAILED gets none while a REPEATED tells of the
-- desk (qits-5837); the workspace is locked for that, see BeginRepeatedDeskTrouble.
update desk_trouble t set filing_at = @filing_at::timestamptz
where t.id = @id and t.over_at is null and t.issue is null and (t.filing_at is null or t.filing_at < @before::timestamptz)
  and (t.kind <> 'FAILED' or not exists (
    select 1 from desk_trouble r where r.workspace_id = t.workspace_id and r.kind = 'REPEATED' and r.over_at is null));

-- name: SetDeskTroubleIssue :exec
update desk_trouble set issue = @issue::text where id = @id;

-- name: EndDeskTrouble :execrows
-- 1 for the one process that ended it.
update desk_trouble set over_at = @over_at::timestamptz where id = @id and over_at is null;

-- name: ForgetDeskTrouble :exec
delete from desk_trouble where id = @id;

-- name: EndDeskFailure :exec
-- The workspace runs, however short: when it fails again, that is a new trouble.
update desk_trouble set over_at = @over_at::timestamptz where workspace_id = @workspace_id and kind = 'FAILED' and over_at is null;

-- name: WarnUnsettledDeskTrouble :execrows
-- 1 for the one process that warns that it could not be settled.
update desk_trouble set unsettled_at = @unsettled_at::timestamptz where id = @id and unsettled_at is null;

-- name: NoteDeskFailure :exec
-- The workspace is down through a fault. When it has been since the failure before, that one goes on.
insert into desk_failure (workspace_id, failed_at, last_at, why) values (@workspace_id, @failed_at, @failed_at, @why)
on conflict (workspace_id) where over_at is null do update set last_at = excluded.last_at, why = excluded.why;

-- name: EndNotedDeskFailure :exec
-- The workspace runs.
update desk_failure set over_at = @over_at::timestamptz where workspace_id = @workspace_id and over_at is null;

-- name: EndNotedDeskFailureByID :exec
update desk_failure set over_at = @over_at::timestamptz where id = @id and over_at is null;

-- name: ListDeskFailures :many
select * from desk_failure order by workspace_id, failed_at, id;

-- name: DeleteOldDeskFailures :exec
-- Those that were over before the time, but for those that an issue still has to count.
delete from desk_failure f where f.over_at <= @before::timestamptz and not exists (
  select 1 from desk_trouble t where t.workspace_id = f.workspace_id and t.kind = 'REPEATED' and t.over_at is null and t.issue is null);

-- name: BeginRepeatedDeskTrouble :exec
-- The workspace failed the number of times after the time. Not while an issue tells that it fails already, or is asked for. The caller has
-- the workspace locked, as ClaimDeskTroubleFiling needs it, so that of two processes only one gets an issue.
insert into desk_trouble (workspace_id, kind, since)
select f.workspace_id, 'REPEATED', min(f.failed_at)::timestamptz from desk_failure f
where f.workspace_id = @workspace_id and f.failed_at > @after::timestamptz and not exists (
  select 1 from desk_trouble t where t.workspace_id = f.workspace_id and t.kind = 'FAILED' and t.over_at is null and t.filing_at is not null)
group by f.workspace_id having count(*) >= @times::bigint
on conflict (workspace_id, kind) where over_at is null do nothing;

-- name: EndRepeatedDeskTrouble :execrows
-- 1 for the one process that ended it: the workspace is closed, or it is not down and has not been since the time before.
update desk_trouble t set over_at = @over_at::timestamptz where t.id = @id and t.over_at is null and (
  not exists (select 1 from workspace w where w.id = t.workspace_id and w.status = 'ACTIVE')
  or not exists (select 1 from desk_failure f where f.workspace_id = t.workspace_id and (f.over_at is null or f.over_at > @before::timestamptz)));
