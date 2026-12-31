package lifecycle_test

import (
	"context"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// BeforeEnd runs once before a container is stopped, deleted or released, while the row is ACTIVE and its
// container lives, and only for a connected daemon (qits-5408).
func TestBeforeEndRunsWhileTheContainerLives(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"stop":     func(e *lt.Env, id int64) error { return e.Service.Stop(ctx, id, "alice") },
		"delete":   func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"recreate": func(e *lt.Env, id int64) error { _, err := e.Service.Recreate(ctx, id, "", "alice"); return err },
		"discard":  func(e *lt.Env, id int64) error { return e.Service.Discard(ctx, id, "") },
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			cid := w.ContainerID.String()
			calls := 0
			e.Service.BeforeEnd = func(_ context.Context, id int64) {
				calls++
				var touched bool
				e.Nodes.Snapshot(func(n *lt.NodesControl) {
					touched = slices.Contains(n.Stops, cid) || slices.Contains(n.GiveUps, cid)
				})
				if got := row(t, e, id); id != w.ID || got.Status != apigen.WorkspaceStatusActive.String() ||
					got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || touched {
					t.Errorf("it ran too late: %+v", got)
				}
			}
			if err := end(e, w.ID); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Errorf("%d calls", calls)
			}
			var ended bool
			e.Nodes.Snapshot(func(n *lt.NodesControl) {
				ended = slices.Contains(n.Stops, cid) || slices.Contains(n.GiveUps, cid)
			})
			if !ended {
				t.Errorf("container %s was not stopped or given up", cid)
			}
		})
	}
	e := onNodes(t, lt.NodeNas)
	e.Service.BeforeEnd = func(context.Context, int64) { t.Error("it ran without a daemon") }
	if err := e.Service.Stop(ctx, slot(t, e).ID, "alice"); err != nil {
		t.Fatal(err)
	}
}
