-- The slug of the project of what a wait is on (qits-5418), beside the subject's other names: a wait may
-- be on something of another project than its holder's, and a release request's qualified id does not name
-- its project. Each lookup writes it, so an open wait has it after its next one. Null while it is not
-- known, and for a branch of several projects. The version before does not know the column and leaves it
-- alone.
set local lock_timeout = '3s';

alter table agent_wait
  add column subject_project_slug text;
