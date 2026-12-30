package main

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

// transcriptHost builds the transcript store (qits-3345) and starts the ingest of the daemons'
// transcript chunks, which counts their usage. The returned stop ends the ingest and waits for
// it, before the databases close.
func transcriptHost(ctx context.Context, cfg config.Config, pool *db.Pool, daemons *daemonhost.Host) (*transcripthost.Store, func(), error) {
	st, err := transcripthost.NewStore(cfg.Sessions.TranscriptRoot)
	if err != nil {
		return nil, nil, err
	}
	log := telemetry.Logger("transcripthost")
	ingest := transcripthost.NewIngest(transcripthost.Ingest{
		Queries: store.New(pool), Store: st, Daemons: daemons.Registry, Log: log,
		Usage: &transcripthost.Recorder{DB: pool, Store: st},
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

// transcriptHandovers reads an agent's final assistant message from the transcript store (qits-5989).
type transcriptHandovers struct {
	reads transcripthost.Reads
}

func newTranscriptHandovers(pool *db.Pool, st *transcripthost.Store) transcriptHandovers {
	return transcriptHandovers{reads: transcripthost.Reads{Queries: store.New(pool), Store: st}}
}

func (h transcriptHandovers) LastAnswer(ctx context.Context, agentID uuid.UUID, sessionID string) (string, error) {
	archive, err := h.reads.AgentArchive(ctx, agentID)
	if err != nil {
		return "", err
	}
	if sessionID != "" {
		ans, err := archive.LastAnswer(ctx, sessionID)
		if err != nil {
			return "", err
		}
		if ans.Text != nil && strings.TrimSpace(*ans.Text) != "" {
			return *ans.Text, nil
		}
	}
	sessions, err := archive.Sessions(ctx)
	if err != nil || len(sessions) == 0 {
		return "", err
	}
	ans, err := archive.LastAnswer(ctx, sessions[len(sessions)-1].SessionID)
	if err != nil || ans.Text == nil {
		return "", err
	}
	return *ans.Text, nil
}
