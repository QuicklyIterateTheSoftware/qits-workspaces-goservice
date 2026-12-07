-- The history's own write: WorkspaceHistoryService.updateNarrative of the Java service (qits-3347).

-- name: UpdateWorkspaceNarrative :one
-- Sets the preamble and the result; a null one stays as it is.
update workspace set
  preamble = coalesce(sqlc.narg(preamble)::text, preamble),
  result = coalesce(sqlc.narg(result)::text, result)
where id = @id
returning *;
