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
		"the node is away": {func(e *lt.Env) {
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[lt.NodeNas], n.Resources[1].State = true, "stale" })
		}, func(n *lt.NodesControl) { clear(n.Unfit); n.Resources[1].State = "current" }, "is away: its"},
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
			if r := refusal(t, err, http.StatusConflict, "WORKSPACE_IMAGE_NOT_PULLED"); !strings.Contains(r.Message, c.why) || !strings.Contains(r.Message, "and its old container ") {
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

// twoProcesses are two, as during a deploy, which both recreate the workspace that runs. The second one has its image from version.
func twoProcesses(t *testing.T, version string) (e *lt.Env, w store.Workspace, other *lifecycle.Service) {
	t.Helper()
	e = onNodes(t, lt.NodeNas)
	w = startedOnNodes(t, e)
	other = otherProcess(t, e)
	other.TargetReserves, other.Processes = e.Service.TargetReserves, lifecycle.NewProcesses()
	e.Service.Settings.ImageVersion, other.Settings.ImageVersion = newImage, version
	for _, s := range []*lifecycle.Service{e.Service, other} {
		lifecycle.SetAnswerWithin(s, 10*time.Millisecond)
	}
	return e, w, other
}

// Both pull, and both then recreate. The workspace gets one new container.
func TestTwoProcessesPullAndRecreate(t *testing.T) {
	e, w, other := twoProcesses(t, newImage)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 200 * time.Millisecond })
	for _, s := range []*lifecycle.Service{e.Service, other} {
		if _, err := s.Recreate(ctx, w.ID, "", "alice"); err != nil {
			t.Fatal(err)
		}
	}
	runsOn(t, e, w)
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
	if n := len(e.Nodes.WorkspacePuts()) - puts; n != 1 {
		t.Fatalf("%d new containers", n)
	}
	if n := len(e.Nodes.PullPuts()); n != 2 {
		t.Fatalf("%d pulls: both have to", n)
	}
	now := row(t, e, w.ID)
	if c, _, ok := e.Nodes.Container(now.ContainerID.String()); !ok || c.State != nodescontrol.StateRunning {
		t.Fatalf("the new container: %+v", c)
	}
}

// The other process has its image only when the new container of the first one runs: that stays.
func TestAProcessThatPullsLongerReplacesNoNewContainer(t *testing.T) {
	e, w, other := twoProcesses(t, "2026.1230.1") // another image: a pull of its own
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 1500 * time.Millisecond })
	out, err := other.Recreate(ctx, w.ID, "", "bob")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the other one pulls", func() bool { return len(e.Nodes.PullPuts()) == 1 })
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 0 })
	recreate(t, e, w.ID)
	eventually(t, "the old container is given up", func() bool { return e.Nodes.GaveUp(w.ContainerID.String()) })
	hasEnded(e, w.ContainerID.String())
	e.Daemons.Disconnect(w.ID)
	eventually(t, "the start waits", func() bool { return row(t, e, w.ID).QueuedAt != nil })
	e.Service.StartWaiting(ctx)
	runs(t, e, w.ID)
	now := row(t, e, w.ID)
	p, _ := other.Processes.Find(out.ProcessID)
	if done, _ := p.Done(); done {
		t.Fatal("the other process was not late")
	}
	eventually(t, "the other one ends", func() bool { done, _ := p.Done(); return done })
	runsOn(t, e, now)
}

// memoryOf is nas as it is with a desk that uses used MiB of its 3072: 2048 MiB of the machine are kept, and freeMb are free for containers.
func memoryOf(e *lt.Env, id string, used, freeMb int64) {
	bytes := used << 20
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.MemoryUsedBytes = &bytes })
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Resources[1].Memory.AvailableBytes = (2048 + 3072 + freeMb - used) << 20
		n.Resources[1].ContainerMemory = &nodescontrol.ContainerMemory{FreeBytes: freeMb << 20}
	})
}

// What the old container uses is free once it has ended, so a desk that uses much of its memory is renewed on a full node like any other.
func TestADeskThatUsesMuchIsRenewedOnAFullNode(t *testing.T) {
	for _, used := range []int64{1000, 2800} {
		e, d := deskBefore(t, 0)
		pass := clock(e)
		memoryOf(e, d.ContainerID.String(), used, 0)
		told := func() bool {
			ready(t, e.Service, d.ID)
			return strings.HasPrefix(str(row(t, e, d.ID).RuntimeError), "not renewed yet")
		}
		eventually(t, "it is told", told)
		for range 13 {
			pass(5*time.Minute + time.Second)
			ready(t, e.Service, d.ID)
			time.Sleep(50 * time.Millisecond) // that try ends
		}
		if !ready(t, e.Service, d.ID) {
			t.Fatalf("a desk that uses %d MiB is not renewed after an hour: %s", used, str(row(t, e, d.ID).RuntimeError))
		}
	}
}

