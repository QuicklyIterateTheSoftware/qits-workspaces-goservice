-- The last goal that was sent to the agent (qits-5415), as the items it named with their states: the same is
-- not sent again. sent_before is what it was before the message on its way, for when that is given up.
set local lock_timeout = '3s';

alter table agent_goal add column sent text, add column sent_before text;

-- Goals that a daemon without message ids was given were heard, but never noted as told.
update agent_goal g set told = coalesce(g.said_told, g.told), said_id = null, said_told = null
from agent_worktree a
where a.id = g.agent_id and g.said_id is not null and a.said_id is distinct from g.said_id;
