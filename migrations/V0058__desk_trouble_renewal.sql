-- RENEWAL: a desk that runs on an old image, since the new one does not get onto its node (qits-5834). The version before takes such a row
-- for a trouble that is over: it resolves the issue and deletes the row.
alter table desk_trouble drop constraint ck_desk_trouble_kind;
alter table desk_trouble add constraint ck_desk_trouble_kind check (kind in ('MEMORY', 'FAILED', 'PASSED', 'RENEWAL'));