// The same holds for the node that a recreate goes to: with the memory for the job, the image is pulled first.
func TestARecreateCountsWhatTheOldContainerUses(t *testing.T) {
	e, d := deskBefore(t, 0)
	memoryOf(e, d.ContainerID.String(), 2800, 500)
	recreate(t, e, d.ID)
	if n := len(e.Nodes.PullPuts()); n != 1 || !e.Nodes.GaveUp(d.ContainerID.String()) {
		t.Fatalf("%d pulls", n)
	}
}

// The renewal of a desk that is put off for hours has one issue, whichever process looks, and it is resolved when it is over.
func TestARenewalThatIsPutOffForHoursIsToldOf(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	filed := &issues{}
	d, _, look := told(t, e, filed)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	eventually(t, "the row says so", func() bool { ready(t, e.Service, d.ID); return row(t, e, d.ID).RuntimeError != nil })
	look(time.Second)
	look(3*time.Hour - time.Minute)
	if len(filed.filed) != 0 {
		t.Fatalf("told too early: %+v", filed.filed)
	}
	for range 3 {
		look(time.Hour)
	}
	if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
		t.Fatalf("%+v", filed)
	}
	if f := filed.filed[0]; !strings.HasPrefix(f.title, "The desk of billing is not renewed since ") || !strings.Contains(f.text, "manifest unknown") {
		t.Fatalf("%+v", f)
	}
	runsOn(t, e, d)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "" })
	eventually(t, "ready", func() bool { return ready(t, e.Service, d.ID) })
	look(time.Second)
	look(time.Second)
	if len(filed.filed) != 1 || filed.filed[0].resolved != "The renewal of the desk is not put off any more." {
		t.Fatalf("%+v", filed)
	}
}

// Nobody can tell what becomes of the next container while the node of the old one cannot be asked. So that stays, but can be stopped.
func TestNoRecreateWhileItsNodeCannotBeAsked(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(e *lt.Env)
		why    string
	}{
		"the node is away": {func(e *lt.Env) {
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[lt.NodeNas], n.Resources[1].State = true, "stale" })
		}, "node nas is away"},
		"qits-system does not answer": {func(e *lt.Env) { e.Service.TargetReserves = nil }, "qits-system could not tell"},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			e.Service.Settings.ImageVersion = newImage
			c.breaks(e)
			_, err := e.Service.Recreate(ctx, w.ID, "", "alice")
			if r := refusal(t, err, http.StatusConflict, "WORKSPACE_IMAGE_NOT_PULLED"); !strings.Contains(r.Message, c.why) || !strings.Contains(r.Message, "its old container stays") {
				t.Fatalf("the refusal: %s", r.Message)
			}
			runsOn(t, e, w)
			if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
				t.Fatal(err)
			}
			if got := status(t, e, w.ID); got != apigen.WorkspaceRuntimeStatusStopped.String() {
				t.Fatal(got)
			}
		})
	}
}

// Where no node can take the next container now, the old one is stopped first, and the log says so.
func TestAStopBeforeThePullIsLogged(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = 100 << 20 })
	out := logging(e)
	recreate(t, e, w.ID)
	if !e.Nodes.GaveUp(w.ContainerID.String()) || len(e.Nodes.PullPuts()) != 0 ||
		!strings.Contains(out.String(), "is stopped before anybody pulls the image") || !strings.Contains(out.String(), "no node can take the next container now") {
		t.Fatalf("logged: %s", out)
	}
}

