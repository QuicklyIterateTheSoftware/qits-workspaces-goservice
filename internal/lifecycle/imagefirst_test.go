package lifecycle_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The image first (qits-5834, imagefirst.go).

const newImage = "2026.1229.999999"

// deskBefore is a desk that runs on nas, before an image that nas does not have.
func deskBefore(t *testing.T, takes time.Duration) (*lt.Env, store.Workspace) {
	t.Helper()
	e := onNodes(t, lt.NodeNas)
	d := desk(t, e)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = takes })
	return e, d
}

func ready(t *testing.T, s *lifecycle.Service, id int64) bool {
	t.Helper()
	began := time.Now()
	ok, err := s.ImageReady(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("the scheduler waited %s", took)
	}
	return ok
}

// runsOn fails unless the row runs with the container that it had.
func runsOn(t *testing.T, e *lt.Env, was store.Workspace) store.Workspace {
	t.Helper()
	now := row(t, e, was.ID)
	if now.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || now.ContainerID == nil || *now.ContainerID != *was.ContainerID ||
		*now.ContainerGeneration != *was.ContainerGeneration || str(now.CommissionedTokenID) != str(was.CommissionedTokenID) {
		t.Fatalf("the row: %+v", now)
	}
	if c, _, ok := e.Nodes.Container(was.ContainerID.String()); !ok || c.State != nodescontrol.StateRunning || c.Wanted != "running" {
		t.Fatalf("the old container: %+v", c)
	}
	return now
}

func hasImage(e *lt.Env, node string) (has bool) {
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		for image, at := range n.OnNode {
			has = has || strings.HasPrefix(image, node+" ") && strings.HasSuffix(image, newImage) && !time.Now().Before(at)
		}
	})
	return has
}

func TestARenewalWaitsForItsImage(t *testing.T) {
	e, d := deskBefore(t, 300*time.Millisecond)
	for !ready(t, e.Service, d.ID) {
		runsOn(t, e, d)
		time.Sleep(5 * time.Millisecond)
	}
	if !hasImage(e, lt.NodeNas) {
		t.Fatal("ready, and the node does not have the image")
	}
	runsOn(t, e, d)
	puts := e.Nodes.PullPuts()
	if len(puts) != 1 {
		t.Fatalf("%d pulls", len(puts))
	}
	if r := puts[0].Request; !r.Job || r.MemoryMb != 16 || r.Node != lt.NodeNas || len(r.SharedVolumes)+len(r.Volumes)+len(r.Secrets) != 0 || r.RegistryLogin == nil {
		t.Fatalf("the request: %+v", r)
	}
	if !e.Nodes.GaveUp(puts[0].ID) {
		t.Fatal("the job is still there")
	}
	if !ready(t, e.Service, d.ID) || len(e.Nodes.PullPuts()) != 1 {
		t.Fatal("it is pulled again")
	}
}

func TestARecreateWaitsForItsImage(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 400 * time.Millisecond })
	lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
	p := recreate(t, e, w.ID)
	if again := recreate(t, e, w.ID); again != p {
		t.Fatalf("a second recreate has the process %s, not %s", again, p)
	}
	for !hasImage(e, lt.NodeNas) {
		runsOn(t, e, w)
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the old container is given up", func() bool { return e.Nodes.GaveUp(w.ContainerID.String()) })
	hasEnded(e, w.ContainerID.String())
	eventually(t, "the start waits", func() bool { return row(t, e, w.ID).QueuedAt != nil })
	e.Daemons.Disconnect(w.ID)
	e.Service.StartWaiting(ctx)
	runs(t, e, w.ID)
	process, ok := e.Service.Processes.Find(p)
	if !ok {
		t.Fatal("the process is gone")
	}
	eventually(t, "the process ends well", func() bool { done, good := process.Done(); return done && good })
	if n := len(e.Nodes.PullPuts()); n != 1 {
		t.Fatalf("%d pulls", n)
	}
}

