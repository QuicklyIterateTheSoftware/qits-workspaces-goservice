package lifecycle_test

import (
	"context"
	"errors"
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

// Who comes first for the memory of a node (qits-5823, precedence.go).

const (
	forTheDesk = "What is free there goes first to the project workspace "
	forTheLong = ", which has waited longest"
)

// desk is a project workspace that runs, with an agent.
func desk(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	e.Service.Settings.ProjectContainerMemoryMb = 3072
	w, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	runs(t, e, w.ID)
	agentOn(t, e, w.ID, true)
	return row(t, e, w.ID)
}

// runs has the daemon of a container that was requested connect.
func runs(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	eventually(t, "PROVISIONING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: id, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(id, daemonVersion)
	e.Service.Provisioned(id, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusRunning.String() })
}

func hasEnded(e *lt.Env, container string) {
	code := 0
	e.Nodes.Set(container, func(c *nodescontrol.Container) { c.ExitCode = &code })
}

// The memory of 12400 MiB takes the desk and one workspace, or two workspaces without the desk. Whatever way the desk loses its
// container, neither a workspace that waits, tried by either of two processes, nor a new one gets its place.
func TestTheDeskKeepsItsPlace(t *testing.T) {
	for mode, percentages := range map[string]bool{"with percentages": true, "without percentages": false} {
		for name, end := range map[string]struct {
			lose, comeBack func(t *testing.T, e *lt.Env, d store.Workspace)
		}{
			"recreated": {func(t *testing.T, e *lt.Env, d store.Workspace) { recreate(t, e, d.ID) },
				func(t *testing.T, e *lt.Env, d store.Workspace) {
					hasEnded(e, d.ContainerID.String())
					e.Service.StartWaiting(ctx)
				}},
			"renewed": {func(t *testing.T, e *lt.Env, d store.Workspace) {
				if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
					t.Fatal(err)
				}
			}, func(t *testing.T, e *lt.Env, d store.Workspace) {
				if _, err := e.Service.Start(ctx, d.ID); err != nil {
					t.Fatal(err)
				}
			}},
			"gone": {func(t *testing.T, e *lt.Env, d store.Workspace) {
				e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
			}, func(_ *testing.T, e *lt.Env, _ store.Workspace) { e.Service.ReconcileContainers(ctx) }},
		} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				e := onNodes(t, lt.NodeNas)
				if percentages {
					e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: 31}
				} else {
					e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 1000, MemoryMaxBytes: (1000 + 12400) << 20}}
				}
				pass := clock(e)
				d := desk(t, e)
				w := startedOnNodes(t, e)
				recreate(t, e, w.ID)
				e.Daemons.Disconnect(w.ID)
				e.Nodes.Forget(w.ContainerID.String())
				ours(e, "c1", 6144)
				e.Service.StartWaiting(ctx)
				waits(t, e, w.ID, "no space available")
				other := otherProcess(t, e)
				other.Subject, other.TargetReserves = lt.Subject, e.Reserves
				asked := len(e.Nodes.WorkspacePuts())

				end.lose(t, e, d)
				e.Daemons.Disconnect(d.ID)
				for range 3 {
					pass(2*time.Minute + time.Second)
					if name != "recreated" { // there it would start the desk after the 2 minutes
						other.StartWaiting(ctx)
						e.Service.StartWaiting(ctx)
						waits(t, e, w.ID, forTheDesk+d.WorkspaceID)
					}
				}
				fresh := slot(t, e)
				_, err := e.Service.Start(ctx, fresh.ID)
				refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
				if got := row(t, e, fresh.ID); (got.QueuedAt != nil) != percentages {
					t.Fatalf("queued %v: %s", got.QueuedAt, str(got.RuntimeError))
				}
				if n := len(e.Nodes.WorkspacePuts()); n != asked {
					t.Fatalf("asked %d times while the desk had no container", n-asked)
				}
				end.comeBack(t, e, d)
				if name != "gone" { // that row stays RUNNING, and its daemon comes back
					runs(t, e, d.ID)
				}
				if got := row(t, e, d.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.QueuedAt != nil {
					t.Fatalf("the desk: %s %s", got.RuntimeStatus, str(got.RuntimeError))
				}
				if c, _, ok := e.Nodes.Container(row(t, e, d.ID).ContainerID.String()); !ok || c.State != nodescontrol.StateRunning {
					t.Fatalf("the desk's container: %+v", c)
				}
				waits(t, e, w.ID, "no space available")
				pass(2*time.Minute + time.Second)
				e.Nodes.Forget("c1")
				e.Service.StartWaiting(ctx)
				eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
			})
		}
	}
}

// The desk goes while another start, which was let past to be prepared, is about to ask for its container.
func TestADeskThatStopsDuringAnotherStart(t *testing.T) {
	e := shared(t, 20) // 8000 MiB
	d := desk(t, e)
	stopped := false
	e.Nodes.BeforePrepare = func() {
		if !stopped {
			stopped = true
			if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
				t.Error(err)
			}
		}
	}
	asked := len(e.Nodes.WorkspacePuts())
	startRefused(t, e, forTheDesk)
	if n := len(e.Nodes.WorkspacePuts()); !stopped || n != asked {
		t.Fatalf("stopped %v, asked %d times", stopped, n-asked)
	}
	if _, err := e.Service.Start(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	runs(t, e, d.ID)
}