// A recreate that still waits for the image is for the container from before. After a stop and a start the next one is a new one.
func TestARecreateOfANewRunIsNotLost(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
	old := e.Service.Settings.ImageVersion
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 1500 * time.Millisecond })
	first := recreate(t, e, w.ID)
	eventually(t, "the pull runs", func() bool { return len(e.Nodes.PullPuts()) == 1 })
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Disconnect(w.ID)
	e.Service.Settings.ImageVersion = old // so that the start is quick
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	runs(t, e, w.ID)
	now := row(t, e, w.ID)
	e.Service.Settings.ImageVersion = "2026.1230.1" // a pull of its own, which ends after the first one
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = 4 * time.Second })
	second := recreate(t, e, w.ID)
	if second == first {
		t.Fatal("it joined the recreate of the container from before")
	}
	if again := recreate(t, e, w.ID); again != second {
		t.Fatal("a third one does not join the second")
	}
	p, _ := e.Service.Processes.Find(first)
	eventually(t, "the first one ends", func() bool { done, _ := p.Done(); return done })
	time.Sleep(50 * time.Millisecond)
	runsOn(t, e, now)
	if again := recreate(t, e, w.ID); again != second {
		t.Fatal("the end of the first one lost the second")
	}
	eventually(t, "the new container is given up", func() bool { return e.Nodes.GaveUp(now.ContainerID.String()) })
	eventually(t, "the start waits", func() bool { return row(t, e, w.ID).QueuedAt != nil })
}

// When the image goes back to the one that the desk runs, nothing asks for its renewal any more, and the row does not speak of one.
func TestTheNoteGoesWhenTheImageGoesBack(t *testing.T) {
	e, d := deskBefore(t, 0)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	eventually(t, "it is told", func() bool { ready(t, e.Service, d.ID); return row(t, e, d.ID).RuntimeError != nil })
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: d.ID, ConnectedAt: time.Now(), Version: daemonVersion})
	e.Service.ReconcileContainers(ctx)
	if row(t, e, d.ID).RuntimeError == nil {
		t.Fatal("the note is gone, and the desk is still on its old image")
	}
	e.Service.Settings.ImageVersion = daemonVersion
	asks := func(at any) {
		if _, err := e.Service.DB.Exec(ctx, "update workspace set recreate_requested_at = $1 where id = $2", at, d.ID); err != nil {
			t.Fatal(err)
		}
		e.Service.ReconcileContainers(ctx)
	}
	asks(time.Now())
	if row(t, e, d.ID).RuntimeError == nil {
		t.Fatal("the note is gone, and a recreate is asked for")
	}
	asks(nil)
	if got := runsOn(t, e, d); got.RuntimeError != nil {
		t.Fatalf("the row still says %q", *got.RuntimeError)
	}
}

// A row that says something else keeps that. The log tells of the pull all the same, once for each reason.
func TestAPullThatFailsIsLoggedWhateverTheRowSays(t *testing.T) {
	e, d := deskBefore(t, 0)
	pass := clock(e)
	if _, err := e.Service.DB.Exec(ctx, "update workspace set runtime_error = 'something else' where id = $1", d.ID); err != nil {
		t.Fatal(err)
	}
	out := logging(e)
	warned := func() int { return strings.Count(out.String(), "a workspace is not renewed") }
	for i, why := range []string{"manifest unknown", "no route to the registry"} {
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = why })
		pass(5*time.Minute + time.Second)
		eventually(t, "it is logged", func() bool { ready(t, e.Service, d.ID); return warned() == i+1 && strings.Contains(out.String(), why) })
		for range 3 {
			ready(t, e.Service, d.ID)
		}
	}
	if n, got := warned(), str(runsOn(t, e, d).RuntimeError); n != 2 || got != "something else" {
		t.Fatalf("%d WARNs, and the row says %q", n, got)
	}
}

// The service ends while nodes-control ends the old container: the next process finds a start that waits.
func TestTheServiceEndsWhileTheOldContainerIsGivenUp(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.Service.Settings.ImageVersion = newImage
	back, end := context.WithCancel(ctx)
	e.Service.SetBackground(back)
	e.Service.Containers = endsMeanwhile{e.Service.Containers, w.ContainerID.String(), end}
	_, _ = e.Service.Recreate(ctx, w.ID, "", "alice")
	e.Service.Wait()
	if !e.Nodes.GaveUp(w.ContainerID.String()) {
		t.Fatal("the old container is still there")
	}
	if got := row(t, e, w.ID); got.QueuedAt == nil {
		t.Fatalf("no start waits: %s %q", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// endsMeanwhile has the service end while the container is given up, whose answer is lost with the call's context.
type endsMeanwhile struct {
	lifecycle.Containers
	container string
	end       func()
}

func (c endsMeanwhile) GiveUpContainer(ctx context.Context, id string) (bool, error) {
	found, err := c.Containers.GiveUpContainer(ctx, id)
	if id == c.container {
		c.end()
		time.Sleep(50 * time.Millisecond) // the end reaches the contexts that hang on it
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
	}
	return found, err
}
