package main

import (
	"context"
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
	"qits.wohlben.eu/qits-integrations-golib/trust"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// lifecycleService builds the workspace lifecycle (qits-3341) over
// qits-system, nodes-control, qits-idp and the githost's repository rows. run wires the daemons in
// (UseDaemons); agentService plugs the agent machinery (qits-3344) in.
func lifecycleService(cfg config.Config, pool *db.Pool, tokens *auth.ClientCredentials, anchors func() string, log *slog.Logger) (*lifecycle.Service, *signin.Service, error) {
	l, err := leases.New(leases.Options{URL: cfg.Lifecycle.SystemURL, Tokens: tokens})
	if err != nil {
		return nil, nil, err
	}
	projects := &agents.ProjectsClient{URL: cfg.Lifecycle.ProjectsURL, GithostURL: cfg.Git.HostURL, HTTP: httpx.NewClient(tokens), Rows: store.New(pool)}
	egressClient := egress.New(cfg.Lifecycle.EgressURL, tokens)
	loginIssues := signin.NewLoginIssues(store.New(pool), signin.LoginIssuesConfig{
		Enabled:       cfg.Lifecycle.LoginIssuesEnabled,
		ProjectSlug:   cfg.Lifecycle.LoginIssuesProjectSlug,
		Confirm:       cfg.Lifecycle.LoginIssuesConfirm,
		ExpiryWarning: cfg.Lifecycle.LoginIssuesExpiryWarning,
	}, projects, egressClient, log)
	targets := &lifecycle.TargetVolumeClient{URL: cfg.Lifecycle.SystemURL, HTTP: httpx.NewClient(tokens)}
	svc := &lifecycle.Service{
		Settings: cfg.Lifecycle,
		DB:       pool,
		Leases:   l,
		// The lease targets' part of the desk's capacity (qits-5341).
		SlotCapacity: l,
		TargetNames:  targets,
		Tokens: &lifecycle.TokenClient{IdpURL: auth.IdpURL(), ClientID: tokens.ClientID, ClientSecret: tokens.ClientSecret,
			HTTP: httpx.NewClient(nil), Patience: cfg.Lifecycle.CommissionPatience, Log: log},
		Repositories:        &lifecycle.RepositoryClient{URL: cfg.Git.HostURL, HTTP: httpx.NewClient(tokens), ProjectID: projects.ProjectID},
		AgentConfigurations: &lifecycle.AgentConfigurationClient{URL: cfg.Lifecycle.ProjectsURL, HTTP: httpx.NewClient(tokens), Patience: cfg.Lifecycle.AgentConfigurationPatience},
		TrustAnchors:        anchors,
		Egress:              egressClient,
		LoginIssues:         loginIssues,
		Log:                 log,
	}
	if asked, err := toggles.New(lifecycle.AgyTermsOptions(tokens)); err != nil {
		log.Warn("qits-toggles cannot be asked; Antigravity's terms count as not accepted", "error", err)
	} else {
		svc.AgyTermsAccepted = lifecycle.AgyTermsAccepted(asked, log)
	}
	var nc *nodescontrol.Client
	if cfg.Lifecycle.NodesURL != "" {
		// The second home of a workspace's container (qits-5341).
		nc = nodescontrol.New(cfg.Lifecycle.NodesURL, tokens)
		svc.Containers = nc
		svc.Subject = tokens.ClientID // idp's subject of a service's token
		svc.CredentialVolumes, svc.TargetReserves = targets, targets
		svc.FillProjects, svc.ProjectID = projects.FillProjects, projects.ProjectID
		svc.Issues = projects
		if asked, err := toggles.New(lifecycle.ToggleOptions(tokens)); err != nil {
			log.Warn("qits-toggles cannot be asked; no workspace is filled from the mirror", "error", err)
		} else {
			svc.FillFromMirror = lifecycle.FillsFromMirror(asked)
		}
	}
	life := lifecycle.New(svc)
	signInSvc := &signin.Service{
		Egress:        egressClient,
		Containers:    nc,
		Placement:     store.New(pool),
		TrustAnchors:  anchors,
		Domain:        cfg.Lifecycle.Domain,
		DaemonHost:    cfg.Lifecycle.DaemonHost,
		Image:         "registry.qits." + cfg.Lifecycle.Domain + "/qits/workspace:" + cfg.Lifecycle.ImageVersion,
		MemoryMb:      cfg.Lifecycle.SignInMemoryMb,
		ExpiryWarning: cfg.Lifecycle.LoginIssuesExpiryWarning,
		OnLoginStored: life.ReconcileLogins,
		Log:           log,
	}
	life.KeepContainer = signInSvc.KeepContainer
	life.CleanupSignIns = signInSvc.CleanupOrphans
	return life, signInSvc, nil
}

// trustAnchors polls the platform CA bundle from qits-certificates until ctx
// ends, as the Java service's qits-trust-core does, and answers the bundle
// held now. Without an anchors address (QITS_TRUST_ANCHORS_URL or QITS_DOMAIN)
// it answers "", and leases go without QITS_TRUST_ANCHORS.
func trustAnchors(ctx context.Context, tokens trust.TokenSource) func() string {
	if trust.AnchorsURL() == "" {
		return func() string { return "" }
	}
	a := trust.NewAnchors("", tokens)
	go a.Run(ctx, 0, 0)
	return func() string { return string(a.PEM()) }
}
