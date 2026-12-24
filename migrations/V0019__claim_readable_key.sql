-- One open claim per agent and item, by the item's qualified id (qits-4935), beside the index on its
-- UUID; V0018 says how and why. A claim made without a qualified id holds the UUID in its place, or a
-- number 0: such a text names no item, so the index leaves it out.
set local lock_timeout = '3s';

do $$
begin
  create unique index uq_standing_agent_claim_open_qualified
    on standing_agent_claim (agent_id, qualified_id)
    where released_at is null and qualified_id ~ '-[1-9][0-9]*$' and qualified_id <> entity_id;
exception when unique_violation then
  raise warning 'an agent has two open claims on one item; uq_standing_agent_claim_open_qualified is left out';
end $$;
