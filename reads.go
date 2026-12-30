package main

import (
	"context"
	"errors"
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
)

// hintsFor builds the event streams' hub (qits-3347) and hooks it to the
// lifecycle: a row's runtime moving and its technical processes beginning
// and ending. Call it before the lifecycle runs.
func hintsFor(life *lifecycle.Service) *events.Hub {
	hub := events.NewHub()
	life.OnChange = hub.RuntimeChanged
	life.Processes.OnChange = hub.ProcessChanged
	return hub
}

// useReads sets the routes of qits-3347 on d: branches through the git mirror,
// the reads, and the capture ingest. The daemons' change nudges reach the
// hub. The agent machinery (qits-3344) sets d.Branches.Kick and calls d.Hints.
func useReads(d *app.Deps, cfg config.Config, pool *db.Pool, tokens *auth.ClientCredentials, hub *events.Hub,
	life *lifecycle.Service, log *slog.Logger) error {
	gitmirror.CleanLegacyCache(cfg.Git.DataDir, cfg.Git.CacheDir, log)
	repos := life.Repositories
	mirrors, err := gitmirror.New(gitmirror.Options{
		Root: cfg.Git.CacheDir,
		Remotes: gitmirror.HostRemotes{BaseURL: cfg.Git.HostURL, Tokens: tokens,
			Lookup: func(ctx context.Context, repoID string) (string, string, error) {
				repo, found, err := repos.Find(ctx, repoID)
				if err == nil && !found {
					err = errors.New("qits-projects knows no such repository")
				}
				return repo.ProjectSlug, repo.Name, err
			}},
		NetworkTimeout: cfg.Git.NetworkTimeout,
		Freshness:      cfg.Git.Freshness,
		Causation:      func(ctx context.Context) string { return httpx.From(ctx).CausationID },
	})
	if err != nil {
		return err
	}
	d.Hints = hub
	d.Daemons.Registry.Listen(events.DaemonListener{Hub: hub})
	d.Branches = &branches.Service{DB: pool, Mirrors: mirrors, Repositories: repos, Bus: d.Bus,
		Identity: gitmirror.Identity{Name: cfg.Git.AuthorName, Email: cfg.Git.AuthorEmail}, Log: log}
	image := "qits/workspace"
	if cfg.Lifecycle.Domain != "" {
		image = "registry.qits." + cfg.Lifecycle.Domain + "/" + image
	}
	d.Reads = &readapi.Reads{DB: pool, Repositories: repos, ImageRepo: image, ImageVersion: cfg.Lifecycle.ImageVersion, Log: log}
	d.Capture = &capture.Ingest{Repositories: repos, Log: log,
		Filer: &capture.WorkFiler{URL: cfg.Lifecycle.ProjectsURL, HTTP: httpx.NewClient(tokens)}}
	return nil
}
