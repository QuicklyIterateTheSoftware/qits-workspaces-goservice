-- A workspace names its repository by its project's slug and its name, beside the UUID (qits-4935), and
-- a row may be written without the UUID. This version still writes it, so the version before, which
-- cannot read a row without one, runs beside this one and after a rollback.
--
-- A name can change, which a UUID cannot. So the UUID decides wherever a row has one, and the names only
-- for a row without; internal/readableids fills the names and follows RepositoryRenamed.
-- repository_named_at: when the githost last said the name. With no name beside it, it knows no such
-- repository, or none with a name.
--
-- One table per file and a lock timeout, as V0016 says. No row is rewritten.
set local lock_timeout = '3s';

alter table workspace
  alter column repository_id drop not null,
  add column repository_project text,
  add column repository_name text,
  add column repository_named_at timestamptz,
  add constraint ck_workspace_repository check (
    repository_id is not null or (repository_project is not null and repository_name is not null));

-- uq_workspace_active_project_agents, for a row without the UUID.
create unique index uq_workspace_active_project_agents_name
  on workspace (repository_project, repository_name)
  where status = 'ACTIVE' and project_agents and repository_id is null;
