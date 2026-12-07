-- The prompt draft of an agent and its images: WorkspacePromptDraftRepository and
-- WorkspacePromptAttachmentRepository of the Java service.

-- name: GetPromptDraft :one
select * from agent_prompt_draft where agent_id = $1;

-- name: UpsertPromptDraft :one
-- Saves the draft in one statement and counts a new version: 1 for a new draft, one more for an
-- existing one. The last_run_* columns stay.
insert into agent_prompt_draft (agent_id, content, serialized_prompt, prompt_version, updated_at)
values (@agent_id, @content, @serialized_prompt, 1, now())
on conflict (agent_id) do update set
  content = excluded.content,
  serialized_prompt = excluded.serialized_prompt,
  prompt_version = agent_prompt_draft.prompt_version + 1,
  updated_at = excluded.updated_at
returning *;

-- name: RecordPromptDraftRun :exec
-- The draft's current version went to an agent run. Nothing for an agent with no draft.
update agent_prompt_draft set
  last_run_at = now(),
  last_run_prompt_version = prompt_version,
  last_run_command_id = @command_id
where agent_id = @agent_id;

-- name: DeletePromptDraft :exec
delete from agent_prompt_draft where agent_id = $1;

-- name: InsertPromptAttachment :one
insert into agent_prompt_attachment (id, agent_id, mime_type, label, source, bytes, created_at)
values (@id, @agent_id, @mime_type, @label, @source, @bytes, @created_at)
returning *;

-- name: ListPromptAttachments :many
-- An agent's attachments in the order they were attached.
select * from agent_prompt_attachment where agent_id = $1 order by created_at, id;

-- name: GetPromptAttachment :one
-- One attachment, only when it is the agent's.
select * from agent_prompt_attachment where agent_id = $1 and id = $2;

-- name: UpdatePromptAttachment :one
-- Replaces an attachment's image and label, only when it is the agent's.
update agent_prompt_attachment set mime_type = @mime_type, label = @label, source = @source,
  bytes = @bytes
where agent_id = @agent_id and id = @id
returning *;

-- name: DeletePromptAttachment :execrows
-- Removes one attachment, only when it is the agent's. Answers 0 or 1.
delete from agent_prompt_attachment where agent_id = $1 and id = $2;

-- name: DeletePromptAttachmentsOfAgent :exec
delete from agent_prompt_attachment where agent_id = $1;

-- name: ListPromptAttachmentIDs :many
-- An agent's attachment ids in the order they were attached, without their bytes: the list answer
-- reads the bytes one row at a time, so a long list never sits in memory whole.
select id from agent_prompt_attachment where agent_id = $1 order by created_at, id;

-- name: HasPromptAttachments :one
-- Whether the agent has an attachment: half of "has a deliverable prompt".
select exists(select 1 from agent_prompt_attachment where agent_id = $1);
