-- Why a workspace's last start had no agent configuration (qits-5154): its agents run without their
-- configured prompts and MCP servers until it is stopped and started again. Null when it had one.
-- runtime_error cannot say it: the lease's states overwrite it. Each start writes it with its lease, and
-- nothing else does. The version before does not know the column and leaves it alone.
set local lock_timeout = '3s';

alter table workspace
  add column agent_configuration_error text;