// A desk that nobody wants to run keeps nothing.
func TestAStoppedDeskWithoutAgentsKeepsNothing(t *testing.T) {
	e := shared(t, 20)
	d := desk(t, e)
	if err := e.Service.Stop(ctx, d.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	pass := clock(e)
	w := startRefused(t, e, forTheDesk)
	pass(2 * time.Minute)
	if _, err := e.Service.DB.Exec(ctx, "update agent_worktree set run_state = 'STOPPED' where workspace_id = $1", d.ID); err != nil {
		t.Fatal(err)
	}
	startsNow(t, e, store.Workspace{ID: w.ID})
}

// waitingWorker is a worker's workspace of 10240 MiB whose start waits.
func waitingWorker(t *testing.T, e *lt.Env, why string) store.Workspace {
	t.Helper()
	e.Service.Settings.WorkerContainerMemoryMb = 10240
	w := slot(t, e)
	id := newWorker(t, e)
	if _, err := q(e).SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &w.ID, AgentID: id}); err != nil {
		t.Fatal(err)
	}
	_, err := e.Service.Start(ctx, w.ID)
	refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	return waits(t, e, w.ID, why)
}

// Smaller ones that keep coming do not pass a large start that waits: what becomes free is kept until it is enough.
func TestALargeStartDoesNotStarve(t *testing.T) {
	e := shared(t, 50) // 20000 MiB
	pass := clock(e)
	for _, c := range []string{"c1", "c2", "c3"} {
		ours(e, c, 6144)
	}
	large := waitingWorker(t, e, percentIs)
	pass(time.Second)
	small := startRefused(t, e, percentIs)
	e.Nodes.Forget("c1") // 7712 MiB are left
	for range 5 {
		pass(2*time.Minute + time.Second)
		e.Service.StartWaiting(ctx)
		waits(t, e, small.ID, forTheLong)
		waits(t, e, large.ID, percentIs)
		startRefused(t, e, forTheLong)
	}
	if c, err := e.Service.Capacity(ctx); err != nil || c.Grantable != 0 || !strings.Contains(c.Targets[len(c.Targets)-1].Detail, "10240 MiB of it are kept for the workspace "+large.WorkspaceID) {
		t.Fatalf("%+v %v", c, err)
	}
	e.Nodes.Forget("c2")
	pass(2*time.Minute + time.Second)
	e.Service.StartWaiting(ctx)
	eventually(t, "PROVISIONING", func() bool { return status(t, e, large.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	waits(t, e, small.ID, "no space available")
	e.Nodes.Forget("c3")
	pass(2*time.Minute + time.Second)
	e.Service.StartWaiting(ctx)
	eventually(t, "PROVISIONING", func() bool { return status(t, e, small.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
}

// One that the percentage can never take, or not beside the desk, blocks nobody.
func TestAStartThatCannotFitBlocksNobody(t *testing.T) {
	e := shared(t, 32) // 12800 MiB, 9728 beside the desk
	desk(t, e)
	large := waitingWorker(t, e, percentIs)
	startedOnNodes(t, e)
	waits(t, e, large.ID, percentIs)
}

// The percentages are switched on after the start read the node.
func TestAStartWaitsWhenThePercentagesAreSwitchedOnMeanwhile(t *testing.T) {
	for name, free := range map[string]int64{"the percentage is full": 40000, "the preparation is refused": 100} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			roomFor(e, 2)
			on := false
			e.Nodes.BeforePrepare = func() {
				if !on {
					on = true
					e.Nodes.Snapshot(func(n *lt.NodesControl) {
						n.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, OthersMb: 40000 - free, Percent: 1}
					})
				}
			}
			w := startRefused(t, e, "is the reason")
			share(e, func(s *lt.Share) { s.OthersMb, s.Percent = 0, 50 })
			pass := clock(e)
			pass(5 * time.Minute)
			startsNow(t, e, store.Workspace{ID: w.ID})
		})
	}
}

// noNodes is a nodes-control whose nodes cannot be read once it refused a start.
type noNodes struct {
	lifecycle.Containers
	refused bool
}

func (n *noNodes) StartContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	c, err := n.Containers.StartContainer(ctx, id)
	n.refused = err != nil
	return c, err
}

func (n *noNodes) ListNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	if n.refused {
		return nil, errors.New("nodes-control does not answer")
	}
	return n.Containers.ListNodes(ctx)
}

func TestAContainerThatWentWaitsAlsoWhenTheNodesCannotBeRead(t *testing.T) {
	e := shared(t, 50)
	w := startedOnNodes(t, e)
	another(e, "c1", 36000)
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Daemons.Disconnect(w.ID)
	e.Service.Containers = &noNodes{Containers: e.Service.Containers}
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil {
		t.Fatalf("%s queued %v %s", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
	}
}

// A start that waits for hours is made ready again every hour, which takes 100 seconds here, and its turn does not lapse for that.
func TestAStartKeepsItsTurnForHours(t *testing.T) {
	e := shared(t, 50)
	now := time.Now()
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	another(e, "c1", 36000)
	w := startRefused(t, e, memoryIs)
	e.Nodes.BeforePrepare = func() { now = now.Add(100 * time.Second) }
	begin, last, asked := now, now, 1
	for now.Sub(begin) < 200*time.Minute {
		now = now.Add(10 * time.Second)
		before := now
		e.Service.StartWaiting(ctx)
		if _, n := requests(e); n != asked {
			if n != asked+1 || before.Sub(last) >= 3*time.Minute {
				t.Fatalf("asked %d times more, %s after the last time", n-asked, before.Sub(last))
			}
			last, asked = before, n
		}
	}
	if n := len(e.Nodes.PreparePuts()); n != 4 {
		t.Fatalf("made ready %d times, want 4", n)
	}
	e.Nodes.Forget("c1")
	now = now.Add(3 * time.Minute)
	startsNow(t, e, store.Workspace{ID: w.ID})
}
