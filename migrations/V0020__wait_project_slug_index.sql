-- The waits of a desk and of a project agent are read by their project's slug (qits-4935).
set local lock_timeout = '3s';

create index ix_agent_wait_project on agent_wait (project_slug, created_at) where project_slug is not null;
