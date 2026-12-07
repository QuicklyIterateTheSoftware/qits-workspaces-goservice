package main

import (
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// lifecycleService builds the workspace lifecycle (qits-3341) over
// qits-system, qits-idp and qits-projects. The daemon registry (qits-3342)
// and the agent machinery (qits-3344) are not wired yet: no daemon reads as
// connected, and no agent is told anything.
func lifecycleService(cfg config.Config, pool *db.Pool, tokens *auth.ClientCredentials, log *slog.Logger) (*lifecycle.Service, error) {
	l, err := leases.New(leases.Options{URL: cfg.Lifecycle.SystemURL, Tokens: tokens})
	if err != nil {
		return nil, err
	}
	return lifecycle.New(&lifecycle.Service{
		Settings: cfg.Lifecycle,
		DB:       pool,
		Leases:   l,
		Tokens: &lifecycle.TokenClient{IdpURL: auth.IdpURL(), ClientID: tokens.ClientID, ClientSecret: tokens.ClientSecret,
			HTTP: httpx.NewClient(nil), Patience: cfg.Lifecycle.CommissionPatience, Log: log},
		Repositories: &lifecycle.RepositoryClient{URL: cfg.Lifecycle.ProjectsURL, HTTP: httpx.NewClient(tokens)},
		Log:          log,
	}), nil
}
