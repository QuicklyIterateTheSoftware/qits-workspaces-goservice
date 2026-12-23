-- What a release does to the agents standing on a branch it consumed: AgentService.
-- resolveReleasedBranch of the Java service (qits-3347).

-- name: ConsumeWrapperBranch :many
-- A release consumed this wrapper branch: every ACTIVE agent on it records the release, and one
-- whose item is already closed (VERIFIED, DONE or DROPPED, any case) becomes OBSOLETE (qits-1605).
-- One of still_working does only when its item is DROPPED (qits-4820).
-- One statement, so the read and the write cannot race another writer.
update agent_worktree set
  branch_consumed_at = @at,
  consumed_version = sqlc.narg(version)::text,
  consumed_commit = sqlc.narg(commit_sha)::text,
  state = case when upper(coalesce(entity_status, '')) = 'DROPPED'
                 or (upper(coalesce(entity_status, '')) in ('VERIFIED', 'DONE') and not id = any(@still_working::uuid[]))
               then 'OBSOLETE' else state end,
  obsolete_at = case when upper(coalesce(entity_status, '')) = 'DROPPED'
                       or (upper(coalesce(entity_status, '')) in ('VERIFIED', 'DONE') and not id = any(@still_working::uuid[]))
                     then @at else obsolete_at end
where repository_id = @repository_id and wrapper_branch = @branch and state = 'ACTIVE'
returning *;
