-- Admin agents (qits-5065): an ad-hoc agent whose token also holds qits:admin-agent, because a
-- person with qits:admin asked for it. Agents of one workspace could read each other's token, so a
-- workspace is made for admin agents or never hosts one. Both are said at the insert and never change.

alter table workspace
  add column admin_agents boolean not null default false,
  add constraint ck_workspace_admin_agents check (not admin_agents or adhoc);

alter table agent_worktree
  add column admin_agent boolean not null default false,
  add constraint ck_agent_worktree_admin_agent check (not admin_agent or kind = 'ADHOC');
