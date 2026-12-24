-- The branches an agent pushed name their repository as V0021 says, so the UUID leaves the primary key
-- (qits-4935). The version before finds uq_agent_branch_repository for its "on conflict".
--
-- A branch of a repository that is deleted has a UUID and no name. It is told apart by the UUID, and the
-- index on the names holds only rows without one.
--
-- The new key rewrites the table, which is small.
set local lock_timeout = '3s';

alter table agent_branch
  drop constraint pk_agent_branch,
  add column id uuid not null default gen_random_uuid(),
  add constraint pk_agent_branch primary key (id),
  alter column repository_id drop not null,
  add column repository_project text,
  add column repository_name text,
  add column repository_named_at timestamptz,
  add constraint ck_agent_branch_repository check (
    repository_id is not null or (repository_project is not null and repository_name is not null));

create unique index uq_agent_branch_repository on agent_branch (agent_id, repository_id, branch);

create unique index uq_agent_branch_repository_name
  on agent_branch (agent_id, repository_project, repository_name, branch)
  where repository_id is null;
