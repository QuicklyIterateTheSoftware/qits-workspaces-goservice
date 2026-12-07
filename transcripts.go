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
)

// transcriptHost builds the transcript store (qits-3345) and starts the ingest of the daemons'
// transcript chunks, which counts their usage. The returned stop ends the ingest and waits for
// it, before the databases close.
func transcriptHost(ctx context.Context, cfg config.Config, pool *db.Pool, bus lifecycle.Publisher,
	repos lifecycle.Repositories, daemons *daemonhost.Host) (*transcripthost.Store, func(), error) {
	st, err := transcripthost.NewStore(cfg.Sessions.TranscriptRoot)
	if err != nil {
		return nil, nil, err
	}
	log := logs.Logger("transcripthost")
	ingest := transcripthost.NewIngest(transcripthost.Ingest{
		Queries: store.New(pool), Store: st, Daemons: daemons.Registry, Log: log,
		Usage: &transcripthost.Recorder{DB: pool, Store: st, Bus: bus, Repositories: repos, Log: log},
	})
	daemons.Registry.Listen(ingest)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { ingest.Run(ctx); close(done) }()
	log.Info("transcript store", "root", st.Root())
	return st, func() { cancel(); <-done }, nil
}
