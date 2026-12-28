-- What a release does to the agents standing on a branch it consumed: AgentService.
-- resolveReleasedBranch of the Java service (qits-3347).

-- name: ConsumeWrapperBranch :many
-- A release consumed this wrapper branch: every ACTIVE agent on it records the release, and one
-- whose item is already closed (VERIFIED, DONE or DROPPED, any case) becomes OBSOLETE (qits-1605).
-- Only one of may_end does: the others hold an open item, or were not asked for it (qits-5577).
-- One of still_working does only when its item is DROPPED (qits-4820).
-- One statement, so the read and the write cannot race another writer.
update agent_worktree set
  branch_consumed_at = @at,
  consumed_version = sqlc.narg(version)::text,
  consumed_commit = sqlc.narg(commit_sha)::text,
  state = case when id = any(@may_end::uuid[])
                 and (upper(coalesce(entity_status, '')) = 'DROPPED'
                      or (upper(coalesce(entity_status, '')) in ('VERIFIED', 'DONE') and not id = any(@still_working::uuid[])))
               then 'OBSOLETE' else state end,
  obsolete_at = case when id = any(@may_end::uuid[])
                       and (upper(coalesce(entity_status, '')) = 'DROPPED'
                            or (upper(coalesce(entity_status, '')) in ('VERIFIED', 'DONE') and not id = any(@still_working::uuid[])))
                     then @at else obsolete_at end
where (repository_id = nullif(@repository_id::text, '')
       or (repository_project = @repository_project::text and repository_name = @repository_name::text
           and (@repository_id::text = '' or repository_id is null)))
  and wrapper_branch = @branch::text and state = 'ACTIVE'
returning *;
