package lifecycle_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The maintenance windows of the nodes (qits-5833).

const upgrade = "kernel upgrade"

// inHours is a full minute in n hours, and how a row says it.
func inHours(n int) (*time.Time, string) {
	at := time.Now().UTC().Add(time.Duration(n) * time.Hour).Truncate(time.Minute)
	return &at, at.Format("2006-01-02 15:04 UTC")
}

// stops begins a maintenance of nas that stops its containers.
func stops(e *lt.Env, until *time.Time, ids ...int64) {
	e.Nodes.Maintain(lt.NodeNas, until, upgrade, true)
	for _, id := range ids {
		e.Daemons.Disconnect(id)
	}
}

// held checks that the row was only stopped by the maintenance: its state, its token and its container are as in was, and it says until when.
func held(t *testing.T, e *lt.Env, was store.Workspace, until string) {
	t.Helper()
	now := row(t, e, was.ID)
	want := "stopped by the maintenance of node nas until " + until + " (" + upgrade + "); it goes on by itself then"
	if now.RuntimeStatus != was.RuntimeStatus || str(now.RuntimeError) != want || now.CommissionedTokenID == nil ||
		*now.CommissionedTokenID != *was.CommissionedTokenID || *now.ContainerID != *was.ContainerID {
		t.Fatalf("%s %q token %s, want %q", now.RuntimeStatus, str(now.RuntimeError), str(now.CommissionedTokenID), want)
	}
	if e.Nodes.GaveUp(was.ContainerID.String()) {
		t.Fatal("its container was given up")
	}
}

func runsAgain(t *testing.T, e *lt.Env, was store.Workspace) {
	t.Helper()
	now := row(t, e, was.ID)
	if now.RuntimeStatus != was.RuntimeStatus || now.RuntimeError != nil || str(now.CommissionedTokenID) != str(was.CommissionedTokenID) || *now.ContainerID != *was.ContainerID {
		t.Fatalf("after it: %s %q token %s", now.RuntimeStatus, str(now.RuntimeError), str(now.CommissionedTokenID))
	}
	if c, _, _ := e.Nodes.Container(was.ContainerID.String()); c.State != nodescontrol.StateRunning || c.Generation != *now.ContainerGeneration {
		t.Fatalf("the container %+v, the row's generation %d", c, *now.ContainerGeneration)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.Stops) != 0 {
			t.Fatalf("stopped %v", n.Stops)
		}
	})
}

// A workspace that a window stops keeps its state and its token, says until when, also when that changes, and runs again after it. Two
// processes look at it.
func TestAWorkspaceGoesOnAfterAMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	other := otherProcess(t, e)
	look := func() { e.Service.ReconcileContainers(ctx); other.ReconcileContainers(ctx) }
	log := logging(e)

	until, said := inHours(2)
	stops(e, until, w.ID)
	look()
	held(t, e, w, said)
	until, said = inHours(5)
	stops(e, until)
	look()
	held(t, e, w, said)
	// Its machine is switched off, and nodes-control cannot be reached for the end.
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
	look()
	held(t, e, w, said)

	e.Nodes.EndMaintenance(lt.NodeNas) // before its time
	look()
	runsAgain(t, e, w)
	if out := log.String(); strings.Count(out, "the maintenance of its node stops a workspace") != 1 || strings.Count(out, "a workspace goes on after the maintenance") != 1 {
		t.Fatal(out)
	}
}

// The window has no end that is known, and after it the machine stays away.
func TestAMaintenanceWithoutAnEnd(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	stops(e, nil, w.ID)
	e.Service.ReconcileContainers(ctx)
	if got := str(row(t, e, w.ID).RuntimeError); got != "stopped by the maintenance of node nas until somebody ends it (kernel upgrade); it goes on by itself then" {
		t.Fatal(got)
	}
	e.Nodes.EndMaintenance(lt.NodeNas)
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != w.RuntimeStatus || !strings.HasPrefix(str(got.RuntimeError), "node away") {
		t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// This service was down for the end of the window, or for all of it.
func TestAMaintenanceEndsWhileThisServiceIsDown(t *testing.T) {
	for name, seen := range map[string]bool{"it saw the start": true, "it saw nothing": false} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			until, _ := inHours(2)
			stops(e, until, w.ID)
			if seen {
				e.Service.ReconcileContainers(ctx)
			}
			e.Nodes.EndMaintenance(lt.NodeNas)
			otherProcess(t, e).ReconcileContainers(ctx)
			runsAgain(t, e, w)
		})
	}
}

