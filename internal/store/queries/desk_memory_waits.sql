-- name: ListDeskMemoryWaits :many
select * from desk_memory_wait order by workspace_id;

-- name: TellDeskMemoryWait :execrows
-- 1 for the one process that tells of the wait.
insert into desk_memory_wait (workspace_id, since, told_at) values (@workspace_id, @since, @told_at)
on conflict (workspace_id) do nothing;

-- name: ClaimDeskMemoryWaitFiling :execrows
-- 1 for the one process that asks for the issue now: nobody has since the time before.
update desk_memory_wait set filing_at = @filing_at::timestamptz
where workspace_id = @workspace_id and since = @since and issue is null and (filing_at is null or filing_at < @before::timestamptz);

-- name: SetDeskMemoryWaitIssue :exec
update desk_memory_wait set issue = @issue::text where workspace_id = @workspace_id and since = @since;

-- name: EndDeskMemoryWait :exec
delete from desk_memory_wait where workspace_id = @workspace_id and since = @since;
