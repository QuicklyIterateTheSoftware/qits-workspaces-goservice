package lifecycle_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The starts that wait for the workspace's old container to end, and for room (qits-5432).

const itself = "; it starts by itself once a node has room"

// roomFor makes nas a node with room for n workspaces.
func roomFor(e *lt.Env, n int64) {
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 1000, NodeReserveBytes: 2 * gib,
		MemoryMaxBytes: (1000 + 2048 + n*6144) << 20}}
}

// onFullNode is a workspace that runs on nas, which has no room for another one.
func onFullNode(t *testing.T, nodes ...string) (*lt.Env, store.Workspace) {
	t.Helper()
	if len(nodes) == 0 {
		nodes = []string{lt.NodeNas}
	}
	e := onNodes(t, nodes...)
	roomFor(e, 1)
	return e, startedOnNodes(t, e)
}

// clock is a clock the test moves, for all of the services. What a start left running reads it too.
func clock(e *lt.Env, others ...*lifecycle.Service) (pass func(time.Duration)) {
	var passed atomic.Int64
	began := time.Now()
	for _, s := range append(others, e.Service) {
		lifecycle.SetClock(s, func() time.Time { return began.Add(time.Duration(passed.Load())) })
	}
	return func(d time.Duration) { passed.Add(int64(d)) }
}

func recreate(t *testing.T, e *lt.Env, id int64) string {
	t.Helper()
	done, err := e.Service.Recreate(ctx, id, "", "alice")
	if err != nil || done.ProcessID == "" || done.RequestedAt != nil {
		t.Fatalf("recreate: %+v %v", done, err)
	}
	return done.ProcessID
}

// waits checks that a start of the row waits, and says why.
func waits(t *testing.T, e *lt.Env, id int64, why string) store.Workspace {
	t.Helper()
	w := row(t, e, id)
	if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || w.QueuedAt == nil || w.CommissionedTokenID != nil ||
		w.Node != nil || !strings.Contains(str(w.RuntimeError), why) {
		t.Fatalf("does not wait for %q: %s %s, queued %v, token %s, node %s", why, w.RuntimeStatus, str(w.RuntimeError), w.QueuedAt,
			str(w.CommissionedTokenID), str(w.Node))
	}
	return w
}

// waitsNoMore checks that no start of the row waits, and that nothing starts it.
func waitsNoMore(t *testing.T, e *lt.Env, id int64, puts int) {
	t.Helper()
	e.Service.StartWaiting(ctx)
	if w := row(t, e, id); w.QueuedAt != nil || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || w.RuntimeError != nil {
		t.Fatalf("row: %s %s queued %v", w.RuntimeStatus, str(w.RuntimeError), w.QueuedAt)
	}
	if got := len(e.Nodes.WorkspacePuts()); got != puts {
		t.Fatalf("%d containers requested, want %d", got, puts)
	}
}

// startsNow runs one pass that starts the row in a new container, until RUNNING.
func startsNow(t *testing.T, e *lt.Env, old store.Workspace) store.Workspace {
	t.Helper()
	e.Daemons.Disconnect(old.ID)
	if e.Service.StartWaiting(ctx) {
		t.Fatal("it still waits for the old container")
	}
	w := row(t, e, old.ID)
	if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || w.QueuedAt != nil || w.RuntimeError != nil ||
		w.ContainerID == nil || old.ContainerID != nil && *w.ContainerID == *old.ContainerID {
		t.Fatalf("not started: %s %s queued %v container %v", w.RuntimeStatus, str(w.RuntimeError), w.QueuedAt, w.ContainerID)
	}
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, w.ID)
}

func count(list []string, name string) (n int) {
	for _, s := range list {
		if s == name {
			n++
		}
	}
	return n
}

// another is another consumer's container on nas.
func another(e *lt.Env, id string, memoryMb int) {
	e.Nodes.Add(nodescontrol.Container{ID: id, Consumer: "someone", Reference: ref(id), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: memoryMb, Wanted: "running", State: nodescontrol.StateRunning})
}

