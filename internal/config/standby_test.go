package config

import (
	"strings"
	"testing"
	"time"
)

func TestStandbySettings(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Lifecycle.StandbyEnabled {
		t.Fatalf("StandbyEnabled = false, want true")
	}
	if c.Lifecycle.StandbyContainerMemoryMb != 1024 {
		t.Fatalf("StandbyContainerMemoryMb = %d, want 1024", c.Lifecycle.StandbyContainerMemoryMb)
	}
	if c.Lifecycle.StandbyReconcile != 30*time.Second {
		t.Fatalf("StandbyReconcile = %v, want 30s", c.Lifecycle.StandbyReconcile)
	}

	// Custom valid settings.
	t.Setenv("QITS_WORKSPACES_STANDBY_ENABLED", "false")
	t.Setenv("QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB", "512")
	t.Setenv("QITS_WORKSPACES_STANDBY_RECONCILE_INTERVAL", "1m")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Lifecycle.StandbyEnabled || c.Lifecycle.StandbyContainerMemoryMb != 512 || c.Lifecycle.StandbyReconcile != time.Minute {
		t.Fatalf("got enabled=%v mem=%d interval=%v", c.Lifecycle.StandbyEnabled, c.Lifecycle.StandbyContainerMemoryMb, c.Lifecycle.StandbyReconcile)
	}

	// Invalid: non-boolean StandbyEnabled.
	t.Setenv("QITS_WORKSPACES_STANDBY_ENABLED", "maybe")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_STANDBY_ENABLED") {
		t.Fatalf("enabled=maybe: got %v", err)
	}
	t.Setenv("QITS_WORKSPACES_STANDBY_ENABLED", "true")

	// Invalid: below minimum (256 MiB).
	t.Setenv("QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB", "128")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB") {
		t.Fatalf("mem=128: got %v", err)
	}

	// Invalid: above maximum (1048576 MiB).
	t.Setenv("QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB", "1048577")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB") {
		t.Fatalf("mem=1048577: got %v", err)
	}

	// Invalid: exceeds ContainerMemoryMb (6144).
	t.Setenv("QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB", "8192")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB") {
		t.Fatalf("mem>container: got %v", err)
	}

	// Invalid: bad duration.
	t.Setenv("QITS_WORKSPACES_STANDBY_CONTAINER_MEMORY_MB", "1024")
	t.Setenv("QITS_WORKSPACES_STANDBY_RECONCILE_INTERVAL", "0s")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_STANDBY_RECONCILE_INTERVAL") {
		t.Fatalf("interval=0s: got %v", err)
	}
}
