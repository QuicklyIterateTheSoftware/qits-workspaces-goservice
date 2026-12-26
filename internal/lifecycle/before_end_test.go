package lifecycle_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// BeforeEnd runs once before a container is stopped, deleted or released, while the row is ACTIVE and its
// lease lives, and only for a connected daemon (qits-5408).
func TestBeforeEndRunsWhileTheContainerLives(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"stop":     func(e *lt.Env, id int64) error { return e.Service.Stop(ctx, id, "alice") },
		"delete":   func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"recreate": func(e *lt.Env, id int64) error { _, err := e.Service.Recreate(ctx, id, "", "alice"); return err },
		"discard":  func(e *lt.Env, id int64) error { return e.Service.Discard(ctx, id, "") },
	} {
		t.Run(name, func(t *testing.T) {
			e := lt.New(t, "")
			w, l := started(t, e)
			e.System.Ending = 0
			calls := 0
			e.Service.BeforeEnd = func(_ context.Context, id int64) {
				calls++
				if got := row(t, e, id); id != w.ID || got.Status != apigen.WorkspaceStatusActive.String() ||
					got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || len(e.System.EndsOf(l.ID)) != 0 {
					t.Errorf("it ran too late: %+v", got)
				}
			}
			if err := end(e, w.ID); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || len(e.System.EndsOf(l.ID)) != 1 {
				t.Errorf("%d calls, ends %v", calls, e.System.EndsOf(l.ID))
			}
		})
	}
	e := lt.New(t, "")
	e.Service.BeforeEnd = func(context.Context, int64) { t.Error("it ran without a daemon") }
	if err := e.Service.Stop(ctx, slot(t, e).ID, "alice"); err != nil {
		t.Fatal(err)
	}
}
