package main

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/google/uuid"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
)

// agentService builds the agent machinery (qits-3344) over the lifecycle,
// qits-idp and qits-projects, and plugs it into the lifecycle: its port, its
// activity rollup. run wires the daemons and the bus in, and runs it.
// run wires the session restore (qits-3345), the Git mirror check (qits-3347)
// and the change hints; the waits (qits-3346) are not wired yet.
func agentService(cfg config.Config, pool *db.Pool, life *lifecycle.Service, tokens *auth.ClientCredentials, log *slog.Logger) *agents.Service {
	a := agents.New(&agents.Service{
		Settings:     cfg.Agents,
		Domain:       cfg.Lifecycle.Domain,
		DB:           pool,
		Lifecycle:    life,
		Repositories: life.Repositories,
		Projects:     &agents.ProjectsClient{URL: cfg.Lifecycle.ProjectsURL, GithostURL: cfg.Git.HostURL, HTTP: httpx.NewClient(tokens), Rows: store.New(pool)},
		Tokens: &lifecycle.TokenClient{IdpURL: auth.IdpURL(), ClientID: tokens.ClientID, ClientSecret: tokens.ClientSecret,
			HTTP: httpx.NewClient(nil), Patience: cfg.Lifecycle.CommissionPatience, Log: log},
		AgyTermsAccepted: life.AgyTermsAccepted,
		AgentConfigs:     life.AgentConfigurations,
		ImageVersion:     cfg.Lifecycle.ImageVersion,
		WorkerMemoryMb:   cfg.Lifecycle.WorkerContainerMemoryMb,
		Log:              log,
	})
	a.ActiveProcess = func(rowID int64) string { return life.Processes.ActiveFor(rowID) }
	if eq, ok := life.Egress.(agents.EgressQuotas); ok {
		a.EgressQuotas = eq
	}
	life.Agents = a.Port()
	life.AgentActivity = a.AgentActivity
	life.OnWorkerMemoryApplied = a.NotifyMemoryGrantApplied
	return a
}

// agentHints sends the agent machinery's change hints to the event streams'
// hub (qits-3347).
func agentHints(hub *events.Hub) func(repositoryID string, rowID int64, topic string) {
	return func(repositoryID string, rowID int64, topic string) {
		switch topic {
		case agents.TopicAgents:
			hub.AgentsChanged(repositoryID, rowID)
		case agents.TopicAgentActivity:
			hub.AgentActivityChanged(repositoryID, rowID)
		case agents.TopicRuntime:
			hub.RuntimeChanged(repositoryID, rowID)
		}
	}
}

// restoreChunkBytes is Java SessionRestore.CHUNK_BYTES.
const restoreChunkBytes = 1024 * 1024

// sessionRestore is the agents' Sessions port over the transcript store
// (qits-3345): a session a daemon lost is uploaded back to it.
type sessionRestore struct {
	store   *transcripthost.Store
	daemons *daemonhost.Client
}

func (r sessionRestore) Holds(_ context.Context, agentID uuid.UUID, sessionID string) bool {
	return transcripthost.Holds(r.store, agentID.String(), sessionID)
}

func (r sessionRestore) Restore(ctx context.Context, rowID int64, agentID uuid.UUID, sessionID string) (bool, string) {
	out := transcripthost.Restore(ctx, r.store, agentID.String(), sessionID,
		transcripthost.DaemonUpload(r.daemons, rowID, agentID), restoreChunkBytes)
	return out.Result == transcripthost.Restored, string(out.Result) + ": " + out.Detail
}

// mirrorBranches is the agents' Branches port over the Git mirrors
// (qits-3347), Java WorkspaceService.branchHoldsNothingBeyond: true when the
// git host lists its branches without this one, or when its tip there is reachable from the
// mirror's main after a refresh. ok = false whenever it cannot tell.
type mirrorBranches struct{ mirrors branches.Mirrors }

func (b mirrorBranches) HoldsNothingBeyond(ctx context.Context, repositoryID, branch, main string) (nothing, ok bool) {
	if strings.TrimSpace(branch) == "" || strings.HasPrefix(branch, "-") || strings.TrimSpace(main) == "" ||
		strings.HasPrefix(main, "-") || main == branch {
		return false, false
	}
	m, err := b.mirrors.Of(repositoryID)
	if err != nil {
		return false, false
	}
	tip, err := m.RemoteBranchSha(ctx, branch)
	if err != nil {
		return false, false
	}
	if tip == "" {
		// Gone only when the host lists the others: an empty list tells nothing (qits-4382).
		all, err := m.RemoteBranches(ctx)
		if err != nil || !slices.Contains(all, main) || slices.Contains(all, branch) {
			slog.Warn("a branch was not found, but the git host's branch list does not show it is gone; it is asked again",
				"repository", repositoryID, "branch", branch, "listed", len(all), "error", err)
			return false, false
		}
		return true, true
	}
	_ = m.RefreshNow(ctx) // a stale mirror can only answer false
	in, err := m.IsAncestor(ctx, tip, "refs/heads/"+main)
	if err != nil {
		return false, false
	}
	return in, true
}
