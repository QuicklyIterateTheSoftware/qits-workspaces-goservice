package nodescontrol_test

import (
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

func TestContainerInForceMemoryMb(t *testing.T) {
	cNil := nodescontrol.Container{MemoryMb: 6144}
	if mb, ok := cNil.InForceMemoryMb(); ok || mb != 0 {
		t.Fatalf("nil MemoryInForce: got (%d, %v), want (0, false)", mb, ok)
	}
	if eff := cNil.EffectiveMemoryMb(); eff != 6144 {
		t.Fatalf("nil MemoryInForce EffectiveMemoryMb: got %d, want 6144", eff)
	}

	cZero := nodescontrol.Container{MemoryMb: 6144, MemoryInForce: &nodescontrol.MemoryInForce{MemoryMb: 0}}
	if mb, ok := cZero.InForceMemoryMb(); ok || mb != 0 {
		t.Fatalf("zero MemoryInForce: got (%d, %v), want (0, false)", mb, ok)
	}

	cSet := nodescontrol.Container{MemoryMb: 6144, MemoryInForce: &nodescontrol.MemoryInForce{MemoryMb: 4096, Change: 1}}
	if mb, ok := cSet.InForceMemoryMb(); !ok || mb != 4096 {
		t.Fatalf("set MemoryInForce: got (%d, %v), want (4096, true)", mb, ok)
	}
	if eff := cSet.EffectiveMemoryMb(); eff != 4096 {
		t.Fatalf("set MemoryInForce EffectiveMemoryMb: got %d, want 4096", eff)
	}
}
