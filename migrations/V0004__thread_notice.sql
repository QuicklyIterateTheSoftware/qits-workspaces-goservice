-- qits-3639: the review-thread notices a release request's comment gave. One row per agent told of
-- one revision of one comment (ReleaseRequestThreadCommented), written in the transaction that
-- appends the turn to the agent's pending_text, so an agent hears each revision once, however many
-- rules name it, and a redelivered event tells nobody twice.
--
-- agent_id is the nil uuid (00000000-0000-0000-0000-000000000000) for the revision's
-- ReleaseRequestThreadUnattended: nobody could be told, and that is announced once too. So there is
-- no foreign key to agent_worktree.
--
-- comment_id is text, not uuid: it is qits-release-service's id, read off its event, and a
-- malformed one must not stop the listener.

create table thread_notice (
  comment_id text        not null,
  revision   integer     not null,
  agent_id   uuid        not null,
  noticed_at timestamptz not null,
  constraint pk_thread_notice primary key (comment_id, revision, agent_id)
);
