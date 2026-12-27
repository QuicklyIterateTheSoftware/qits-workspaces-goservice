package main

import (
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// waitsService builds the declared waits (qits-3346) over qits-projects,
// qits-ci and qits-events, and hands it to the agent machinery (qits-3344):
// the scheduler's pass runs its sweep and lookups, and an agent's closed wait
// kicks the scheduler, which says the stored turn. run sets its Bus.
func waitsService(cfg config.Config, pool *db.Pool, tokens *auth.ClientCredentials, hub *events.Hub,
	life *lifecycle.Service, scheduler *agents.Service, log *slog.Logger) *waits.Service {
	client := httpx.NewClient(tokens)
	projects := &waits.ProjectsClient{URL: cfg.Lifecycle.ProjectsURL, HTTP: client,
		Slug: scheduler.ProjectSlugOrID, ProjectID: scheduler.Projects.ProjectID}
	s := cfg.Waits
	w := waits.New(&waits.Service{
		DB:           pool,
		Agents:       scheduler,
		Hints:        hub,
		Repositories: life.Repositories,
		Reporter:     projects,
		WorkItems:    projects,
		Lifecycles:   projects,
		Twins:        projects,
		ProjectSlug:  scheduler.Projects.ProjectSlug,
		ProjectID:    scheduler.Projects.ProjectID,
		Resolver: &waits.HTTPResolver{ProjectsURL: cfg.Lifecycle.ProjectsURL, ReleaseURL: cfg.Lifecycle.ReleaseURL, HTTP: client,
			OverdueFactor: s.RunOverdueFactor, OverdueGrace: s.RunOverdueGrace, UnpredictedAfter: s.RunUnpredictedAfter},
		Recent: &waits.EventsLog{URL: s.EventsURL, HTTP: client},
		Settings: waits.Settings{Lookback: s.Lookback, SubjectRetryEvery: s.SubjectRetryEvery,
			FieldWitnessWindow: s.FieldWitnessWindow, SweepInterval: waits.DefaultSettings.SweepInterval},
		Log: log,
	})
	scheduler.Waits = w
	return w
}

// The waits and the agent scheduler fit each other's ports.
var (
	_ agents.Waits = (*waits.Service)(nil)
	_ waits.Agents = (*agents.Service)(nil)
)
