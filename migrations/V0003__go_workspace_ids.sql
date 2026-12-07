-- Go workspace ids start at 1000000 (qits-3350). While the Java qits-workspaces-service runs
-- beside this one, a workspace id says who owns the workspace: below 1000000 it is the Java
-- service's, and the Go service forwards the request there. The Java ids stay far below.
alter table workspace alter column id restart with 1000000;
