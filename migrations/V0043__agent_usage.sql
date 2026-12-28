-- The tokens each agent used, summed per model (qits-5566). No foreign key on agent_id: a removed
-- agent's sums stay, as its transcripts do. model is '' for messages that name none.
create table agent_usage (
  agent_id              uuid        not null,
  model                 text        not null,
  messages              bigint      not null,
  input_tokens          bigint      not null,
  output_tokens         bigint      not null,
  cache_creation_tokens bigint      not null,
  cache_read_tokens     bigint      not null,
  counted_since         timestamptz not null,
  updated_at            timestamptz not null,
  constraint pk_agent_usage primary key (agent_id, model)
);
