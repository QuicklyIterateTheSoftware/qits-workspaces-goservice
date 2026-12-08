// Command qits-workspaces-goservice is qits-workspaces in Go (epic
// qits-3328): the Java qits-workspaces-service's API, with every workspace
// placed through a qits-system lease.
//
// This is the skeleton (qits-3339): it starts, migrates its databases,
// checks every caller's roles as the Java service does, and answers 501 on
// each route until the route's task lands.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/drain"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/logs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

func main() { os.Exit(start()) }

// start runs the service until SIGINT or SIGTERM and returns its exit code.
func start() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, nil)
	stop()
	if err != nil {
		slog.Error("qits-workspaces-goservice stopped", "error", err)
		return 1
	}
	return 0
}

// run serves until ctx ends, configured from the environment. listening,
// when set, is told the address the server listens on.
func run(ctx context.Context, listening func(net.Addr)) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	tokens, err := auth.FromEnv()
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
	log := logs.Logger("qits-workspaces-goservice")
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
	life, err := lifecycleService(cfg, pool, tokens, trustAnchors(ctx, tokens), log)
	if err != nil {
		return err
	}
	hints := hintsFor(life)
	agentsSvc := agentService(cfg, pool, life, tokens, logs.Logger("agents"))
	agentsSvc.OnChange = agentHints(hints)
	declared := waitsService(cfg, pool, tokens, hints, life, agentsSvc, log)
	bus, err := eventstream.New(eventstream.Options{
		Tokens:        tokens,
		Client:        httpx.NewClient(nil),
		DB:            esdb,
		Causation:     func(ctx context.Context) string { return httpx.From(ctx).CausationID },
		WithCausation: httpx.WithCausation,
		OnBehalfOf:    func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
		Logger:        logs.Logger("eventstream"),
		Publisher:     Publisher,
		Listeners:     append(append(life.Listeners(), agentsSvc.Listeners()...), declared.Listener()),
	})
	if err != nil {
		return err
	}
	life.Bus = bus
	agentsSvc.Bus = bus
	go bus.Run(ctx)
	// The sweeps stop with the service, and before the databases close.
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	sweeps := make(chan struct{})
	declared.Bus = bus
	go func() { life.Run(sweepCtx); close(sweeps) }()
	defer func() { stopSweeps(); <-sweeps; agentsSvc.Wait() }()

	d := &app.Deps{
		Config: cfg,
		DB:     pool,
		Auth:   auth.NewValidator(),
		Bus:    bus,
		Log:    log,
	}
	d.Daemons = daemonhost.New(pool, cfg.DaemonAPIToken, logs.Logger("daemonhost"))
	life.UseDaemons(d.Daemons)
	d.Lifecycle = life
	agentsSvc.Daemon = agents.DaemonHost{Host: d.Daemons}
	d.Daemons.Registry.Listen(agentsSvc.Listener())
	d.Agents = agentsSvc
	if err := useReads(d, cfg, pool, tokens, hints, life, log); err != nil {
		return err
	}
	transcripts, stopIngest, err := transcriptHost(ctx, cfg, pool, bus, life.Repositories, declared.Twins, d.Daemons)
	if err != nil {
		return err
	}
	defer stopIngest()
	d.Transcripts = transcripts
	d.Waits = declared
	d.Branches.Kick = agentsSvc.Kick
	agentsSvc.Branches = mirrorBranches{mirrors: d.Branches.Mirrors}
	agentsSvc.Sessions = sessionRestore{store: transcripts, daemons: d.Daemons.Client}
	agentsSvc.Run(sweepCtx)

	// The drain in front of the Java service (qits-3350, temporary): off without
	// QITS_WORKSPACES_JAVA_URL.
	if d.Drain, err = drain.FromEnv(drain.Options{Tokens: tokens, DB: pool, Log: logs.Logger("drain"),
		Processes: func(id string) bool { _, ok := life.Processes.Find(id); return ok },
		Nonces:    d.Daemons.Tunnels.Holds}); err != nil {
		return err
	}

	var probes health.Registry
	probes.AddReadiness("database", pool.Ping)
	probes.AddReadiness("eventstream database", esdb.Ping)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.New(d, &probes, api.Tables...),
		ReadHeaderTimeout: 30 * time.Second,
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(ln) }()
	log.Info("qits-workspaces-goservice listening", "addr", cfg.Addr)
	if listening != nil {
		listening(ln.Addr())
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(stopCtx)
}

// Publisher names this service on every event it publishes: its application
// name, fixed, so the Java and the Go service's events can be told apart
// while both run.
const Publisher = "qits-workspaces-goservice"
