-- When a daemon of the row's nodes-control container last connected while the row was PROVISIONING
-- (qits-5492). During a deploy two processes of this service wait for the daemon, and it is connected to
-- one of them: the other one reads here that it is not missing. Null: none has connected since the last
-- start (RecordContainer).
--
-- The version before does not know the column and leaves it alone.
set local lock_timeout = '3s';

alter table workspace add column daemon_connected_at timestamptz;
