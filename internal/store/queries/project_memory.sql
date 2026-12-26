-- The memory files of the projects (qits-5408), as internal/projectmemory syncs them.

-- name: LockProjectMemory :exec
-- One sync of a project at a time, against another replica too. The lock is the session's, not a
-- transaction's, since the sync calls a daemon while it holds it: run the whole sync on the connection
-- that took it, and give it back with UnlockProjectMemory.
select pg_advisory_lock(hashtextextended('project-memory:' || current_schema() || ':' || cast(@project_id as uuid)::text, 0));

-- name: UnlockProjectMemory :one
select pg_advisory_unlock(hashtextextended('project-memory:' || current_schema() || ':' || cast(@project_id as uuid)::text, 0))::boolean as unlocked;

-- name: ListProjectMemoryFiles :many
-- The deleted ones too.
select path, sha256, modified_at, deleted_at from project_memory_file where project_id = @project_id order by path;

-- name: GetProjectMemoryFile :one
select * from project_memory_file where project_id = @project_id and path = @path;

-- name: PutProjectMemoryFile :exec
-- A deleted file is there again.
insert into project_memory_file (project_id, path, content, sha256, modified_at)
values (@project_id, @path, @content, @sha256, @modified_at)
on conflict (project_id, path) do update set
  content = excluded.content, sha256 = excluded.sha256, modified_at = excluded.modified_at, deleted_at = null;

-- name: DeleteProjectMemoryFile :exec
update project_memory_file set deleted_at = @deleted_at::timestamptz where project_id = @project_id and path = @path;

-- name: KeepProjectMemoryVersion :exec
-- The same content is kept once, as of the last time.
insert into project_memory_version (project_id, path, sha256, content, modified_at, kept_at)
values (@project_id, @path, @sha256, @content, @modified_at, @kept_at)
on conflict (project_id, path, sha256) do update set modified_at = excluded.modified_at, kept_at = excluded.kept_at;

-- name: KeepHeldProjectMemoryVersion :exec
-- KeepProjectMemoryVersion of what project_memory_file holds now.
insert into project_memory_version (project_id, path, sha256, content, modified_at, kept_at)
select f.project_id, f.path, f.sha256, f.content, f.modified_at, @kept_at::timestamptz
from project_memory_file f where f.project_id = @project_id and f.path = @path
on conflict (project_id, path, sha256) do update set modified_at = excluded.modified_at, kept_at = excluded.kept_at;

-- name: TrimProjectMemoryVersions :exec
-- Leaves the newest of a file's versions, as many as keep.
delete from project_memory_version v
where v.project_id = @project_id and v.path = @path and v.sha256 not in (
  select n.sha256 from project_memory_version n where n.project_id = @project_id and n.path = @path
  order by n.kept_at desc, n.sha256 limit @keep);

-- name: ListProjectMemoryVersions :many
select * from project_memory_version where project_id = @project_id and path = @path order by kept_at desc, sha256;

-- name: ListProjectMemorySeen :many
select path, sha256 from project_memory_seen where project_id = @project_id and volume_id = @volume_id;

-- name: SeeProjectMemory :exec
insert into project_memory_seen (project_id, volume_id, path, sha256)
values (@project_id, @volume_id, @path, @sha256)
on conflict (project_id, volume_id, path) do update set sha256 = excluded.sha256;

-- name: ForgetProjectMemorySeen :exec
delete from project_memory_seen where project_id = @project_id and volume_id = @volume_id and path = @path;

-- name: ForgetProjectMemorySeenElsewhere :exec
-- The file holds sha256 again or anew. A volume that had this content before and lost the file since
-- would read as "deleted there, unchanged here": it is to get the file instead.
delete from project_memory_seen
where project_id = @project_id and path = @path and sha256 = @sha256 and volume_id <> @volume_id;
