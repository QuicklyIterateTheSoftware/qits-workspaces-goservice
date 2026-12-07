-- The assistant messages already counted as usage: TranscriptUsageMessageRepository of the Java
-- service.

-- name: ClaimUsageMessage :execrows
-- Records that a session's message is counted, in the caller's transaction. Answers 1 when this
-- call recorded it, 0 when it was counted before.
insert into transcript_usage_message (session_id, message_id, agent_id, recorded_at)
values (@session_id, @message_id, @agent_id, @recorded_at)
on conflict do nothing;
