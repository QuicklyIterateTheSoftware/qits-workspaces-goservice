package lifecycle_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The memory percentages of nodes-control (qits-5808, allotments.go).

const (
	percentIs = "The percentage of the workspaces on node nas is the reason, not its memory"
	memoryIs  = "The memory of node nas is the reason, not the percentage of the workspaces"
	byShare   = "; it starts by itself once the workspaces may use enough memory there again"
)

// shared is an Env that places on nas, where the percentages apply: this service may use percent of 40000 MiB. The split of
// capacity.go would leave no workspace any room there.
func shared(t *testing.T, percent int) *lt.Env {
	t.Helper()
	e := onNodes(t, lt.NodeNas)
	e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: percent}
	roomFor(e, 0)
	return e
}

func share(e *lt.Env, change func(*lt.Share)) {
	e.Nodes.Snapshot(func(n *lt.NodesControl) { change(n.Shares[lt.NodeNas]) })
}

// ours is another workspace's container of this service on nas.
func ours(e *lt.Env, id string, memoryMb int) {
	e.Nodes.Add(nodescontrol.Container{ID: id, Consumer: lifecycle.Consumer, Reference: ref(id), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: memoryMb, Wanted: "running", State: nodescontrol.StateRunning})
}

// startRefused starts a new workspace that nas has no room for, and checks that it waits and says why.
func startRefused(t *testing.T, e *lt.Env, why string) store.Workspace {
	t.Helper()
	w := slot(t, e)
	_, err := e.Service.Start(ctx, w.ID)
	if r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace); !strings.Contains(r.Message, why) {
		t.Fatalf("refused with %q, want %q", r.Message, why)
	}
	return waits(t, e, w.ID, why)
}

func requests(e *lt.Env) (prepared, asked int) {
	return len(e.Nodes.PreparePuts()), len(e.Nodes.WorkspacePuts())
}

func wantRequests(t *testing.T, e *lt.Env, prepared, asked int) {
	t.Helper()
	if p, a := requests(e); p != prepared || a != asked {
		t.Fatalf("%d preparations and %d requests for the workspace, want %d and %d", p, a, prepared, asked)
	}
}

// The workspaces have used their percentage up, and the node has memory: the workspace is prepared, by jobs, and starts once the
// percentage allows it.
func TestAWorkspaceIsPreparedPastThePercentage(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	e.FillFromMirror(lt.NodeLab)
	pass := clock(e)
	e.Nodes.Shares[lt.NodeLab] = &lt.Share{UsableMb: 40000, Percent: 50}
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeLab},
		MemoryMb: 20000, Wanted: "running", State: nodescontrol.StateRunning})
	w := slot(t, e)
	_, err := e.Service.Start(ctx, w.ID)
	refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	got := waits(t, e, w.ID, "The percentage of the workspaces on node lab is the reason, not its memory")
	if !strings.HasSuffix(str(got.RuntimeError), byShare) {
		t.Fatal(str(got.RuntimeError))
	}
	jobs := append(e.Nodes.PreparePuts(), e.Nodes.FillPuts()...)
	if len(jobs) != 2 || !jobs[0].Request.Job || !jobs[1].Request.Job {
		t.Fatalf("prepared and filled by %+v", jobs)
	}
	for _, j := range jobs {
		if c, _, ok := e.Nodes.Container(j.ID); !ok || c.ExitCode == nil || *c.ExitCode != 0 {
			t.Fatalf("%s did not run: %+v", j.Request.Reference, c)
		}
	}
	if p := e.Nodes.WorkspacePuts(); len(p) != 1 || p[0].Request.Job {
		t.Fatalf("the workspace has to stay permanent: %+v", p)
	}
	// No free memory helps, so nobody is asked meanwhile.
	for range 5 {
		pass(time.Minute + time.Second)
		e.Service.StartWaiting(ctx)
	}
	wantRequests(t, e, 1, 1)
	waits(t, e, w.ID, "their other containers have 20000 MiB of it")
	e.Nodes.Forget("c1")
	e.Service.StartWaiting(ctx)
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 2 || puts[0].ID != puts[1].ID || len(e.Nodes.PreparePuts()) != 1 || len(e.Nodes.FillPuts()) != 1 {
		t.Fatalf("%d requests, %d preparations, %d fillings", len(puts), len(e.Nodes.PreparePuts()), len(e.Nodes.FillPuts()))
	}
	inDirectory(t, puts[1], w.ID)
}

