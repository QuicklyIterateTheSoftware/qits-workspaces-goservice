-- The review-thread notices (qits-3639): who was told of which revision of which comment.

-- name: ClaimThreadNotice :execrows
-- Claims telling agent_id of the comment's revision: 1 the first time, 0 when it was told already.
-- The nil agent id claims the revision's ReleaseRequestThreadUnattended.
insert into thread_notice (comment_id, revision, agent_id, noticed_at)
values (@comment_id::text, @revision::integer, @agent_id::uuid, @noticed_at::timestamptz)
on conflict do nothing;
