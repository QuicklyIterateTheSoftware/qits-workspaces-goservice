-- When an agent of the workspace asked for a new container, and who (qits-5215). It is replaced once all
-- agents there rest; the request stands on the row because a deploy of this service must not lose it.
-- Whatever stops the container clears it, and so does the next lease. The version before does not know
-- the columns and leaves them alone: after a rollback a request can outlive its container, until the next
-- version sees a stop or a start.
set local lock_timeout = '3s';

alter table workspace
  add column recreate_requested_at timestamptz,
  add column recreate_requested_by text;