// The memory of the node is short, not the percentage: the start asks again with the same id within the 3 minutes that keep its
// turn, never twice within a minute, whoever asks.
func TestAStartKeepsItsTurn(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	another(e, "c1", 36000)
	w := startRefused(t, e, memoryIs)
	if !strings.HasSuffix(str(w.RuntimeError), itself) {
		t.Fatal(str(w.RuntimeError))
	}
	last, asked := time.Duration(0), 1
	for at := 10 * time.Second; at <= 20*time.Minute; at += 10 * time.Second {
		pass(10 * time.Second)
		e.Service.StartWaiting(ctx)
		e.Service.ReconcileContainers(ctx)
		if at-last < time.Minute {
			_, err := e.Service.Start(ctx, w.ID) // a person, or the scheduler
			refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
		}
		if _, n := requests(e); n != asked {
			if n != asked+1 || at-last < time.Minute || at-last > 150*time.Second {
				t.Fatalf("asked %d times more after %s", n-asked, at-last)
			}
			last, asked = at, n
		} else if at-last > 150*time.Second {
			t.Fatalf("not asked for %s", at-last)
		}
	}
	for _, p := range e.Nodes.WorkspacePuts() {
		if p.ID != e.Nodes.WorkspacePuts()[0].ID {
			t.Fatal("it asked with another id")
		}
	}
	if n := len(e.Nodes.PreparePuts()); n != 1 {
		t.Fatalf("prepared %d times", n)
	}
	waits(t, e, w.ID, memoryIs)
	pass(time.Minute)
	e.Nodes.Forget("c1")
	startsNow(t, e, store.Workspace{ID: w.ID})
}

// The turn goes by the id, also that of a preparation that was refused.
func TestARefusedPreparationKeepsItsID(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	another(e, "c1", 39900)
	w := startRefused(t, e, memoryIs)
	pass(2*time.Minute + time.Second)
	e.Service.StartWaiting(ctx)
	wantRequests(t, e, 2, 0)
	if p := e.Nodes.PreparePuts(); p[0].ID != p[1].ID {
		t.Fatal("the second preparation has another id")
	}
	pass(time.Minute + time.Second)
	e.Nodes.Forget("c1")
	startsNow(t, e, store.Workspace{ID: w.ID})
}

// The row of this service decides alone: neither the split nor the targets of qits-system count, and the percentage is a limit.
func TestTheRowReplacesTheSplit(t *testing.T) {
	for name, noTargets := range map[string]bool{"a split without room": false, "qits-system away": true} {
		t.Run(name, func(t *testing.T) {
			e := shared(t, 50)
			if noTargets {
				e.Reserves.Err = http.ErrServerClosed
			}
			c, err := e.Service.Capacity(ctx)
			if err != nil || c.Grantable != 3 {
				t.Fatalf("%+v %v", c, err)
			}
			n := c.Targets[len(c.Targets)-1]
			if n.PartitionMb != nil || n.ReleaseReserveMb != nil || n.FreeMb == nil || *n.FreeMb != 40000 {
				t.Fatalf("%+v", n)
			}
			startedOnNodes(t, e)
			ours(e, "c1", 6144)
			ours(e, "c2", 6144)
			if c, err = e.Service.Capacity(ctx); err != nil || c.Grantable != 0 || c.Held != 3 {
				t.Fatalf("%+v %v", c, err)
			}
			if d := c.Targets[len(c.Targets)-1].Detail; !strings.Contains(d, percentIs) || !strings.Contains(d, "is 50 %, which is 20000 MiB") {
				t.Fatal(d)
			}
			startRefused(t, e, percentIs)
			// The memory of the node, not the percentage.
			share(e, func(s *lt.Share) { s.Percent, s.OthersMb = 100, 18000 })
			if c, err = e.Service.Capacity(ctx); err != nil || c.Grantable != 0 || !strings.Contains(c.Targets[len(c.Targets)-1].Detail, memoryIs) {
				t.Fatalf("%+v %v", c, err)
			}
		})
	}
}

// Without a row the workspaces get nothing there, and say so.
func TestANodeWithoutAPercentageForTheWorkspaces(t *testing.T) {
	e := shared(t, -1)
	pass := clock(e)
	w := startRefused(t, e, percentIs)
	pass(time.Hour)
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, "the workspaces have no percentage of the memory of node nas, so they get nothing there")
	share(e, func(s *lt.Share) { s.Percent = 20 })
	startsNow(t, e, store.Workspace{ID: w.ID})
}

