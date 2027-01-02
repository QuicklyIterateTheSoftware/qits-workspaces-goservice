-- harness_pinned (qits-6209): opt an active agent out of automatic weekly-quota transitions.
-- Manual transitions remain allowed, and replacements start unpinned (default false).
set local lock_timeout = '3s';

alter table agent_worktree add column harness_pinned boolean not null default false;
