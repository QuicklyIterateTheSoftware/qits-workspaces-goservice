-- The join notices of preset waits (qits-3651): which joined branch each wait's holder was told of.

-- name: ClaimWaitNotice :execrows
-- Claims telling the wait's holder that the branch joined its request: 1 the first time, 0 when it
-- was told already.
insert into wait_notice (wait_id, repository, branch, event_id, noticed_at)
values (@wait_id::uuid, @repository::text, @branch::text, @event_id::uuid, @noticed_at::timestamptz)
on conflict do nothing;

-- name: ListOpenPresetWaits :many
-- The OPEN waits a preset declared (a branch or a release request wait), oldest first.
select * from agent_wait
where state = 'OPEN' and preset is not null
order by created_at;