// nodes-control gives the container up during the window, or somebody stops it there: it does not come back, so the row is as after any end.
func TestAContainerEndsDuringItsMaintenance(t *testing.T) {
	for name, end := range map[string]func(e *lt.Env, id string){
		"it is not known any more": func(e *lt.Env, id string) { e.Nodes.Forget(id) },
		"somebody stopped it there": func(e *lt.Env, id string) {
			e.Nodes.Set(id, func(c *nodescontrol.Container) { c.StoppedByMaintenance = false })
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			until, _ := inHours(2)
			stops(e, until, w.ID)
			e.Service.ReconcileContainers(ctx)
			end(e, w.ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil ||
				strings.HasPrefix(str(got.RuntimeError), "stopped by the maintenance") {
				t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

// A person ends the workspace during the window: it does not come back with the end of it. Neither does one whose stop did not arrive.
func TestAPersonEndsAWorkspaceDuringTheMaintenance(t *testing.T) {
	for name, arrives := range map[string]bool{"stopped": true, "the stop did not arrive": false} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			until, _ := inHours(2)
			stops(e, until, w.ID)
			e.Service.ReconcileContainers(ctx)
			if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
				t.Fatal(err)
			}
			if !arrives {
				e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.StoppedByMaintenance = true })
			}
			e.Service.ReconcileContainers(ctx)
			e.Nodes.EndMaintenance(lt.NodeNas)
			e.Service.ReconcileContainers(ctx)
			got := row(t, e, w.ID)
			c, _, _ := e.Nodes.Container(w.ContainerID.String())
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil || got.CommissionedTokenID != nil || c.Wanted != "stopped" || c.Generation != 1 {
				t.Fatalf("%s %q, container %+v", got.RuntimeStatus, str(got.RuntimeError), c)
			}
		})
	}
}

// The window comes while the daemon is waited for: the start does not fail in it, and has all its time after it.
func TestAStartIsHeldByAMaintenance(t *testing.T) {
	for name, short := range map[string]bool{"the wait ends in it": false, "it ends before the wait": true} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			e.Service.Settings.ProvisionConnectTimeout = 1500 * time.Millisecond
			w := begun(t, e)
			eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
			w = row(t, e, w.ID)
			until, said := inHours(2)
			stops(e, until)
			e.Service.ReconcileContainers(ctx)
			held(t, e, w, said)
			if short {
				time.Sleep(900 * time.Millisecond)
			} else {
				time.Sleep(2 * time.Second)
				e.Service.ReconcileContainers(ctx)
				held(t, e, w, said)
			}
			e.Nodes.EndMaintenance(lt.NodeNas)
			e.Service.ReconcileContainers(ctx)
			runsAgain(t, e, w)
			time.Sleep(time.Second) // past the time of the first wait
			runsAgain(t, e, w)
			runs(t, e, w.ID)
		})
	}
}

// While a node is in maintenance a start there is refused for that, says until when and works on nothing there; with percentages it waits.
// After it the start succeeds.
func TestAStartDuringAMaintenanceSaysUntilWhen(t *testing.T) {
	for name, percentages := range map[string]bool{"percentages": true, "no percentages": false} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			if percentages {
				e = shared(t, 50)
			}
			pass := clock(e)
			until, said := inHours(2)
			e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
			w := slot(t, e)
			want := "no space available: node nas is in maintenance until " + said + " (kernel upgrade)"
			_, err := e.Service.Start(ctx, w.ID)
			if r := refusal(t, err, 409, lifecycle.CodeNoSpace); !strings.HasPrefix(r.Message, want) {
				t.Fatal(r.Message)
			}
			pass(2 * time.Minute)
			e.Service.StartWaiting(ctx)
			got := row(t, e, w.ID)
			if !strings.HasPrefix(str(got.RuntimeError), want) || (got.QueuedAt != nil) != percentages {
				t.Fatalf("queued %v: %s", got.QueuedAt, str(got.RuntimeError))
			}
			e.Nodes.Snapshot(func(n *lt.NodesControl) {
				if len(n.Puts) != 0 {
					t.Fatalf("asked %+v", n.Puts)
				}
			})
			c, err := e.Service.Capacity(ctx)
			if err != nil || !strings.Contains(c.Targets[len(c.Targets)-1].Detail, "node nas is in maintenance until "+said) || c.Grantable != 0 {
				t.Fatalf("capacity %+v %v", c, err)
			}
			e.Nodes.EndMaintenance(lt.NodeNas)
			pass(2 * time.Minute)
			if percentages {
				e.Service.StartWaiting(ctx)
			} else if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			runs(t, e, w.ID)
		})
	}
}

