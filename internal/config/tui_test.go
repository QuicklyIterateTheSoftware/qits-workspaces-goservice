package config

import (
	"strings"
	"testing"
	"time"
)

func TestTUIDefaultsAndOverrides(t *testing.T) {
	set(t)
	t.Setenv("QITS_WORKSPACES_TUI_BINARY", "")
	t.Setenv("QITS_WORKSPACES_TUI_MAX_SESSIONS", "")
	t.Setenv("QITS_WORKSPACES_TUI_SHUTDOWN_GRACE", "")

	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := TUI{Binary: "", MaxSessions: DefaultTUIMaxSessions, ShutdownGrace: DefaultTUIShutdownGrace}
	if c.TUI != want {
		t.Fatalf("defaults: %+v, want %+v", c.TUI, want)
	}

	t.Setenv("QITS_WORKSPACES_TUI_BINARY", "/opt/bin/qits")
	t.Setenv("QITS_WORKSPACES_TUI_MAX_SESSIONS", "24")
	t.Setenv("QITS_WORKSPACES_TUI_SHUTDOWN_GRACE", "5s")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.TUI.Binary != "/opt/bin/qits" || c.TUI.MaxSessions != 24 || c.TUI.ShutdownGrace != 5*time.Second {
		t.Fatalf("overrides: %+v", c.TUI)
	}

	for name, value := range map[string]string{
		"QITS_WORKSPACES_TUI_MAX_SESSIONS":   "0",
		"QITS_WORKSPACES_TUI_SHUTDOWN_GRACE": "bad",
	} {
		t.Run(name, func(t *testing.T) {
			set(t)
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%s: got %v", name, value, err)
			}
		})
	}
}