func TestAPullThatFailsLeavesTheOldContainer(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(e *lt.Env)
		mends  func(n *lt.NodesControl)
		why    string
	}{
		"the registry refuses": {func(e *lt.Env) { e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" }) },
			func(n *lt.NodesControl) { n.PullFails = "" }, "manifest unknown"},
		"it never ends": {func(e *lt.Env) {
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = time.Hour })
			lifecycle.SetPullWithin(e.Service, 100*time.Millisecond)
		}, func(n *lt.NodesControl) { clear(n.OnNode); n.PullTakes = 0 }, "did not get the image"},
		"the node is away": {func(e *lt.Env) { e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[lt.NodeNas] = true }) },
			func(n *lt.NodesControl) { clear(n.Unfit) }, "it is away"},
	} {
		t.Run(name, func(t *testing.T) {
			e, d := deskBefore(t, 0)
			pass := clock(e)
			c.breaks(e)
			eventually(t, "it is told", func() bool {
				if ready(t, e.Service, d.ID) {
					t.Fatal("ready without the image")
				}
				return strings.Contains(str(row(t, e, d.ID).RuntimeError), c.why)
			})
			if got := runsOn(t, e, d); !strings.HasPrefix(str(got.RuntimeError), "not renewed yet") {
				t.Fatalf("the row says %q", str(got.RuntimeError))
			}
			tried := len(e.Nodes.PullPuts())
			if ready(t, e.Service, d.ID) || len(e.Nodes.PullPuts()) != tried {
				t.Fatal("it is tried again at once")
			}

			_, err := e.Service.Recreate(ctx, d.ID, "", "alice")
			if r := refusal(t, err, http.StatusConflict, "WORKSPACE_IMAGE_NOT_PULLED"); !strings.Contains(r.Message, c.why) || !strings.Contains(r.Message, "runs on") {
				t.Fatalf("the refusal: %s", r.Message)
			}
			runsOn(t, e, d)
			for _, p := range e.Nodes.PullPuts() {
				if _, _, ok := e.Nodes.Container(p.ID); ok && !e.Nodes.GaveUp(p.ID) {
					t.Fatal("a job is still there")
				}
			}

			e.Nodes.Snapshot(c.mends)
			lifecycle.SetPullWithin(e.Service, time.Minute)
			pass(5*time.Minute + time.Second)
			eventually(t, "ready", func() bool { return ready(t, e.Service, d.ID) })
			if got := runsOn(t, e, d); got.RuntimeError != nil {
				t.Fatalf("the row still says %q", *got.RuntimeError)
			}
		})
	}
}

// A container that goes while its row says that it was not renewed leaves no such text.
func TestTheNoteGoesWithTheContainer(t *testing.T) {
	e, d := deskBefore(t, 0)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	eventually(t, "it is told", func() bool { ready(t, e.Service, d.ID); return row(t, e, d.ID).RuntimeError != nil })
	code := 1
	e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, d.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
		t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
	}
}

func TestOthersStartDuringAPull(t *testing.T) {
	e, d := deskBefore(t, time.Hour)
	if ready(t, e.Service, d.ID) {
		t.Fatal("ready at once")
	}
	eventually(t, "the pull runs", func() bool { return len(e.Nodes.PullPuts()) == 1 })
	e.PlaceOn(t, lt.NodeLab)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 0 })
	other := startedOnNodes(t, e)
	if str(other.Node) != lt.NodeLab || hasImage(e, lt.NodeNas) || ready(t, e.Service, d.ID) {
		t.Fatalf("on %s", str(other.Node))
	}
	runsOn(t, e, d)
}

// The time in which a renewed desk has no container, with an image that takes a second: what a stop before the pull costs, and what
// is left of it.
func TestTheTimeWithoutAContainer(t *testing.T) {
	const takes = time.Second
	gap := func(first bool) time.Duration {
		e := onNodes(t, lt.NodeNas)
		lifecycle.SetPause(e.Service, 5*time.Millisecond) // before the first start, which reads it
		d := desk(t, e)
		e.Service.Settings.ImageVersion = newImage
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = takes })
		for first && !ready(t, e.Service, d.ID) {
			time.Sleep(5 * time.Millisecond)
		}
		began := time.Now()
		if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
			t.Fatal(err)
		}
		e.Daemons.Disconnect(d.ID)
		if _, err := e.Service.Start(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		for {
			c, r, _ := e.Nodes.Container(d.ContainerID.String())
			if c.State == nodescontrol.StateRunning && strings.HasSuffix(r.Image, newImage) && hasImage(e, lt.NodeNas) {
				return time.Since(began)
			}
			time.Sleep(time.Millisecond)
		}
	}
	before, after := gap(false), gap(true)
	t.Logf("without a container: %s when it is stopped first, %s when the image is pulled first", before, after)
	if before < takes || after > takes/2 {
		t.Fatalf("before %s, after %s", before, after)
	}
}

// A full node has no memory for the job, so none is asked for. A recreate goes the way it went before, and a renewal waits for an hour.
func TestAFullNodeIsAskedForNoPull(t *testing.T) {
	full := func(t *testing.T) (*lt.Env, store.Workspace) {
		e, d := deskBefore(t, 0)
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = 3080 << 20 }) // the desk takes 3072
		return e, d
	}
	t.Run("recreate", func(t *testing.T) {
		e, d := full(t)
		recreate(t, e, d.ID)
		if len(e.Nodes.PullPuts()) != 0 || !e.Nodes.GaveUp(d.ContainerID.String()) {
			t.Fatalf("%d pulls", len(e.Nodes.PullPuts()))
		}
	})
	t.Run("renewal", func(t *testing.T) {
		e, d := full(t)
		pass := clock(e)
		for range 11 {
			eventually(t, "it is told", func() bool {
				ready(t, e.Service, d.ID)
				return strings.Contains(str(row(t, e, d.ID).RuntimeError), "less than the 16 MiB free")
			})
			runsOn(t, e, d)
			pass(5*time.Minute + time.Second)
		}
		pass(10 * time.Minute)
		eventually(t, "it is renewed all the same", func() bool { return ready(t, e.Service, d.ID) })
		if n := len(e.Nodes.PullPuts()); n != 0 {
			t.Fatalf("%d pulls", n)
		}
		// But not where the desk would not come back.
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = 3000 << 20 })
		if ready(t, e.Service, d.ID) {
			t.Fatal("stopped where it does not fit again")
		}
	})
}

