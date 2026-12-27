-- Not a migration: only sqlc reads this file, after the migrations. It hides the technical project ids
-- (qits-5404) that the next release drops, so that no compiled query names them. What still writes them
-- is internal/store/project_ids.go. The migration that drops them takes the place of this file.
alter table agent_worktree drop column project_id;
alter table agent_wait drop column desk_project_id, drop column project_agent_project_id;
