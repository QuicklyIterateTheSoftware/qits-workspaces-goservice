-- The goal that the agent's session works on (qits-5771), as {"text": ..., "items": "<item> <target>, ..."}: from
-- when the session took it until the platform has cleared it, also over a relaunch, which restores it. told and
-- sent hold the status that an item is to reach, where they held the one it had.
--
-- The version before does not know the column and leaves it alone.
set local lock_timeout = '3s';

alter table agent_goal add column active text;
