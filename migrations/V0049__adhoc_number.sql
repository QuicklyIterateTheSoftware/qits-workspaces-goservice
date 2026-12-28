-- The number in the display name of an ad-hoc agent, `Ad hoc 1` (qits-5788). It is set with the insert and kept
-- until the agent is removed. Null for an agent that got its name from a person, which shows that name.
--
-- The version before leaves it null: an agent that it creates during the deployment shows its name.
set local lock_timeout = '3s';

alter table agent_worktree
  add column adhoc_number integer,
  add constraint ck_agent_worktree_adhoc_number check (adhoc_number is null or (kind = 'ADHOC' and adhoc_number > 0));

create unique index uq_agent_worktree_active_adhoc_number
  on agent_worktree (adhoc_number)
  where state = 'ACTIVE';

-- The names that madeUpAdhocName makes (internal/agents/adhoc.go).
update agent_worktree a set adhoc_number = n.number
from (
  select id, row_number() over (order by created_at, id) as number
  from agent_worktree
  where kind = 'ADHOC' and state = 'ACTIVE'
    and agent_name ~ ('^adhoc-(amber|azure|coral|cyan|ebony|green|indigo|ivory|jade|lilac|olive|pearl|plum|rose|ruby|rusty|silver|teal|umber|violet)'
      || '-(badger|bison|crane|falcon|ferret|fox|gecko|heron|ibis|lynx|marten|newt|otter|owl|panda|raven|seal|stoat|tapir|wren)$')
) n
where a.id = n.id;