// The window begins between the look at the node and the request: the refusal of nodes-control reads the same.
func TestAMaintenanceBeginsDuringAStart(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	until, said := inHours(2)
	e.Nodes.BeforePrepare = func() { e.Nodes.Maintain(lt.NodeNas, until, upgrade, true) }
	_, err := e.Service.Start(ctx, slot(t, e).ID)
	if r := refusal(t, err, 409, lifecycle.CodeNoSpace); r.Message != "no space available: node nas is in maintenance until "+said+" (kernel upgrade)" {
		t.Fatal(r.Message)
	}
}

// The window stops a container that makes the workspace ready: that is no failure of the start.
func TestAMaintenanceStopsAPreparation(t *testing.T) {
	for name, filling := range map[string]bool{"the preparation": false, "the filling": true} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			e.Nodes.Snapshot(func(n *lt.NodesControl) {
				if n.FillsLong = filling; !filling {
					n.PullsFor = 1 << 30
				}
			})
			until, said := inHours(2)
			done := make(chan struct{})
			go func() {
				defer close(done)
				puts := e.Nodes.PreparePuts
				if filling {
					puts = e.Nodes.FillPuts
				}
				for len(puts()) == 0 {
					time.Sleep(time.Millisecond)
				}
				id := puts()[0].ID
				e.Nodes.Maintain(lt.NodeLab, until, upgrade, true)
				e.Nodes.Set(id, func(c *nodescontrol.Container) {
					c.State, c.ExitCode, c.StoppedByMaintenance = nodescontrol.StateStopped, nil, true
				})
				e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullsFor = 0 })
			}()
			w := slot(t, e)
			_, err := e.Service.Start(ctx, w.ID)
			<-done
			if r := refusal(t, err, 409, lifecycle.CodeNoSpace); r.Message != "no space available: node lab is in maintenance until "+said+" (kernel upgrade)" {
				t.Fatal(r.Message)
			}
			if got := status(t, e, w.ID); got != apigen.WorkspaceRuntimeStatusStopped.String() {
				t.Fatal(got)
			}
		})
	}
}

// A node that is full, beside one in maintenance: both are said.
func TestAFullNodeBesideOneInMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	until, said := inHours(2)
	e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[0].Memory.AvailableBytes = 1 << 30 })
	_, err := e.Service.Start(ctx, slot(t, e).ID)
	if r := refusal(t, err, 409, lifecycle.CodeNoSpace); !strings.Contains(r.Message, "has free is 1024 MiB") || !strings.HasSuffix(r.Message, "; node nas is in maintenance until "+said+" (kernel upgrade)") {
		t.Fatal(r.Message)
	}
}

