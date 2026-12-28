-- The assistant messages already counted as usage (TranscriptUsageMessageRepository of the Java
-- service), and the sum of what each agent used.

-- name: ClaimUsageMessage :execrows
-- Records that a session's message is counted, in the caller's transaction. Answers 1 when this
-- call recorded it, 0 when it was counted before.
insert into transcript_usage_message (session_id, message_id, agent_id, recorded_at)
values (@session_id, @message_id, @agent_id, @recorded_at)
on conflict do nothing;

-- name: AddAgentUsage :exec
-- Adds newly counted messages to an agent's sum for their model, in the transaction that claimed them.
insert into agent_usage (agent_id, model, messages, input_tokens, output_tokens, cache_creation_tokens,
  cache_read_tokens, counted_since, updated_at)
values (@agent_id, @model, @messages, @input_tokens, @output_tokens, @cache_creation_tokens, @cache_read_tokens, @at, @at)
on conflict (agent_id, model) do update set
  messages = agent_usage.messages + excluded.messages,
  input_tokens = agent_usage.input_tokens + excluded.input_tokens,
  output_tokens = agent_usage.output_tokens + excluded.output_tokens,
  cache_creation_tokens = agent_usage.cache_creation_tokens + excluded.cache_creation_tokens,
  cache_read_tokens = agent_usage.cache_read_tokens + excluded.cache_read_tokens,
  updated_at = excluded.updated_at;

-- name: ListAgentUsage :many
-- An agent's sums, model by model.
select * from agent_usage where agent_id = @agent_id order by model;
