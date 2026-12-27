package main

import (
	"log/slog"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
)

// The toggle is asked for the containers' tokens and for the agents', also without nodes-control (qits-5404).
func TestTheProjectClaimsToggleIsAskedForEveryToken(t *testing.T) {
	cfg := config.Config{}
	cfg.Lifecycle.SystemURL = "http://qits-system.dev.internal:8080"
	tokens := &auth.ClientCredentials{}
	life, err := lifecycleService(cfg, nil, tokens, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if svc := agentService(cfg, nil, life, tokens, slog.New(slog.DiscardHandler)); life.WithoutProject == nil || svc.WithoutProject == nil {
		t.Error("a mint does not ask")
	}
}