// In a window that keeps the containers neither a renewal nor a recreate ends the old one, though the image is on the node. After it both go.
func TestAMaintenanceKeepsTheOldContainer(t *testing.T) {
	e, d := deskBefore(t, 0)
	eventually(t, "the image", func() bool { return ready(t, e.Service, d.ID) })
	until, said := inHours(2)
	e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
	in := "node nas is in maintenance until " + said + " (kernel upgrade)"
	if ready(t, e.Service, d.ID) {
		t.Fatal("the renewal would stop it")
	}
	if got := str(runsOn(t, e, d).RuntimeError); got != "not renewed yet: its node takes no new container now, and the old container runs on; it is tried again ("+in+")" {
		t.Fatal(got)
	}
	_, err := e.Service.Recreate(ctx, d.ID, "", "alice")
	if r := refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED"); !strings.Contains(r.Message, in) {
		t.Fatal(r.Message)
	}
	runsOn(t, e, d)
	e.Nodes.EndMaintenance(lt.NodeNas)
	if !ready(t, e.Service, d.ID) {
		t.Fatal("the renewal waits on")
	}
	recreate(t, e, d.ID)
	hasEnded(e, d.ContainerID.String())
	e.Service.StartWaiting(ctx)
	runs(t, e, d.ID)
}

// The window begins while the image of a recreate is pulled.
func TestAMaintenanceBeginsDuringThePullOfARecreate(t *testing.T) {
	e, d := deskBefore(t, 700*time.Millisecond)
	until, _ := inHours(2)
	go func() {
		time.Sleep(200 * time.Millisecond)
		e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
	}()
	_, err := e.Service.Recreate(ctx, d.ID, "", "alice")
	refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED")
	runsOn(t, e, d)
}

// A new image comes out during a window that stops the containers: the workspace is not renewed before its end, and is still held.
func TestANewImageDuringAMaintenance(t *testing.T) {
	e, d := deskBefore(t, 0)
	until, said := inHours(2)
	stops(e, until, d.ID)
	e.Service.ReconcileContainers(ctx)
	if ready(t, e.Service, d.ID) {
		t.Fatal("the renewal would stop it")
	}
	_, err := e.Service.Recreate(ctx, d.ID, "", "alice")
	refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED")
	held(t, e, d, said)
	e.Nodes.EndMaintenance(lt.NodeNas)
	e.Service.ReconcileContainers(ctx)
	runsAgain(t, e, d)
	eventually(t, "the image", func() bool { return ready(t, e.Service, d.ID) })
}

// A container that somebody removed in a window that keeps the others waits for its end, and starts then.
func TestAContainerGoesDuringAMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	pass := clock(e)
	w := startedOnNodes(t, e)
	until, said := inHours(2)
	e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
	gone(e, w)
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.QueuedAt == nil || !strings.HasPrefix(str(got.RuntimeError), "no space available: node nas is in maintenance until "+said) {
		t.Fatalf("%s queued %v %q", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
	}
	e.Nodes.EndMaintenance(lt.NodeNas)
	pass(2 * time.Minute)
	e.Service.StartWaiting(ctx)
	runs(t, e, w.ID)
}

// The memory of what a window has stopped stays reserved: nobody counts it as room, and the desk's place is not kept a second time.
func TestAMaintenanceKeepsTheMemory(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	d := desk(t, e)
	until, _ := inHours(2)
	stops(e, until, d.ID)
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range c.Targets {
		if n.Name == lt.NodeNas && n.Held != 1 || strings.Contains(n.Detail, "kept for") {
			t.Fatalf("%+v", n)
		}
	}
}