func TestARecreateOnAFullNodeStartsOnceTheOldContainerEnded(t *testing.T) {
	code := 137
	for name, end := range map[string]func(e *lt.Env, id string){
		"removed": func(e *lt.Env, id string) { e.Nodes.Forget(id) },
		"exited":  func(e *lt.Env, id string) { e.Nodes.Set(id, func(c *nodescontrol.Container) { c.ExitCode = &code }) },
	} {
		t.Run(name, func(t *testing.T) {
			e, w := onFullNode(t)
			agent := agentOn(t, e, w.ID, true)
			p := recreate(t, e, w.ID)
			got := waits(t, e, w.ID, "waiting to start: its old container on node nas is still ending")
			if got.ContainerID != nil {
				t.Fatalf("container %v", got.ContainerID)
			}
			if dto, err := e.Service.Get(ctx, w.ID); err != nil || dto.QueuedAt == nil || dto.RuntimeError == nil {
				t.Fatalf("shown: %+v %v", dto, err)
			}
			for range 2 {
				if !e.Service.StartWaiting(ctx) {
					t.Fatal("it does not wait for the old container")
				}
			}
			if n := len(e.Nodes.WorkspacePuts()); n != 1 {
				t.Fatalf("%d containers requested while the old one was ending", n)
			}
			if e.Service.Processes.ActiveFor(w.ID) != p {
				t.Fatal("the process ended while the start waited")
			}
			end(e, w.ContainerID.String())
			startsNow(t, e, w)
			proc, ok := e.Service.Processes.Find(p)
			if !ok {
				t.Fatal("no process")
			}
			if done, ok := proc.Done(); !done || !ok {
				t.Fatalf("the process of the recreate: done %v ok %v", done, ok)
			}
			// The agent machinery hears what it hears of any recreate: one stop, then the start.
			e.Agents.Read(func(a *lt.Agents) {
				if len(a.Stopped) != 1 || !strings.Contains(a.Stopped[0], "recreate by alice") {
					t.Fatalf("stopped: %v", a.Stopped)
				}
			})
			if names := e.Names(); len(e.Stops()) != 1 || count(names, "WorkspaceStarted") != 2 || count(names, "WorkspaceFailed") != 0 {
				t.Fatalf("events: %v", names)
			}
			if ids, err := e.Service.LiveAgentIDs(ctx, w.ID); err != nil || !slices.Equal(ids, []string{agent.String()}) {
				t.Fatalf("agents: %v %v", ids, err)
			}
		})
	}
}

// Also where both would fit, the new container starts after the old one.
func TestARecreateWaitsAlsoWhereBothWouldFit(t *testing.T) {
	e, w := onFullNode(t)
	roomFor(e, 3)
	recreate(t, e, w.ID)
	if !e.Service.StartWaiting(ctx) || len(e.Nodes.WorkspacePuts()) != 1 {
		t.Fatal("it did not wait")
	}
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
}

func TestAStartRightAfterADeleteWaits(t *testing.T) {
	e, w := onFullNode(t)
	if err := e.Service.Delete(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	waitsNoMore(t, e, w.ID, 1) // a delete alone starts nothing
	p, err := e.Service.Start(ctx, w.ID)
	if err != nil || p == "" {
		t.Fatal(p, err)
	}
	waits(t, e, w.ID, "its old container on node nas is still ending")
	if again, err := e.Service.Start(ctx, w.ID); err != nil || again != p {
		t.Fatalf("a second start: %q %v, want the first's %q", again, err, p)
	}
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
}

// An old container that never ends (its node offline, a stop that hangs) bounds the wait, not the count
// of its memory.
func TestAnOldContainerThatDoesNotEnd(t *testing.T) {
	t.Run("a full node", func(t *testing.T) {
		e, w := onFullNode(t)
		pass := clock(e)
		p := recreate(t, e, w.ID)
		pass(2*time.Minute - time.Second)
		if !e.Service.StartWaiting(ctx) {
			t.Fatal("it waited too short")
		}
		pass(time.Second)
		if e.Service.StartWaiting(ctx) {
			t.Fatal("it waited too long")
		}
		got := waits(t, e, w.ID, "no space available: 6144 MiB were asked for")
		if !strings.HasSuffix(str(got.RuntimeError), "; its old container on node nas has not ended yet"+itself) {
			t.Fatal(str(got.RuntimeError))
		}
		if n := len(e.Nodes.PreparePuts()) + len(e.Nodes.WorkspacePuts()); n != 2 {
			t.Fatalf("%d requests: the old container's memory was not counted", n)
		}
		proc, _ := e.Service.Processes.Find(p)
		if done, ok := proc.Done(); !done || ok {
			t.Fatalf("the process: done %v ok %v", done, ok)
		}
		// A start by hand says it at once, and does not end the wait.
		_, err := e.Service.Start(ctx, w.ID)
		if r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace); !strings.HasSuffix(r.Message, itself) {
			t.Fatal(r.Message)
		}
		waits(t, e, w.ID, "no space available")
		e.Nodes.Forget(w.ContainerID.String())
		startsNow(t, e, w)
	})
	t.Run("another node has room", func(t *testing.T) {
		e, w := onFullNode(t, lt.NodeNas, lt.NodeLab)
		pass := clock(e)
		recreate(t, e, w.ID)
		pass(2 * time.Minute)
		if got := startsNow(t, e, w); str(got.Node) != lt.NodeLab {
			t.Fatalf("started on %s", str(got.Node))
		}
	})
}

