-- PASSED: a start, of any workspace, that has waited for memory for an hour, so that others may pass it since (qits-5823). The version
-- before takes such a row for a trouble that is over: it resolves the issue and deletes the row.
alter table desk_trouble drop constraint ck_desk_trouble_kind;
alter table desk_trouble add constraint ck_desk_trouble_kind check (kind in ('MEMORY', 'FAILED', 'PASSED'));
-- When a WARN said that its issue could not be resolved, once.
alter table desk_trouble add column unsettled_at timestamptz;
