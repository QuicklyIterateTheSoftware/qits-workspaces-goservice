package main

import (
	"log/slog"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
)

// Antigravity's terms toggle is wired for both lifecycle and agents, also without nodes-control.
func TestAgyTermsToggleIsWired(t *testing.T) {
	cfg := config.Config{}
	cfg.Lifecycle.SystemURL = "http://qits-system.dev.internal:8080"
	tokens := &auth.ClientCredentials{}
	life, _, err := lifecycleService(cfg, nil, tokens, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if svc := agentService(cfg, nil, life, tokens, slog.New(slog.DiscardHandler)); life.AgyTermsAccepted == nil || svc.AgyTermsAccepted == nil {
		t.Error("AgyTermsAccepted is not wired")
	}
}