// The container that a start replaces is not counted against it.
func TestAStoppedWorkspaceTakesItsOwnPlaceAgain(t *testing.T) {
	e := shared(t, 16) // 6400 MiB, one workspace
	w := startedOnNodes(t, e)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Disconnect(w.ID)
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateStopping })
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if p := e.Nodes.WorkspacePuts(); len(p) != 2 || p[0].ID != p[1].ID {
		t.Fatalf("%+v", p)
	}
}

// Another node that has room goes first; the full one is asked only when none has.
func TestANodeWithRoomGoesBeforeOneThatIsFull(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: 10}
	if w := startedOnNodes(t, e); str(w.Node) != lt.NodeLab {
		t.Fatalf("on %s", str(w.Node))
	}
	wantRequests(t, e, 1, 1)
}

func TestARequestThatIsTooLargeIsNotAskedAgain(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	e.Nodes.TooLarge[lt.NodeNas] = true
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		pass(2 * time.Minute)
		e.Service.StartWaiting(ctx)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || got.QueuedAt != nil || !strings.HasPrefix(str(got.RuntimeError), "WORKSPACE_REQUEST_TOO_LARGE: ") {
		t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	wantRequests(t, e, 1, 1)
}

// A container that went and cannot come back for the memory of its node waits for it too.
func TestAContainerThatWentWaitsForMemory(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	w := startedOnNodes(t, e)
	another(e, "c1", 36000)
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Daemons.Disconnect(w.ID)
	e.Service.ReconcileContainers(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil || !strings.HasSuffix(str(got.RuntimeError), memoryIs+itself) {
		t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	pass(time.Minute + time.Second)
	e.Nodes.Forget("c1")
	e.Service.StartWaiting(ctx)
	if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || *got.ContainerID != *w.ContainerID {
		t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}

func TestAStopEndsTheWaitForAPercentage(t *testing.T) {
	e := shared(t, 0)
	w := startRefused(t, e, percentIs)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	share(e, func(s *lt.Share) { s.Percent = 100 })
	waitsNoMore(t, e, w.ID, 1)
}

// On a node that is off, the split keeps the memory of the releases, whatever another node does, and nothing is queued: also when
// the percentages are switched off between two reads.
func TestWithoutPercentagesTheSplitStays(t *testing.T) {
	for name, set := range map[string]func(e *lt.Env){
		"no node has them": func(e *lt.Env) { delete(e.Nodes.Shares, lt.NodeNas) },
		"another node has": func(e *lt.Env) {
			delete(e.Nodes.Shares, lt.NodeNas)
			e.Nodes.Shares[lt.NodeLab] = &lt.Share{UsableMb: 40000, Percent: 100}
		},
		"switched off by now": func(e *lt.Env) { share(e, func(s *lt.Share) { s.Off = true }) },
	} {
		t.Run(name, func(t *testing.T) {
			e := shared(t, 100)
			set(e)
			w := slot(t, e)
			_, err := e.Service.Start(ctx, w.ID)
			if r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace); !strings.Contains(r.Message, "its partition is 0 MiB") || strings.Contains(r.Message, "percentage") {
				t.Fatal(r.Message)
			}
			waitsNoMoreButSays(t, e, w.ID)
			wantRequests(t, e, 0, 0)
			c, err := e.Service.Capacity(ctx)
			if err != nil || c.Grantable != 0 || c.Targets[len(c.Targets)-1].PartitionMb == nil {
				t.Fatalf("%+v %v", c, err)
			}
			if name == "no node has them" && e.Nodes.AllotmentReads != 0 {
				t.Fatal("a nodes-control that does not know the call was asked for the percentages")
			}
			// With room in the split it starts, and only the preparation says that it is a job.
			roomFor(e, 1)
			startedOnNodes(t, e)
			if e.Nodes.WorkspacePuts()[0].Request.Job || !slices.ContainsFunc(e.Nodes.PreparePuts(), func(p lt.Put) bool { return p.Request.Job }) {
				t.Fatal("job")
			}
		})
	}
}

func waitsNoMoreButSays(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	if w := row(t, e, id); w.QueuedAt != nil || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || w.RuntimeError == nil {
		t.Fatalf("row: %s %s queued %v", w.RuntimeStatus, str(w.RuntimeError), w.QueuedAt)
	}
}
