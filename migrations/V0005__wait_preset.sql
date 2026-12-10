-- qits-3651: the door a wait was declared through. NULL for a wait declared by its selection (the
-- create door's `selection`); BRANCH or RELEASE_REQUEST for one the create door composed from
-- `branch` or `releaseRequest`, and BRANCH for a branch's membership wait (qits-3636), which is
-- composed the same way. A preset wait never fires on an outcome that predates it: a REJECTED,
-- CONFLICTED or FAILED it finds at its declaration (by lookup or look-back) is old news, and it
-- waits for the next one. Its turn names the outcome it closed on.

alter table agent_wait add column preset varchar(32);
