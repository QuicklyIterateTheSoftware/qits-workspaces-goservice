package main

import (
	"context"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/logs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/projectmemory"
)

// projectMemory builds the sync of the projects' memory files (qits-5408) and starts the one that follows
// the daemons' nudges. The returned stop ends that and waits for it, before the databases close.
func projectMemory(ctx context.Context, pool *db.Pool, repos lifecycle.Repositories, daemons *daemonhost.Host) (*projectmemory.Service, func()) {
	memory := projectmemory.New(&projectmemory.Service{DB: pool, Daemon: daemons.Client, Repositories: repos,
		Log: logs.Logger("projectmemory")})
	nudges := memory.Nudges()
	daemons.Registry.Listen(nudges)
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { nudges.Run(ctx); close(done) }()
	return memory, func() { cancel(); <-done }
}

var _ agents.Memory = (*projectmemory.Service)(nil)