// Somebody else takes the memory before the start does: it says so, and starts when there is room again.
func TestAWaitingStartThatFindsNoRoom(t *testing.T) {
	e, w := onFullNode(t)
	pass := clock(e)
	p := recreate(t, e, w.ID)
	another(e, "c1", 2048)
	e.Nodes.Forget(w.ContainerID.String())
	e.Service.StartWaiting(ctx)
	said := str(waits(t, e, w.ID, "the most that a fitting node has free is 4096 MiB").RuntimeError)
	if !strings.HasSuffix(said, itself) || strings.Contains(said, "old container") {
		t.Fatal(said)
	}
	proc, _ := e.Service.Processes.Find(p)
	frames, done := proc.Frames()
	if !done || !slices.ContainsFunc(frames, func(f lifecycle.Frame) bool { return f.Line == said }) {
		t.Fatalf("the process does not end with the reason: done %v %+v", done, frames)
	}
	// The figures move all the time: the row follows once a minute.
	another(e, "c2", 1024)
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, "4096 MiB")
	pass(time.Minute)
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, "3072 MiB")
	if n := len(e.Tokens.Minted); n != 1 {
		t.Fatalf("%d tokens minted for tries without room", n)
	}
	e.Nodes.Forget("c1")
	e.Nodes.Forget("c2")
	startsNow(t, e, w)
}

// The workspace whose start waits the longest gets the room.
func TestTheLongestWaitingStartGoesFirst(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	roomFor(e, 2)
	a, b := startedOnNodes(t, e), startedOnNodes(t, e)
	pass := clock(e)
	recreate(t, e, b.ID)
	pass(time.Second)
	recreate(t, e, a.ID)
	e.Nodes.Forget(a.ContainerID.String())
	e.Nodes.Forget(b.ContainerID.String())
	another(e, "c1", 6144)
	e.Service.StartWaiting(ctx)
	if status(t, e, b.ID) != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatal("the longest waiting one was not started")
	}
	waits(t, e, a.ID, "no space available")
}

