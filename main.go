// Command qits-workspaces-goservice is qits-workspaces in Go (epic
// qits-3328): the Java qits-workspaces-service's API, with every workspace
// placed through a qits-system lease.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	"qits.wohlben.eu/qits-integrations-golib/tlsserve"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	internalcert "qits.wohlben.eu/qits-workspaces-goservice/internal/certificate"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/eventkeep"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/ingress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readableids"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

func main() { os.Exit(start(nil)) }

// start runs the service until SIGINT or SIGTERM and returns its exit code.
// listening, when set, is told the bound addresses.
func start(listening func(plain, secure net.Addr)) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, listening)
	stop()
	if err != nil {
		slog.Error("qits-workspaces-goservice stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the addresses the server listens on: plain, and TLS (nil
// without a certificate).
func run(ctx context.Context, listening func(plain, secure net.Addr)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
	if err != nil {
		return err
	}
	certificate, err := certificateFromEnv(cfg, tokens)
	if err != nil {
		return err
	}
	shutdown, err := telemetry.Setup(ctx, telemetry.Options{Tokens: tokens})
	switch {
	case errors.Is(err, telemetry.ErrNoEndpoint):
		shutdown = func(context.Context) error { return nil }
	case err != nil:
		return err
	}
	defer shutdown(context.Background())
	log := telemetry.Logger("qits-workspaces-goservice")
	slog.SetDefault(log)

	pool, err := db.OpenFromEnv(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	pool.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		return err
	}

	esCfg, err := db.ConfigFromPrefix("QITS_RESOURCE_EVENTSTREAM")
	if err != nil {
		return err
	}
	esdb, err := db.Open(ctx, esCfg)
	if err != nil {
		return err
	}
	defer esdb.Close()
	esdb.Patience = cfg.DBRetryDeadline
	if _, err := db.Migrate(ctx, esdb, eventstream.Migrations, db.MigrateOptions{}); err != nil {
		return err
	}
	anchors := trustAnchors(ctx, tokens)
	life, signInSvc, err := lifecycleService(cfg, pool, tokens, anchors, log)
	if err != nil {
		return err
	}
	defer signInSvc.Close(context.Background())
	hints := hintsFor(life)
	agentsSvc := agentService(cfg, pool, life, tokens, telemetry.Logger("agents"))
	agentsSvc.OnChange = agentHints(hints)
	declared := waitsService(cfg, pool, tokens, hints, life, agentsSvc, log)
	pages := feed.New(ctx, log)
	life.Feed, agentsSvc.Feed, declared.Feed = pages, pages, pages
	renames := &readableids.Renames{DB: pool, Repositories: life.Repositories}
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        telemetry.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     certificateListener(append(append(life.Listeners(), agentsSvc.Listeners()...), declared.Listener(), renames.Listener()), certificate),
	})
	if err != nil {
		return err
	}
	// Every publisher goes through kept, which says how long each event is kept (qits-5391).
	kept := eventkeep.Bus{Inner: bus}
	life.Bus = kept
	agentsSvc.Bus = kept
	go bus.Run(ctx)
	// The sweeps stop with the service, and before the databases close.
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	sweeps := make(chan struct{})
	declared.Bus = kept
	go func() { life.Run(sweepCtx); close(sweeps) }()
	defer func() { stopSweeps(); <-sweeps; agentsSvc.Wait() }()

	validator := auth.NewValidator()
	normalizer := &auth.Normalizer{Validator: validator, Client: tokens, Log: log}
	var tuiWait sync.WaitGroup
	defer tuiWait.Wait()
	d := &app.Deps{
		Config:       cfg,
		DB:           pool,
		Auth:         validator,
		Bus:          kept,
		Log:          log,
		ShutdownCtx:  ctx,
		TUIWait:      &tuiWait,
		TokenCheck:   normalizer.Check,
		TrustAnchors: anchors,
	}
	d.Daemons = daemonhost.New(pool, cfg.DaemonAPIToken, telemetry.Logger("daemonhost"))
	life.UseDaemons(d.Daemons)
	d.Lifecycle = life
	d.SignIn = signInSvc
	agentsSvc.Daemon = agents.DaemonHost{Host: d.Daemons}
	agentsSvc.TellDaemon = d.Daemons.Registry.Send
	d.Daemons.Registry.Listen(agentsSvc.Listener())
	d.Agents = agentsSvc
	d.Feed = pages
	if err := useReads(d, cfg, pool, tokens, hints, life, log); err != nil {
		return err
	}
	transcripts, stopIngest, err := transcriptHost(ctx, cfg, pool, d.Daemons)
	if err != nil {
		return err
	}
	defer stopIngest()
	d.Transcripts = transcripts
	memory, stopMemory := projectMemory(ctx, pool, life.Repositories, d.Daemons)
	defer stopMemory()
	d.Waits = declared
	d.Branches.Feed = pages
	d.Branches.Kick, d.Branches.StillWorks, d.Branches.HoldsOpenItem = agentsSvc.Kick, agentsSvc.StillWorks, agentsSvc.HoldsOpenItem
	agentsSvc.Branches = mirrorBranches{mirrors: d.Branches.Mirrors}
	agentsSvc.Sessions = sessionRestore{store: transcripts, daemons: d.Daemons.Client}
	agentsSvc.Handovers = newTranscriptHandovers(pool, transcripts)
	agentsSvc.HandoverSettle = 5 * time.Second
	agentsSvc.Memory = memory
	life.BeforeEnd = memory.BeforeEnd
	agentsSvc.Run(sweepCtx)

	// The readable ids beside the stored UUIDs (qits-4935), until the database closes.
	fillCtx, stopFill := context.WithCancel(ctx)
	filled := make(chan struct{})
	filler := &readableids.Filler{DB: pool, Projects: agentsSvc.Projects, Repositories: life.Repositories, Log: telemetry.Logger("readableids")}
	go func() { filler.Run(fillCtx); close(filled) }()
	defer func() { stopFill(); <-filled }()

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)
	if certificate != nil {
		probes.AddReadiness("public-certificate", func(context.Context) error {
			if !certificate.Ready() {
				return errors.New("no public certificate yet")
			}
			return nil
		})
	}

	handler := ingress.Wrap(server.New(d, &probes), ingressOptions(cfg, certificate, normalizer))
	plain, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	opts := tlsserve.Options{
		PlainListener: plain,
		Log:           log,
		// The drain the service had before tlsserve.
		Linger: 30 * time.Second,
		// Without a certificate the service stops as it did before: no
		// delay. With one, tlsserve's 5 s, so pooled clients move on.
		ShutdownDelay: -1,
	}
	var secure net.Addr
	if certificate != nil {
		tl, err := net.Listen("tcp", cfg.TLSAddr)
		if err != nil {
			plain.Close()
			return err
		}
		opts.Source, opts.TLSListener, opts.ShutdownDelay, secure = certificate, tl, 0, tl.Addr()
	}
	log.Info("qits-workspaces-goservice listening", "addr", plain.Addr().String(), "tls", secure != nil,
		"gate", certificate != nil && cfg.Ingress.Gate)
	if listening != nil {
		listening(plain.Addr(), secure)
	}
	return tlsserve.Serve(ctx, handler, opts)
}

