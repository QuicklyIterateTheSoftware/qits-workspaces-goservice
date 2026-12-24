-- How far each branch wait has accounted for the branch's delivery per repository (qits-5060).

-- name: AccountWaitDelivery :exec
-- The wait accounts for the branch's delivery in the repository up to the time; never moves it back.
insert into wait_delivery (wait_id, repository, accounted_at)
values (@wait_id::uuid, @repository::text, @accounted_at::timestamptz)
on conflict (wait_id, repository) do update
  set accounted_at = greatest(wait_delivery.accounted_at, excluded.accounted_at);

-- name: AccountWaitDeliveryRenamed :exec
-- The wait accounts for the renamed repository's delivery under its new name as under the old one,
-- whose row stays: an event from before the rename may come again.
insert into wait_delivery (wait_id, repository, accounted_at)
select d.wait_id, @new_name::text, d.accounted_at from wait_delivery d
where d.wait_id = @wait_id::uuid and d.repository = @old_name::text
on conflict (wait_id, repository) do update
  set accounted_at = greatest(wait_delivery.accounted_at, excluded.accounted_at);

-- name: ListWaitDeliveries :many
select * from wait_delivery where wait_id = @wait_id::uuid order by repository;

-- name: HolderAccountsForDelivery :one
-- Whether a wait of the holder on the branch, open or closed, accounts for its delivery in the
-- repository up to the time or later.
select exists (
  select 1 from agent_wait w join wait_delivery d on d.wait_id = w.id
  where w.waiter_subject = @holder::text and w.subject_kind = 'BRANCH' and w.subject_ref = @branch::text
    and d.repository = @repository::text and d.accounted_at >= @at::timestamptz
);
