-- The Claude Code memory files of each project (qits-5408), so that an agent finds them after its
-- workspace moved to another machine (internal/projectmemory). A project's sessions volume is on one
-- node; every other node has an empty one.
--
-- project_memory_file is what the platform holds: path is <folder>/<file> below .claude/projects,
-- without the memory folder between them. sha256 is of content, whose platform tokens are masked.
-- modified_at is the file's own time, at most the time it was stored at. A deleted file stays, with its
-- last content. content is the UTF-8 bytes that sha256 was made of.
--
-- project_memory_version holds the contents that lost a conflict or were deleted, the last 5 of a file.
--
-- project_memory_seen is what a sessions volume had after its last sync, by the id the daemon keeps on
-- it. It tells a file that was deleted there from one that never was there. The project is in the key, so
-- a daemon that names another project's volume changes nothing for that project.
--
-- The version before ignores all three.
set local lock_timeout = '3s';

create table project_memory_file (
  project_id  uuid        not null,
  path        text        not null,
  content     bytea       not null,
  sha256      text        not null,
  modified_at timestamptz not null,
  deleted_at  timestamptz,
  constraint pk_project_memory_file primary key (project_id, path),
  constraint ck_project_memory_file_content check (octet_length(content) <= 1048576),
  constraint ck_project_memory_file_sha256 check (length(sha256) = 64)
);

create table project_memory_version (
  project_id  uuid        not null,
  path        text        not null,
  sha256      text        not null,
  content     bytea       not null,
  modified_at timestamptz not null,
  kept_at     timestamptz not null,
  constraint pk_project_memory_version primary key (project_id, path, sha256),
  constraint fk_project_memory_version_file foreign key (project_id, path)
    references project_memory_file (project_id, path) on delete cascade
);

create table project_memory_seen (
  project_id uuid not null,
  volume_id  uuid not null,
  path       text not null,
  sha256     text not null,
  constraint pk_project_memory_seen primary key (project_id, volume_id, path),
  constraint fk_project_memory_seen_file foreign key (project_id, path)
    references project_memory_file (project_id, path) on delete cascade
);