// certificateFromEnv holds the certificate in memory (qits-3258): the one
// the deployer hands over for `tls: wildcard` (QITS_TLS_CERT_FILE,
// QITS_TLS_KEY_FILE), then each new one from qits-certificates, fetched with
// the service's bearer. Nil: no file named, or direct ingress turned off with
// QITS_INGRESS_TLS_ENABLED=false. One file without the other, or a pair that
// does not load, refuses to start; the files alone are enough to start.
func certificateFromEnv(cfg config.Config, tokens tlscert.TokenSource) (*tlscert.Holder, error) {
	if !cfg.Ingress.TLS {
		return nil, nil
	}
	return internalcert.FromEnv(tlscert.Options{Tokens: tokens})
}

// certificateListener adds the holder's listener to the durable listeners
// when there is a certificate.
func certificateListener(listeners []eventstream.Listener, certificate *tlscert.Holder) []eventstream.Listener {
	if certificate == nil {
		return listeners
	}
	return append(listeners, internalcert.Listener(certificate))
}

// ingressOptions: with a certificate, the gate (unless turned off) and CORS
// (unless turned off); without one, nothing, as before qits-3260.
func ingressOptions(cfg config.Config, certificate *tlscert.Holder, normalizer *auth.Normalizer) ingress.Options {
	if certificate == nil {
		return ingress.Options{}
	}
	o := ingress.Options{CORS: cfg.Ingress.CORS}
	if cfg.Ingress.Gate {
		o.Gate = normalizer
	}
	return o
}

// Publisher names this service on every event it publishes: its application
// name, fixed.
const Publisher = "qits-workspaces-goservice"
