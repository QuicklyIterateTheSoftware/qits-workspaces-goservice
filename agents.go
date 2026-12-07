package main

import (
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// agentService builds the agent machinery (qits-3344) over the lifecycle,
// qits-idp and qits-projects, and plugs it into the lifecycle: its port, its
// activity rollup. run wires the daemons and the bus in, and runs it.
// The waits (qits-3346), the session restore (qits-3345) and the Git mirror
// check (qits-3347) are not wired here yet: each is a port of agents.Service.
func agentService(cfg config.Config, pool *db.Pool, life *lifecycle.Service, tokens *auth.ClientCredentials, log *slog.Logger) *agents.Service {
	a := agents.New(&agents.Service{
		Settings:     cfg.Agents,
		Domain:       cfg.Lifecycle.Domain,
		DB:           pool,
		Lifecycle:    life,
		Repositories: life.Repositories,
		Projects:     &agents.ProjectsClient{URL: cfg.Lifecycle.ProjectsURL, HTTP: httpx.NewClient(tokens)},
		Tokens: &lifecycle.TokenClient{IdpURL: auth.IdpURL(), ClientID: tokens.ClientID, ClientSecret: tokens.ClientSecret,
			HTTP: httpx.NewClient(nil), Patience: cfg.Lifecycle.CommissionPatience, Log: log},
		Log: log,
	})
	a.ActiveProcess = func(rowID int64) string { return life.Processes.ActiveFor(rowID) }
	life.Agents = a.Port()
	life.AgentActivity = a.AgentActivity
	return a
}