// The desk goes to another node of the list when that has room and the window is long, by one of two processes, and starts there.
// Else it waits.
func TestTheDeskDuringAMaintenance(t *testing.T) {
	for name, c := range map[string]struct {
		nodes   []string
		minutes int
		full    bool
		goes    bool
	}{
		"another node has room":     {nodes: []string{lt.NodeNas, lt.NodeLab}, minutes: 120, goes: true},
		"the other node is full":    {nodes: []string{lt.NodeNas, lt.NodeLab}, minutes: 120, full: true},
		"the other is not listed":   {nodes: []string{lt.NodeNas}, minutes: 120},
		"the window is short":       {nodes: []string{lt.NodeNas, lt.NodeLab}, minutes: 10},
		"nobody knows when it ends": {nodes: []string{lt.NodeNas, lt.NodeLab}, goes: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, c.nodes...)
			d := desk(t, e)
			other := otherProcess(t, e)
			other.TargetReserves = e.Reserves
			if c.full {
				e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[0].Memory.AvailableBytes = 1 << 30 })
			}
			var until *time.Time
			if c.minutes > 0 {
				at := time.Now().Add(time.Duration(c.minutes) * time.Minute)
				until = &at
			}
			stops(e, until, d.ID)
			e.Service.ReconcileContainers(ctx)
			other.ReconcileContainers(ctx)
			now := row(t, e, d.ID)
			if !c.goes {
				if now.RuntimeStatus != d.RuntimeStatus || *now.ContainerID != *d.ContainerID || !strings.HasPrefix(str(now.RuntimeError), "stopped by the maintenance") {
					t.Fatalf("%s %q", now.RuntimeStatus, str(now.RuntimeError))
				}
				e.Nodes.EndMaintenance(lt.NodeNas)
				e.Service.ReconcileContainers(ctx)
				runsAgain(t, e, d)
				return
			}
			if now.QueuedAt == nil || now.Node != nil {
				t.Fatalf("%s queued %v node %s %q", now.RuntimeStatus, now.QueuedAt, str(now.Node), str(now.RuntimeError))
			}
			hasEnded(e, d.ContainerID.String())
			e.Service.StartWaiting(ctx)
			runs(t, e, d.ID)
			if now = row(t, e, d.ID); str(now.Node) != lt.NodeLab {
				t.Fatalf("on node %s", str(now.Node))
			}
			e.Nodes.EndMaintenance(lt.NodeNas)
			e.Service.ReconcileContainers(ctx)
			if again := row(t, e, d.ID); *again.ContainerID != *now.ContainerID || again.RuntimeError != nil {
				t.Fatalf("after it %+v", again)
			}
		})
	}
}

// The desk was stopped for a renewal, and the window begins before its next start: it is not bound to the node either.
func TestADeskThatCannotStartGoesElsewhere(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	d := desk(t, e)
	if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Disconnect(d.ID)
	until, _ := inHours(2)
	e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
	if _, err := e.Service.Start(ctx, d.ID); !lifecycle.IsNoSpace(err) {
		t.Fatal(err)
	}
	e.Service.ReconcileContainers(ctx)
	if now := row(t, e, d.ID); now.QueuedAt == nil || now.Node != nil {
		t.Fatalf("queued %v node %s %q", now.QueuedAt, str(now.Node), str(now.RuntimeError))
	}
	hasEnded(e, d.ContainerID.String())
	e.Service.StartWaiting(ctx)
	runs(t, e, d.ID)
}

// A person stops the desk while the window holds: it goes nowhere.
func TestAStoppedDeskStaysDuringAMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	d := desk(t, e)
	until, _ := inHours(2)
	stops(e, until, d.ID)
	if err := e.Service.Stop(ctx, d.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileContainers(ctx)
	if now := row(t, e, d.ID); now.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || now.QueuedAt != nil || e.Nodes.GaveUp(d.ContainerID.String()) {
		t.Fatalf("%s queued %v", now.RuntimeStatus, now.QueuedAt)
	}
}

// No new worker is made while only nodes in maintenance could take it, and the refusal says until when.
func TestNoWorkerDuringAMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	e.FillFromMirror(lt.NodeLab)
	if n, err := e.Service.WorkerRoom(ctx, lt.RepoID); err != nil || n == 0 {
		t.Fatalf("before: %d %v", n, err)
	}
	until, said := inHours(2)
	e.Nodes.Maintain(lt.NodeLab, until, upgrade, false)
	_, err := e.Service.WorkerRoom(ctx, lt.RepoID)
	if r := refusal(t, err, 409, lifecycle.CodeNoSpace); r.Message != "No node takes another worker now: node lab is in maintenance until "+said+" (kernel upgrade)" {
		t.Fatal(r.Message)
	}
}

