-- A claim names its item by the qualified id alone (qits-4935); this version still writes the UUID.
-- The unique index of V0019 left out every claim whose qualified_id is not proven to differ from its
-- entity_id, so also one without a UUID; now it holds that one. The rows it held it still holds, so where
-- V0019 made it, it can be made; elsewhere it stays left out, as there.
set local lock_timeout = '3s';

alter table standing_agent_claim alter column entity_id drop not null;

drop index if exists uq_standing_agent_claim_open_qualified;

do $$
begin
  create unique index uq_standing_agent_claim_open_qualified
    on standing_agent_claim (agent_id, qualified_id)
    where released_at is null and qualified_id ~ '-[1-9][0-9]*$' and qualified_id is distinct from entity_id;
exception when unique_violation then
  raise warning 'an agent has two open claims on one item; uq_standing_agent_claim_open_qualified is left out';
end $$;
