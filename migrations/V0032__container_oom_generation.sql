-- The generation of the row's nodes-control container whose outOfMemory was already told to its agents
-- (qits-5341). The watch tells an outOfMemory only of a newer generation, so a restart of this service
-- does not tell it again. Null: none was told for the container the row names; it goes back to null
-- when the row's container is taken off it, since a new container counts its generations from 1.
--
-- The version before ignores it, and tells each outOfMemory once per process again.
set local lock_timeout = '3s';

alter table workspace add column container_oom_generation bigint;