// restarted is a second instance of the service: the same database and fakes, and nothing in memory.
func restarted(t *testing.T, e *lt.Env) *lifecycle.Service {
	t.Helper()
	client, err := leases.New(leases.Options{URL: e.System.URL, Client: &http.Client{Timeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	s := lifecycle.New(&lifecycle.Service{
		Settings: lt.Settings(), DB: e.Service.DB, Leases: client, Tokens: e.Tokens, Repositories: e.Repos, Registry: e.Daemons,
		AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus, Containers: e.Service.Containers, TargetReserves: e.Reserves,
	})
	bg, cancel := context.WithCancel(context.Background())
	s.SetBackground(bg)
	t.Cleanup(func() { cancel(); s.Wait() })
	return s
}

func TestARestartOfTheServiceDoesNotLoseTheWait(t *testing.T) {
	e, w := onFullNode(t)
	recreate(t, e, w.ID)
	e.Service = restarted(t, e)
	waits(t, e, w.ID, "still ending")
	if !e.Service.StartWaiting(ctx) {
		t.Fatal("the new instance does not wait")
	}
	p, err := e.Service.Start(ctx, w.ID)
	if err != nil || e.Service.Processes.ActiveFor(w.ID) != p {
		t.Fatalf("a start joins the wait: %q %v", p, err)
	}
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
}

// The service stops while it tries the start: the row waits on, without the token of that try.
func TestAStopOfTheServiceDuringTheTryKeepsTheWait(t *testing.T) {
	e, w := onFullNode(t)
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	stopping, stop := context.WithCancel(ctx)
	defer stop()
	e.Service.SetBackground(stopping)
	e.Nodes.BeforePrepare = stop
	e.Service.StartWaiting(stopping)
	e.Service.Wait()
	waits(t, e, w.ID, "")
	e.Nodes.BeforePrepare = nil
	e.Service = restarted(t, e)
	startsNow(t, e, w)
}

// So does a start a person asked for, which did not wait before.
func TestAStopOfTheServiceDuringAStartHandsItOn(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := slot(t, e)
	stopping, stop := context.WithCancel(ctx)
	defer stop()
	e.Service.SetBackground(stopping)
	e.Nodes.BeforePrepare = stop
	if p, err := e.Service.Start(ctx, w.ID); err != nil || p == "" {
		t.Fatalf("the start answers %q, %v", p, err)
	}
	e.Service.Wait()
	if got := waits(t, e, w.ID, "qits-workspaces was stopped during the start; it is tried again by itself"); strings.Contains(str(got.RuntimeError), "did not end") {
		t.Fatal(str(got.RuntimeError))
	}
	e.Nodes.BeforePrepare = nil
	e.Service = restarted(t, e)
	startsNow(t, e, w)
}

// A caller that went away once the old container was given up does not lose the start.
type hangsUp struct {
	lifecycle.Containers
	hangUp func()
}

func (h hangsUp) GiveUpContainer(ctx context.Context, id string) (bool, error) {
	found, err := h.Containers.GiveUpContainer(ctx, id)
	h.hangUp()
	return found, err
}

func TestARecreateWhoseCallerWentAwayStillStarts(t *testing.T) {
	e, w := onFullNode(t)
	caller, hangUp := context.WithCancel(ctx)
	real := e.Service.Containers
	e.Service.Containers = hangsUp{real, hangUp}
	_, _ = e.Service.Recreate(caller, w.ID, "", "alice")
	eventually(t, "the recreate goes on without its caller", func() bool { return row(t, e, w.ID).QueuedAt != nil })
	e.Service.Containers = real
	waits(t, e, w.ID, "still ending")
	e.Nodes.Forget(w.ContainerID.String())
	startsNow(t, e, w)
}

// Two instances during a deploy: one of them starts the workspace, once.
func TestTwoInstancesStartAWaitingWorkspaceOnce(t *testing.T) {
	t.Run("one after the other", func(t *testing.T) {
		e, w := onFullNode(t)
		other := restarted(t, e)
		recreate(t, e, w.ID)
		e.Nodes.Forget(w.ContainerID.String())
		minted := len(e.Tokens.Minted)
		e.Nodes.BeforePrepare = func() {
			e.Nodes.BeforePrepare = nil
			other.StartWaiting(ctx)
			if p, err := other.Start(ctx, w.ID); err != nil || p == "" {
				t.Errorf("a start there meanwhile: %q %v", p, err)
			}
		}
		startsNow(t, e, w)
		if n := len(e.Tokens.Minted) - minted; n != 1 {
			t.Fatalf("%d tokens minted", n)
		}
	})
	t.Run("at once", func(t *testing.T) {
		e, w := onFullNode(t)
		other := restarted(t, e)
		recreate(t, e, w.ID)
		e.Nodes.Forget(w.ContainerID.String())
		var wg sync.WaitGroup
		for _, s := range []*lifecycle.Service{e.Service, other} {
			wg.Go(func() { s.StartWaiting(ctx) })
		}
		wg.Wait()
		if puts := e.Nodes.WorkspacePuts(); len(puts) != 2 {
			t.Fatalf("%d containers requested, want the old and one new", len(puts))
		}
		if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() || got.QueuedAt != nil {
			t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
		}
	})
}

func TestWhatIsAskedDuringTheWait(t *testing.T) {
	t.Run("a second recreate joins", func(t *testing.T) {
		e, w := onFullNode(t)
		agentOn(t, e, w.ID, true)
		p := recreate(t, e, w.ID)
		e.Daemons.Disconnect(w.ID)
		before := waits(t, e, w.ID, "still ending")
		if again := recreate(t, e, w.ID); again != p {
			t.Fatalf("another process: %s, want %s", again, p)
		}
		if after := waits(t, e, w.ID, "still ending"); !after.QueuedAt.Equal(*before.QueuedAt) {
			t.Fatal("the wait began anew")
		}
		e.Nodes.Forget(w.ContainerID.String())
		startsNow(t, e, w)
	})
	for name, ask := range map[string]func(e *lt.Env, id int64) error{
		"a stop":   func(e *lt.Env, id int64) error { return e.Service.Stop(ctx, id, "alice") },
		"a delete": func(e *lt.Env, id int64) error { return e.Service.Delete(ctx, id, "alice") },
	} {
		t.Run(name+" ends it", func(t *testing.T) {
			e, w := onFullNode(t)
			p := recreate(t, e, w.ID)
			if err := ask(e, w.ID); err != nil {
				t.Fatal(err)
			}
			e.Nodes.Forget(w.ContainerID.String())
			waitsNoMore(t, e, w.ID, 1)
			proc, _ := e.Service.Processes.Find(p)
			if done, ok := proc.Done(); !done || ok {
				t.Fatalf("the process: done %v ok %v", done, ok)
			}
		})
	}
	t.Run("a discard ends it", func(t *testing.T) {
		e, w := onFullNode(t)
		recreate(t, e, w.ID)
		if err := e.Service.Discard(ctx, w.ID, ""); err != nil {
			t.Fatal(err)
		}
		e.Nodes.Forget(w.ContainerID.String())
		e.Service.StartWaiting(ctx)
		if got := row(t, e, w.ID); got.QueuedAt != nil || got.Status != apigen.WorkspaceStatusAbandoned.String() || len(e.Nodes.WorkspacePuts()) != 1 {
			t.Fatalf("row: %+v", got)
		}
	})
	for name, during := range map[string]func(e *lt.Env, stop func()){
		"before the try has its token": func(e *lt.Env, stop func()) { e.Tokens.OnCommission = stop },
		"while the try prepares": func(e *lt.Env, stop func()) {
			e.Nodes.BeforePrepare = func() { e.Nodes.BeforePrepare = nil; stop() }
		},
	} {
		t.Run("a stop "+name, func(t *testing.T) {
			e, w := onFullNode(t)
			recreate(t, e, w.ID)
			e.Nodes.Forget(w.ContainerID.String())
			during(e, func() {
				if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
					t.Error(err)
				}
			})
			e.Service.StartWaiting(ctx)
			e.Service.ReconcileContainers(ctx)
			if got := row(t, e, w.ID); got.QueuedAt != nil || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil {
				t.Fatalf("row: %s %s queued %v", got.RuntimeStatus, str(got.RuntimeError), got.QueuedAt)
			}
			for _, p := range e.Nodes.WorkspacePuts()[1:] {
				if c, _, ok := e.Nodes.Container(p.ID); ok && c.Wanted == "running" {
					t.Fatalf("a container runs for the stopped workspace: %+v", c)
				}
			}
		})
	}
}

// nodes-control away: the start waits on, and is made once it answers.
func TestAWaitingStartOutlivesNodesControlAway(t *testing.T) {
	e, w := onFullNode(t)
	pass := clock(e)
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	real := e.Service.Containers
	e.Service.Containers = &nodescontrol.Client{BaseURL: lt.DownURL(t), HTTP: &http.Client{Timeout: time.Second}}
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, "waiting to start")
	e.Service.Containers = real
	// nodes-control itself refuses the request: the next try is a minute later.
	e.Nodes.NoSpace[lt.NodeNas] = 512
	e.Service.StartWaiting(ctx)
	if got := waits(t, e, w.ID, "512 MiB"); !strings.HasSuffix(str(got.RuntimeError), itself) {
		t.Fatal(str(got.RuntimeError))
	}
	asked := len(e.Nodes.PreparePuts())
	e.Service.StartWaiting(ctx)
	if n := len(e.Nodes.PreparePuts()); n != asked {
		t.Fatal("tried again at once")
	}
	delete(e.Nodes.NoSpace, lt.NodeNas)
	pass(time.Minute)
	startsNow(t, e, w)
}

// A workspace on a lease that is recreated onto a node waits there for room too.
func TestARecreateFromALeaseOntoAFullNodeWaits(t *testing.T) {
	e := onNodes(t)
	roomFor(e, 1)
	w, l := started(t, e)
	e.PlaceOn(t, lt.NodeNas)
	another(e, "c1", 2048)
	recreate(t, e, w.ID)
	if ends := e.System.EndsOf(l.ID); len(ends) != 1 {
		t.Fatalf("ends %v", ends)
	}
	waits(t, e, w.ID, "waiting to start")
	e.Service.StartWaiting(ctx)
	waits(t, e, w.ID, "no space available")
	e.Nodes.Forget("c1")
	if got := startsNow(t, e, w); str(got.Node) != lt.NodeNas || got.LeaseID != nil {
		t.Fatalf("row: %+v", got)
	}
}

// Run makes the waiting starts by itself.
func TestRunStartsWhatWaits(t *testing.T) {
	e, w := onFullNode(t)
	e.Service.Settings.ContainerReconcile = 20 * time.Millisecond
	running, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { e.Service.Run(running); close(stopped) }()
	defer func() { stop(); <-stopped }()
	recreate(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	eventually(t, "a new container", func() bool {
		got := row(t, e, w.ID)
		return got.Node != nil && got.ContainerID != nil && *got.ContainerID != *w.ContainerID
	})
}
