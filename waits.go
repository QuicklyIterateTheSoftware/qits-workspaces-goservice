package main

import (
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// waitsService builds the declared waits (qits-3346) over qits-projects,
// qits-ci and qits-events. run sets its Bus and runs its sweep. The agent
// machinery (qits-3344) is not wired yet: an agent's closed wait is stored as
// its pending turn, and no scheduler is kicked to say it.
func waitsService(cfg config.Config, pool *db.Pool, tokens *auth.ClientCredentials, hub *events.Hub,
	life *lifecycle.Service, log *slog.Logger) *waits.Service {
	client := httpx.NewClient(tokens)
	projects := &waits.ProjectsClient{URL: cfg.Lifecycle.ProjectsURL, HTTP: client}
	s := cfg.Waits
	return waits.New(&waits.Service{
		DB:           pool,
		Hints:        hub,
		Repositories: life.Repositories,
		Reporter:     projects,
		WorkItems:    projects,
		Twins:        projects,
		Resolver: &waits.HTTPResolver{ProjectsURL: cfg.Lifecycle.ProjectsURL, CIURL: s.CIURL, HTTP: client,
			OverdueFactor: s.RunOverdueFactor, OverdueGrace: s.RunOverdueGrace, UnpredictedAfter: s.RunUnpredictedAfter},
		Recent: &waits.EventsLog{URL: s.EventsURL, HTTP: client},
		Settings: waits.Settings{Lookback: s.Lookback, SubjectRetryEvery: s.SubjectRetryEvery,
			FieldWitnessWindow: s.FieldWitnessWindow, SweepInterval: waits.DefaultSettings.SweepInterval},
		Log: log,
	})
}