// What is free is a waiting desk's, down to the last MiB.
func TestNoPullWhileADeskWaits(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	d := desk(t, e)
	w := startedOnNodes(t, e)
	if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
		t.Fatal(err)
	}
	e.Service.Settings.ImageVersion = newImage
	eventually(t, "it is told", func() bool {
		if ready(t, e.Service, w.ID) {
			t.Fatal("ready")
		}
		return strings.Contains(str(row(t, e, w.ID).RuntimeError), "is kept for the project workspace "+d.WorkspaceID)
	})
	if n := len(e.Nodes.PullPuts()); n != 0 {
		t.Fatalf("%d pulls", n)
	}
}

// What happens to the workspace during the pull of its recreate goes first.
func TestWhatHappensDuringThePullOfARecreate(t *testing.T) {
	during := func(t *testing.T) (*lt.Env, store.Workspace, *lifecycle.Process) {
		e := onNodes(t, lt.NodeNas)
		w := startedOnNodes(t, e)
		e.Service.Settings.ImageVersion = newImage
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 300 * time.Millisecond })
		lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
		p, ok := e.Service.Processes.Find(recreate(t, e, w.ID))
		if !ok {
			t.Fatal("no process")
		}
		return e, w, p
	}
	done := func(t *testing.T, p *lifecycle.Process, want bool) {
		t.Helper()
		eventually(t, "the process ends", func() bool { done, _ := p.Done(); return done })
		if _, ok := p.Done(); ok != want {
			frames, _ := p.Frames()
			t.Fatalf("ended well: %v, %+v", ok, frames)
		}
	}
	t.Run("a stop", func(t *testing.T) {
		e, w, p := during(t)
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		done(t, p, true)
		if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt != nil || got.ContainerID == nil {
			t.Fatalf("the row: %+v", got)
		}
	})
	t.Run("an agent begins to work", func(t *testing.T) {
		e, w, p := during(t)
		agent := agentOn(t, e, w.ID, true)
		e.Daemons.Answer(map[string]lifecycle.CleanupAnswer{agent.String(): {Found: true, Check: lifecycle.CleanupCheck{Dirty: []string{"invoices"}}}})
		done(t, p, false)
		runsOn(t, e, w)
	})
	t.Run("the service ends", func(t *testing.T) {
		e := onNodes(t, lt.NodeNas)
		w := startedOnNodes(t, e)
		e.Service.Settings.ImageVersion = newImage
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = time.Hour })
		back, end := context.WithCancel(ctx)
		e.Service.SetBackground(back)
		lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
		recreate(t, e, w.ID)
		eventually(t, "the pull runs", func() bool { return len(e.Nodes.PullPuts()) == 1 })
		end()
		e.Service.Wait()
		runsOn(t, e, w)
		if !e.Nodes.GaveUp(e.Nodes.PullPuts()[0].ID) {
			t.Fatal("the job is still there")
		}
	})
}

// Two processes, as during a deploy: both pull, and both may then recreate. The workspace gets one new container.
func TestTwoProcessesPullAndRecreate(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	other := otherProcess(t, e)
	for _, s := range []*lifecycle.Service{e.Service, other} {
		s.Settings.ImageVersion = newImage
		lifecycle.SetAnswerWithin(s, 10*time.Millisecond)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 200 * time.Millisecond })
	for _, s := range []*lifecycle.Service{e.Service, other} {
		if _, err := s.Recreate(ctx, w.ID, "", "alice"); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the old container is given up", func() bool { return e.Nodes.GaveUp(w.ContainerID.String()) })
	hasEnded(e, w.ContainerID.String())
	e.Daemons.Disconnect(w.ID)
	puts := len(e.Nodes.WorkspacePuts())
	eventually(t, "it starts", func() bool {
		e.Service.StartWaiting(ctx)
		other.StartWaiting(ctx)
		return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	time.Sleep(300 * time.Millisecond)
	if n := len(e.Nodes.WorkspacePuts()) - puts; n > 1 {
		t.Fatalf("%d new containers", n)
	}
	now := row(t, e, w.ID)
	if c, _, ok := e.Nodes.Container(now.ContainerID.String()); !ok || c.State != nodescontrol.StateRunning {
		t.Fatalf("the new container: %+v", c)
	}
}
