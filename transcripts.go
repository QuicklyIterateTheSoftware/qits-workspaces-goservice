package main

import (
	"context"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/logs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// transcriptHost builds the transcript store (qits-3345) and starts the ingest of the daemons'
// transcript chunks, which counts their usage. The returned stop ends the ingest and waits for
// it, before the databases close. twins name the usage events' project by its slug and the work
// item by its qualified id (qits-3499): without them AgentUsageRecorded went out with the UUID.
func transcriptHost(ctx context.Context, cfg config.Config, pool *db.Pool, bus lifecycle.Publisher,
	repos lifecycle.Repositories, twins transcripthost.Twins, daemons *daemonhost.Host) (*transcripthost.Store, func(), error) {
	st, err := transcripthost.NewStore(cfg.Sessions.TranscriptRoot)
	if err != nil {
		return nil, nil, err
	}
	log := logs.Logger("transcripthost")
	ingest := transcripthost.NewIngest(transcripthost.Ingest{
		Queries: store.New(pool), Store: st, Daemons: daemons.Registry, Log: log,
		Usage: &transcripthost.Recorder{DB: pool, Store: st, Bus: bus, Repositories: repos, Twins: twins, Log: log},
	})
	daemons.Registry.Listen(ingest)
	ctx, cancel := context.WithCancel(ctx)
	done, held := make(chan struct{}), make(chan struct{})
	go func() { ingest.Run(ctx); close(done) }()
	// The tokens stored before qits-4720 are masked once, in the background: readiness does not
	// wait for it, and a marker in the root makes later starts skip it.
	// Then the transcripts that have no numbers yet get them, slowly (qits-5544).
	go func() {
		defer close(held)
		if _, err := st.RedactHeld(ctx, log); err != nil && ctx.Err() == nil {
			log.Warn("could not mask the platform tokens in the stored transcripts", "error", err)
		}
		if err := st.CountHeld(ctx, log); err != nil && ctx.Err() == nil {
			log.Warn("could not count the stored transcripts", "error", err)
		}
	}()
	log.Info("transcript store", "root", st.Root())
	return st, func() { cancel(); <-done; <-held }, nil
}

// The usage events' twins are the waits' projects client (qits-3499).
var _ transcripthost.Twins = (*waits.ProjectsClient)(nil)
