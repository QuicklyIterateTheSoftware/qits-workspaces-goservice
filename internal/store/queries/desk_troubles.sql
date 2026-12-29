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
-- 1 for the one process that asks for the issue now: nobody has since the time before.
update desk_trouble set filing_at = @filing_at::timestamptz
where id = @id and over_at is null and issue is null and (filing_at is null or filing_at < @before::timestamptz);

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
