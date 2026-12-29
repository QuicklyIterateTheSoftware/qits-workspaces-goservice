package config

import (
	"strings"
	"testing"
)

func TestWorkerMemoryScalingSettings(t *testing.T) {
	set(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Lifecycle.WorkerContainerMemoryMb != 10240 {
		t.Fatalf("WorkerContainerMemoryMb = %d, want 10240", c.Lifecycle.WorkerContainerMemoryMb)
	}
	if c.Lifecycle.WorkerContainerMemoryFloorMb != 4096 {
		t.Fatalf("WorkerContainerMemoryFloorMb = %d, want 4096", c.Lifecycle.WorkerContainerMemoryFloorMb)
	}
	if c.Lifecycle.WorkerContainerMemoryStepMb != 1024 {
		t.Fatalf("WorkerContainerMemoryStepMb = %d, want 1024", c.Lifecycle.WorkerContainerMemoryStepMb)
	}

	// Custom valid settings.
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_MB", "8192")
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB", "3072")
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB", "512")
	c, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Lifecycle.WorkerContainerMemoryFloorMb != 3072 || c.Lifecycle.WorkerContainerMemoryStepMb != 512 {
		t.Fatalf("got floor=%d step=%d", c.Lifecycle.WorkerContainerMemoryFloorMb, c.Lifecycle.WorkerContainerMemoryStepMb)
	}

	// Invalid: floor <= 0.
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB") {
		t.Fatalf("floor=0: got %v", err)
	}

	// Invalid: step <= 0.
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB", "3072")
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB", "0")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB") {
		t.Fatalf("step=0: got %v", err)
	}

	// Invalid: floor > WorkerContainerMemoryMb.
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_STEP_MB", "512")
	t.Setenv("QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB", "9216")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_WORKSPACES_WORKER_CONTAINER_MEMORY_FLOOR_MB") {
		t.Fatalf("floor>full: got %v", err)
	}
}
