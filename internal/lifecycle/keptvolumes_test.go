package lifecycle_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// leftBehind is a workspace that a recreate brought from a lease into a directory on lab.
func leftBehind(t *testing.T) (*lt.Env, store.Workspace) {
	t.Helper()
	e := onNodes(t)
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if w = row(t, e, w.ID); w.LeaseID == nil {
		t.Fatal("it is not on a lease")
	}
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	e.PlaceOn(t, lt.NodeLab)
	e.FillFromMirror(lt.NodeLab)
	recreate(t, e, w.ID)
	w = startsNow(t, e, w)
	if w.LeaseID != nil || str(w.Node) != lt.NodeLab || len(directories(t, e)) != 1 {
		t.Fatalf("it is not in a directory: %+v", w)
	}
	return e, w
}

func purged(e *lt.Env) (keys []string) {
	e.System.Snapshot(func(s *lt.System) { keys = slices.Clone(s.Purged) })
	return keys
}

func TestARecreateFromALeaseKeepsTheVolumeForAWeek(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id int64) error{
		"it runs on":       func(*lt.Env, int64) error { return nil },
		"delete-container": func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
		"discard":          func(e *lt.Env, id int64) error { return e.Service.Discard(ctx, id, "over") },
		"lost, then discard": func(e *lt.Env, id int64) error {
			e.Nodes.Forget(row(t, e, id).ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			return e.Service.Discard(ctx, id, "over")
		},
		"lost, then delete": func(e *lt.Env, id int64) error {
			e.Nodes.Forget(row(t, e, id).ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			return e.Service.Delete(ctx, id, "alice")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, w := leftBehind(t)
			if err := end(e, w.ID); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			lifecycle.SetClock(e.Service, func() time.Time { return now })
			now = now.Add(7*24*time.Hour - time.Minute)
			e.Service.SweepDirectories(ctx)
			if got := purged(e); len(got) != 0 {
				t.Fatalf("purged within the week: %v", got)
			}
			now = now.Add(2 * time.Minute)
			e.Service.SweepDirectories(ctx)
			e.Service.SweepDirectories(ctx)
			if got := purged(e); !slices.Equal(got, []string{"ws-" + lt.Itoa(w.ID)}) {
				t.Fatalf("purged after the week: %v", got)
			}
		})
	}
}

// Whether the volume is kept hangs on the placement nodes: without them nothing ends.
func TestARecreateIsRefusedWhenThePlacementNodesCannotBeRead(t *testing.T) {
	e := onNodes(t)
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	w = row(t, e, w.ID)
	e.PlaceOn(t, lt.NodeLab)
	rename := func(from, to string) {
		if _, err := e.Service.DB.Exec(ctx, "alter table "+from+" rename to "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("placement_node", "away")
	if _, err := e.Service.Recreate(ctx, w.ID, "", "alice"); err == nil || !strings.Contains(err.Error(), "the placement nodes could not be read") {
		t.Fatalf("the recreate answers %v", err)
	}
	if got := row(t, e, w.ID); got.LeaseID == nil || *got.LeaseID != *w.LeaseID || len(e.System.EndsOf(w.LeaseID.String())) != 0 || len(purged(e)) != 0 {
		t.Fatalf("lease %v, ended %v, purged %v", got.LeaseID, e.System.EndsOf(w.LeaseID.String()), purged(e))
	}
	rename("away", "placement_node")
	recreate(t, e, w.ID)
	if got := purged(e); len(got) != 0 {
		t.Fatalf("purged: %v", got)
	}
}

// The way back: without a placement node a recreate goes to a lease, which mounts the old volume.
func TestALeaseTakesTheVolumeThatWasLeftBehind(t *testing.T) {
	e, w := leftBehind(t)
	e.PlaceOn(t)
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	e.Service.StartWaiting(ctx)
	if got := row(t, e, w.ID); got.LeaseID == nil || got.ContainerID != nil {
		t.Fatalf("it is not on a lease: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	now := time.Now().Add(30 * 24 * time.Hour)
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	e.Service.SweepDirectories(ctx)
	if got := purged(e); len(got) != 0 {
		t.Fatalf("the volume of a workspace in use was purged: %v", got)
	}
}
