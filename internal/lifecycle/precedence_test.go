package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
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

// Without percentages, the container of a worker that went is started again by nodes-control alone, whatever the split says, also while a
// desk has none. Only when the worker would fit but for the desk it is refused, and then it waits and starts later.
func TestAWorkerWhoseContainerWentWhileADeskIsAway(t *testing.T) {
	for name, c := range map[string]struct {
		room  int64
		waits bool
	}{
		"the node is short anyway": {3000, false},
		"both fit":                 {3072 + 6144, false},
		"the desk is the reason":   {3072 + 6143, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			split(e, 12400)
			pass := clock(e)
			d := desk(t, e)
			w := startedOnNodes(t, e)
			split(e, c.room)
			if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
				t.Fatal(err)
			}
			e.Daemons.Disconnect(d.ID)
			e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
			e.Service.ReconcileContainers(ctx)
			got := row(t, e, w.ID)
			if !c.waits {
				if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || len(e.Nodes.Starts) != 1 {
					t.Fatalf("%s %s, asked %d times", got.RuntimeStatus, str(got.RuntimeError), len(e.Nodes.Starts))
				}
				return
			}
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil || len(e.Nodes.Starts) != 0 ||
				!strings.Contains(str(got.RuntimeError), forTheDesk+d.WorkspaceID) || !strings.HasSuffix(str(got.RuntimeError), itself) {
				t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
			}
			e.Daemons.Disconnect(w.ID)
			if _, err := e.Service.Start(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			runs(t, e, d.ID)
			pass(2 * time.Minute)
			e.Service.StartWaiting(ctx)
			if got = row(t, e, w.ID); got.QueuedAt == nil {
				t.Fatalf("it does not wait any more: %s", str(got.RuntimeError))
			}
			split(e, 12400)
			pass(2 * time.Minute)
			e.Service.StartWaiting(ctx)
			if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || *got.ContainerID != *w.ContainerID {
				t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

// oursOn is another workspace's container of this service on node.
func oursOn(e *lt.Env, node, id string, memoryMb int) {
	e.Nodes.Add(nodescontrol.Container{ID: id, Consumer: lifecycle.Consumer, Reference: ref(id), Node: nodescontrol.NodeRef{Target: node},
		MemoryMb: memoryMb, Wanted: "running", State: nodescontrol.StateRunning})
}

// The longest waiting start keeps memory on one of two nodes, the one with the most room, for every process. A smaller one gets the other.
func TestTheLongestWaitingKeepsOneNode(t *testing.T) {
	for most, other := range map[string]string{lt.NodeNas: lt.NodeLab, lt.NodeLab: lt.NodeNas} {
		t.Run(most, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas, lt.NodeLab)
			for _, n := range []string{lt.NodeNas, lt.NodeLab} {
				e.Nodes.Shares[n] = &lt.Share{UsableMb: 40000, Percent: 50}
			}
			pass := clock(e)
			oursOn(e, most, "c1", 12000)
			oursOn(e, other, "c2", 12500)
			large := waitingWorker(t, e, "no space available")
			pass(time.Second)
			second := otherProcess(t, e)
			second.Subject, second.TargetReserves = lt.Subject, e.Reserves
			small := slot(t, e)
			if _, err := second.Start(ctx, small.ID); err != nil {
				t.Fatal(err)
			}
			if got := row(t, e, small.ID); str(got.Node) != other {
				t.Fatalf("on %s", str(got.Node))
			}
			startRefused(t, e, "no space available")
			e.Nodes.Forget("c1")
			pass(2*time.Minute + time.Second)
			e.Service.StartWaiting(ctx)
			if got := row(t, e, large.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || str(got.Node) != most {
				t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

// The longest waiting start holds back others for an hour, whether the percentage or the memory of the node is short. Then they pass it,
// and it still starts when it fits.
func TestTheLongestWaitingHoldsBackForAnHour(t *testing.T) {
	for name, fill := range map[string]func(e *lt.Env, id string, mb int){"the percentage": ours, "the memory": another} {
		t.Run(name, func(t *testing.T) {
			e := shared(t, 50) // 20000 MiB
			mb := 12000
			if name == "the memory" {
				mb = 32000
			}
			fill(e, "c1", mb) // 8000 MiB are left
			pass := clock(e)
			large := waitingWorker(t, e, "no space available")
			pass(time.Second)
			small := startRefused(t, e, forTheLong)
			for range 28 { // 59 minutes and 30 seconds
				pass(2*time.Minute + 7*time.Second)
				e.Service.StartWaiting(ctx)
				waits(t, e, small.ID, forTheLong)
			}
			pass(2*time.Minute + 7*time.Second)
			e.Service.StartWaiting(ctx)
			if got := row(t, e, small.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
				t.Fatalf("after an hour: %s", str(got.RuntimeError))
			}
			waits(t, e, large.ID, "no space available")
			e.Nodes.Forget("c1")
			pass(2*time.Minute + time.Second)
			e.Service.StartWaiting(ctx)
			if got := row(t, e, large.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
				t.Fatalf("it does not start though it fits: %s", str(got.RuntimeError))
			}
		})
	}
}

// While a desk that failed keeps its memory, nobody asks for it. A start that waits for the memory of the node asks for both, so the turn
// does not lapse, and gets nothing of the desk's.
func TestTheTurnIsKeptWhileADeskFailed(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	d := desk(t, e)
	another(e, "c1", 32000) // 4928 MiB are free beside the desk, 8000 without it
	w := startRefused(t, e, memoryIs)
	fails(t, e, d.ID)
	last, asked := time.Duration(0), len(e.Nodes.WorkspacePuts())
	for at := 10 * time.Second; at < 14*time.Minute; at += 10 * time.Second {
		pass(10 * time.Second)
		e.Service.StartWaiting(ctx)
		waits(t, e, w.ID, "")
		puts := e.Nodes.WorkspacePuts()
		if len(puts) != asked {
			if p := puts[len(puts)-1]; p.ID != puts[1].ID || p.Request.MemoryMb != 6144+3072 || len(puts) != asked+1 {
				t.Fatalf("%d requests more, for %d MiB", len(puts)-asked, p.Request.MemoryMb)
			}
			last, asked = at, len(puts)
			waits(t, e, w.ID, forTheDesk+d.WorkspaceID)
		} else if at-last >= 3*time.Minute {
			t.Fatalf("not asked for %s: the turn lapsed", at-last)
		}
	}
	if last == 0 {
		t.Fatal("never asked")
	}
}

// freeing is a nodes-control where memory becomes free between the measurement and the request for both.
type freeing struct {
	lifecycle.Containers
	free func()
}

func (f *freeing) PutContainer(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, bool, error) {
	if r.MemoryMb == 6144+3072 {
		f.free()
	}
	return f.Containers.PutContainer(ctx, id, r)
}

// Both fit all of a sudden: the workspace gets its own size, and the desk has its memory.
func TestAStartThatIsGrantedTheMemoryOfBoth(t *testing.T) {
	e := shared(t, 24) // 9600 MiB: the two, and no more
	pass := clock(e)
	d := desk(t, e)
	another(e, "c1", 32000)
	w := startRefused(t, e, memoryIs)
	fails(t, e, d.ID)
	e.Service.Containers = &freeing{e.Service.Containers, func() { e.Nodes.Forget("c1") }}
	pass(2*time.Minute + time.Second)
	e.Service.StartWaiting(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("%s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	if c, _, _ := e.Nodes.Container(got.ContainerID.String()); c.MemoryMb != 6144 {
		t.Fatalf("it has %d MiB", c.MemoryMb)
	}
	if _, err := e.Service.Start(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	runs(t, e, d.ID)
}

// moment is a nodes-control where something happens at a point between the measurements and the requests: before the first request for
// a workspace's container, or before the n-th read of the containers or of the percentages.
type moment struct {
	lifecycle.Containers
	at    string
	n     int
	event func()
}

func (m *moment) reach(point string) {
	if m.at != point || m.event == nil {
		return
	}
	if m.n--; m.n <= 0 {
		event := m.event
		m.event = nil
		event()
	}
}

func (m *moment) PutContainer(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, bool, error) {
	if !r.Job {
		m.reach("request")
	}
	return m.Containers.PutContainer(ctx, id, r)
}

func (m *moment) StartContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	m.reach("request")
	return m.Containers.StartContainer(ctx, id)
}

func (m *moment) GetContainer(ctx context.Context, id string) (nodescontrol.Container, bool, error) {
	m.reach("get")
	return m.Containers.GetContainer(ctx, id)
}

func (m *moment) ListAllotments(ctx context.Context, node string) ([]nodescontrol.ServiceMemory, error) {
	m.reach("percentages")
	return m.Containers.ListAllotments(ctx, node)
}

func (m *moment) ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error) {
	if consumer == "" {
		m.reach("containers")
	}
	return m.Containers.ListContainers(ctx, consumer)
}

// moments are all of them for one try of a waiting start, which measures three times: before it, when it chooses a node, and under the
// lock.
var moments = []moment{{at: "request"}, {at: "percentages", n: 1}, {at: "percentages", n: 2}, {at: "percentages", n: 3},
	{at: "containers", n: 1}, {at: "containers", n: 2}, {at: "containers", n: 3}}

// The memory of the node is short, and that of the desk becomes free in the moment of another start: its old container ends, after a
// recreate or a renewal, or it goes by itself. Whenever that is, the desk has its memory afterwards. 50 % leave enough for both, 24 %
// for no more than the two.
func TestNoMomentGivesTheMemoryOfTheDeskAway(t *testing.T) {
	set := func(e *lt.Env, d store.Workspace, state string) {
		e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) { c.State = state })
	}
	for name, c := range map[string]struct {
		// before is what happened to the desk before the try, event what does in the moment, back how the desk starts.
		before, event, back func(t *testing.T, e *lt.Env, d store.Workspace)
	}{
		"recreated": {
			func(t *testing.T, e *lt.Env, d store.Workspace) { recreate(t, e, d.ID) },
			func(_ *testing.T, e *lt.Env, d store.Workspace) { hasEnded(e, d.ContainerID.String()) },
			func(_ *testing.T, e *lt.Env, _ store.Workspace) { e.Service.StartWaiting(ctx) },
		},
		"renewed": {
			func(t *testing.T, e *lt.Env, d store.Workspace) {
				if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
					t.Fatal(err)
				}
				set(e, d, nodescontrol.StateStopping)
			},
			func(_ *testing.T, e *lt.Env, d store.Workspace) { set(e, d, nodescontrol.StateStopped) },
			func(t *testing.T, e *lt.Env, d store.Workspace) {
				if _, err := e.Service.Start(ctx, d.ID); err != nil {
					t.Errorf("the desk: %v", err)
				}
			},
		},
		"went": {
			func(*testing.T, *lt.Env, store.Workspace) {},
			func(_ *testing.T, e *lt.Env, d store.Workspace) { set(e, d, nodescontrol.StateGone) },
			func(_ *testing.T, e *lt.Env, _ store.Workspace) { e.Service.ReconcileContainers(ctx) },
		},
	} {
		for _, percent := range []int{50, 24} {
			for _, m := range moments {
				t.Run(fmt.Sprintf("%s/%d/%s%d", name, percent, m.at, m.n), func(t *testing.T) {
					e := shared(t, percent)
					pass := clock(e)
					d := desk(t, e)
					another(e, "c1", 32000) // 4928 MiB are free beside the desk, 8000 without it
					w := startRefused(t, e, memoryIs)
					c.before(t, e, d)
					if name != "went" {
						e.Daemons.Disconnect(d.ID)
					}
					// Below the 2 minutes that the desk waits for its old container, and above those of the worker's turn.
					pass(119 * time.Second)
					e.Service.StartWaiting(ctx)
					if _, err := e.Service.DB.Exec(ctx, "update workspace set queued_at = queued_at + interval '100 seconds' where id = $1", d.ID); err != nil {
						t.Fatal(err)
					}
					pass(2*time.Minute - 21*time.Second)
					m.Containers, m.event = e.Service.Containers, func() { c.event(t, e, d) }
					e.Service.Containers = &m
					for range 3 {
						e.Service.StartWaiting(ctx)
						if status(t, e, w.ID) != apigen.WorkspaceRuntimeStatusStopped.String() {
							t.Fatal("the worker took the memory of the desk")
						}
						pass(30 * time.Second)
					}
					if m.event != nil {
						m.event()
					}
					c.back(t, e, d)
					got := row(t, e, d.ID)
					if k, _, ok := e.Nodes.Container(got.ContainerID.String()); !ok || k.State != nodescontrol.StateRunning {
						t.Fatalf("the desk: %s %s, its container %s", got.RuntimeStatus, str(got.RuntimeError), k.State)
					}
				})
			}
		}
	}
}

// The same for the longest waiting start, which was recreated and whose old container ends in the moment of a smaller one that waits.
func TestNoMomentGivesTheMemoryOfTheLongestWaitingAway(t *testing.T) {
	for _, m := range moments {
		t.Run(fmt.Sprintf("%s%d", m.at, m.n), func(t *testing.T) {
			e := shared(t, 50)
			e.Service.Settings.WorkerContainerMemoryMb = 10240
			long := slot(t, e)
			if _, err := q(e).SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &long.ID, AgentID: newWorker(t, e)}); err != nil {
				t.Fatal(err)
			}
			startedOnNodes2(t, e, long.ID)
			long = row(t, e, long.ID)
			another(e, "c1", 28000) // 1760 MiB are free
			pass := clock(e)
			recreate(t, e, long.ID)
			e.Daemons.Disconnect(long.ID)
			pass(time.Second)
			small := startRefused(t, e, "no space available")
			pass(119 * time.Second)
			// It still waits for its old container, and the small one tries.
			if _, err := e.Service.DB.Exec(ctx, "update workspace set queued_at = queued_at + interval '60 seconds' where id in ($1, $2)", long.ID, small.ID); err != nil {
				t.Fatal(err)
			}
			pass(2 * time.Second)
			m.Containers, m.event = e.Service.Containers, func() { hasEnded(e, long.ContainerID.String()) }
			e.Service.Containers = &m
			e.Service.StartWaiting(ctx)
			waits(t, e, small.ID, "no space available")
			if m.event != nil {
				m.event()
			}
			pass(2 * time.Second)
			e.Service.StartWaiting(ctx)
			if got := row(t, e, long.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
				t.Fatalf("the longest waiting: %s %s", got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

// A container of a worker that went is not started again on the memory of the desk either, when that becomes free in the same moment: its
// start waits.
func TestNoMomentStartsAWorkerAgainOnTheMemoryOfTheDesk(t *testing.T) {
	for _, state := range []string{nodescontrol.StateStopping, nodescontrol.StateRunning} {
		for _, m := range []moment{{at: "request"}, {at: "percentages", n: 1}, {at: "containers", n: 1}, {at: "containers", n: 2}} {
			t.Run(fmt.Sprintf("%s/%s%d", state, m.at, m.n), func(t *testing.T) {
				e := shared(t, 50)
				d := desk(t, e)
				w := startedOnNodes(t, e)
				if state == nodescontrol.StateStopping {
					if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
						t.Fatal(err)
					}
				}
				set := func(id, state string) { e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = state }) }
				set(d.ContainerID.String(), state)
				e.Daemons.Disconnect(d.ID)
				gone(e, w)
				another(e, "c1", 32000)
				m.Containers, m.event = e.Service.Containers, func() { set(d.ContainerID.String(), nodescontrol.StateGone) }
				e.Service.Containers = &m
				e.Service.ReconcileContainers(ctx)
				waited := row(t, e, w.ID)
				if waited.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || waited.QueuedAt == nil {
					t.Fatalf("the worker: %s %s", waited.RuntimeStatus, str(waited.RuntimeError))
				}
				if state == nodescontrol.StateStopping {
					if _, err := e.Service.Start(ctx, d.ID); err != nil {
						t.Fatal(err)
					}
				}
				e.Service.ReconcileContainers(ctx)
				if k, _, _ := e.Nodes.Container(row(t, e, d.ID).ContainerID.String()); k.State != nodescontrol.StateRunning {
					t.Fatalf("the desk's container is %s", k.State)
				}
			})
		}
	}
}

// The node comes back in the moment of the request, and nobody could tell its room before: the worker gives the memory of the desk back.
func TestANodeThatComesBackInTheMomentKeepsTheDesksMemory(t *testing.T) {
	e := shared(t, 50)
	pass := clock(e)
	d := desk(t, e)
	another(e, "c1", 32000)
	w := startRefused(t, e, memoryIs)
	gone(e, d)
	node := func(state string) { e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].State = state }) }
	node("lost")
	e.Service.Containers = &moment{Containers: e.Service.Containers, at: "request", event: func() { node("current") }}
	pass(2*time.Minute + time.Second)
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, forTheDesk+d.WorkspaceID)
	e.Service.ReconcileContainers(ctx)
	if k, _, _ := e.Nodes.Container(d.ContainerID.String()); k.State != nodescontrol.StateRunning {
		t.Fatalf("the desk's container is %s", k.State)
	}
}