// A worker's memory follows its open items (qits-5866). In a window that keeps the containers it still gets more. One that a window has
// stopped is left alone until it runs again.
func TestTheMemoryOfAWorkerDuringAMaintenance(t *testing.T) {
	for name, stop := range map[string]bool{"it runs on": false, "it is stopped": true} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
			pass := clock(e)
			id := newScaledWorker(t, e, time.Now().UTC().Truncate(time.Microsecond), int32Ptr(15), int32Ptr(10240))
			w, container := setupWorkerContainer(t, e, id, 4096)
			for _, item := range []string{"1", "2", "3", "4", "5", "6", "7"} {
				addWorkerClaim(t, e, id, "qits-"+item, "TICKET", "IMPLEMENTING", false)
			}
			pass(3 * time.Minute)
			until, _ := inHours(2)
			e.Nodes.Maintain(lt.NodeLab, until, upgrade, stop)
			look := func(want int) {
				t.Helper()
				e.Service.ReconcileContainers(ctx)
				e.Service.ReconcileWorkerMemory(ctx, w.ID)
				if c, _, _ := e.Nodes.Container(container); c.MemoryMb != want || c.StoppedByMaintenance != (want == 4096) {
					t.Fatalf("%d MiB, stopped by it: %v, want %d", c.MemoryMb, c.StoppedByMaintenance, want)
				}
				if got := row(t, e, w.ID); (want == 4096) != strings.HasPrefix(str(got.RuntimeError), "stopped by the maintenance") {
					t.Fatalf("the row says %q", str(got.RuntimeError))
				}
			}
			if stop {
				look(4096)
				e.Nodes.EndMaintenance(lt.NodeLab)
			}
			look(5120)
		})
	}
}

// A worker's container that went in a window is not changed there. Its start waits, and has the memory of its open items then.
func TestTheContainerOfAWorkerGoesDuringAMaintenance(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	pass := clock(e)
	id := newScaledWorker(t, e, time.Now().UTC().Truncate(time.Microsecond), int32Ptr(15), int32Ptr(10240))
	w, container := setupWorkerContainer(t, e, id, 10240)
	addWorkerClaim(t, e, id, "qits-1", "TICKET", "IMPLEMENTING", false)
	pass(3 * time.Minute)
	until, said := inHours(2)
	e.Nodes.Maintain(lt.NodeLab, until, upgrade, false)
	gone(e, w)
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.QueuedAt == nil || !strings.HasPrefix(str(got.RuntimeError), "no space available: node lab is in maintenance until "+said) {
		t.Fatalf("%s queued %v %q", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.MemoryPuts) != 0 || len(n.Starts) != 0 {
			t.Fatalf("memory %v, starts %v", n.MemoryPuts, n.Starts)
		}
	})
	e.Nodes.EndMaintenance(lt.NodeLab)
	pass(2 * time.Minute)
	e.Service.StartWaiting(ctx)
	runs(t, e, w.ID)
	if c, _, _ := e.Nodes.Container(container); c.MemoryMb != 4096 || c.State != nodescontrol.StateRunning {
		t.Fatalf("%+v", c)
	}
}

// A workspace that is no desk stays, whatever room there is elsewhere.
func TestOnlyTheDeskLeavesANodeInMaintenance(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	w := startedOnNodes(t, e)
	until, said := inHours(2)
	stops(e, until, w.ID)
	e.Service.ReconcileContainers(ctx)
	held(t, e, w, said)
}

// A desk that waits for the end of a window is told of once, with until when, and its issue closes with the window.
func TestADeskThatAMaintenanceStopsIsToldOf(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	filed := &issues{}
	d, _, look := told(t, e, filed)
	until, said := inHours(6)
	stops(e, until, d.ID)
	e.Service.ReconcileContainers(ctx)
	look(0)
	look(4 * time.Minute)
	if len(filed.filed) != 0 {
		t.Fatalf("too early: %+v", filed.filed)
	}
	look(2 * time.Minute)
	look(time.Minute)
	if len(filed.filed) != 1 || !strings.HasPrefix(filed.filed[0].title, "The desk of billing is stopped by the maintenance of its node since ") ||
		!strings.Contains(filed.filed[0].text, "waits for the end of the maintenance of node nas (until "+said+" (kernel upgrade)). ") || filed.filed[0].resolved != "" {
		t.Fatalf("%+v", filed.filed)
	}
	e.Nodes.EndMaintenance(lt.NodeNas)
	e.Service.ReconcileContainers(ctx)
	look(time.Minute)
	look(time.Minute)
	if len(filed.filed) != 1 || filed.filed[0].resolved != "The maintenance does not keep the desk from running any more." {
		t.Fatalf("%+v", filed.filed)
	}
}
