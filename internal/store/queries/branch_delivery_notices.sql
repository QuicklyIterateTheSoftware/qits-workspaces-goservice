-- The branch-delivery notices (qits-4036): which agent was told of which step of which branch.

-- name: ClaimBranchDeliveryNotice :execrows
-- Claims the notice for agent_id: 1 the first time, 0 when it was given already.
insert into branch_delivery_notice (notice_key, agent_id, event_id, noticed_at)
values (@notice_key::text, @agent_id::uuid, @event_id::text, @noticed_at::timestamptz)
on conflict do nothing;
