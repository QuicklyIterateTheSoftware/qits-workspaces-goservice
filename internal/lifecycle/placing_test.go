package lifecycle_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The starts on nodes-control that go on behind their caller (qits-5400).

// Each start waits for the node's lock on a connection, and its holder needs another one.
func TestManyStartsAtOnceDoNotUseUpTheConnections(t *testing.T) {
	const starts = 12
	e := onNodes(t, lt.NodeLab)
	pool := e.Service.DB
	cfg := pool.(*db.Pool).Config().Copy()
	cfg.MaxConns = 4
	small, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	e.Service.DB = small
	s := restarted(t, e)
	e.Service.DB = pool // what the test reads with
	s.Settings.ContainerMemoryMb = 64
	lifecycle.SetAnswerWithin(s, 50*time.Millisecond)
	lifecycle.SetPause(s, 5*time.Millisecond)
	var ready sync.WaitGroup
	ready.Add(starts)
	e.Nodes.BeforePrepare = func() { ready.Done(); ready.Wait() }
	var rows []store.Workspace
	for range starts {
		rows = append(rows, slot(t, e))
	}
	for _, w := range rows {
		go func() {
			if _, err := s.Start(ctx, w.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	eventually(t, "every container", func() bool {
		for _, w := range rows {
			if row(t, e, w.ID).Node == nil {
				return false
			}
		}
		return true
	})
}

// The container's id stays the row's over a stop, so a late request of the stopped start would replace
// the container of the next one, with a token that is deleted.
func TestAStoppedStartRequestsNoContainerLater(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	lifecycle.SetAnswerWithin(e.Service, 50*time.Millisecond)
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	preparing, end := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(end) })
	defer release()
	var preparations atomic.Int32
	e.Nodes.BeforePrepare = func() {
		if preparations.Add(1) == 1 {
			close(preparing)
			<-end
		}
	}
	w := slot(t, e)
	old, err := e.Service.Start(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-preparing
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second start's container", func() bool { return row(t, e, w.ID).Node != nil })
	token := str(row(t, e, w.ID).CommissionedTokenID)
	// The stop ended the process, so the old start is over once its preparation is given up and time went by.
	release()
	eventually(t, "the end of the old start "+old, func() bool {
		gone := 0
		e.Nodes.Snapshot(func(n *lt.NodesControl) { gone = len(n.GiveUps) })
		return gone == 2 // both preparations
	})
	time.Sleep(300 * time.Millisecond)
	if n := len(e.Nodes.WorkspacePuts()); n != 1 {
		t.Fatalf("%d containers requested", n)
	}
	if got := row(t, e, w.ID); str(got.CommissionedTokenID) != token || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
		t.Fatalf("the newer start is disturbed: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// broken panics in one of the calls of a start.
type broken struct {
	lifecycle.Containers
	in string
}

func (b broken) ListResources(ctx context.Context) ([]nodescontrol.Resources, error) {
	if b.in == "the start" {
		panic("a fault")
	}
	return b.Containers.ListResources(ctx)
}

func (b broken) GetContainer(ctx context.Context, id string) (nodescontrol.Container, bool, error) {
	if b.in == "its preparation" {
		panic("a fault")
	}
	return b.Containers.GetContainer(ctx, id)
}

func TestAPanicFailsTheStartAlone(t *testing.T) {
	for _, in := range []string{"the start", "its preparation"} {
		t.Run(in, func(t *testing.T) {
			e := onNodes(t, lt.NodeLab)
			whole := e.Service.Containers
			e.Service.Containers = broken{whole, in}
			w := slot(t, e)
			p, err := e.Service.Start(ctx, w.ID)
			if err != nil {
				t.Fatal(err)
			}
			got := row(t, e, w.ID)
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || got.CommissionedTokenID != nil ||
				!strings.Contains(str(got.RuntimeError), "WORKSPACE_START_BROKE") || !strings.Contains(str(got.RuntimeError), "a fault") {
				t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
			}
			if proc, _ := e.Service.Processes.Find(p); proc == nil {
				t.Fatal("no process")
			} else if done, ok := proc.Done(); !done || ok {
				t.Fatalf("the process: done %v ok %v", done, ok)
			}
			e.Service.Containers = whole
			if _, err := e.Service.Start(ctx, w.ID); err != nil || row(t, e, w.ID).Node == nil {
				t.Fatalf("it does not start again: %v", err)
			}
		})
	}
}

// The agent scheduler starts a workspace that failed to provision again in place (qits-5440): the row
// stays FAILED while its volumes are made ready, keeps its container and node, and gets a new token. A
// node that refuses it leaves it STOPPED there, with no start that waits.
func TestAFailedWorkspaceIsStartedAgainInPlace(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	lifecycle.SetAnswerWithin(e.Service, 50*time.Millisecond)
	fail := func(id int64) (store.Workspace, string) {
		t.Helper()
		eventually(t, "PROVISIONING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
		token := str(row(t, e, id).CommissionedTokenID)
		e.Daemons.Connect(lifecycle.DaemonInfo{RowID: id, ConnectedAt: time.Now()})
		e.Service.DaemonConnected(id, daemonVersion)
		e.Service.Provisioned(id, false, "git clone exited 128")
		eventually(t, "FAILED", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusFailed.String() })
		return row(t, e, id), token
	}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	failed, before := fail(w.ID)
	if e.Service.StartsNow(failed) {
		t.Fatal("a start that is over is under way")
	}
	end := make(chan struct{})
	release := sync.OnceFunc(func() { close(end) })
	defer release()
	e.Nodes.BeforePrepare = func() { <-end }
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !e.Service.StartsNow(got) {
		t.Fatalf("%s, under way: %v", got.RuntimeStatus, e.Service.StartsNow(got))
	}
	release()
	again, after := fail(w.ID)
	if *again.ContainerID != *failed.ContainerID || *again.Node != lt.NodeLab || before == "" || after == "" || after == before {
		t.Fatalf("before %+v with token %s, after %+v with %s", failed, before, again, after)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[lt.NodeLab] = true })
	_, _ = e.Service.Start(ctx, w.ID)
	eventually(t, "STOPPED", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusStopped.String() })
	if got := row(t, e, w.ID); str(got.Node) != lt.NodeLab || got.QueuedAt != nil {
		t.Fatalf("not left on its node: %+v", got)
	}
}

// A container that ends by itself before the workspace is up is a failed start (qits-5440): the agents
// start a FAILED workspace again with a pause and a limit, a STOPPED one at once.
func TestAContainerThatEndsBeforeTheWorkspaceIsUpFailsTheStart(t *testing.T) {
	code := 3
	const why = "the container exited with code 3 before the workspace was up"
	failed := func(t *testing.T, e *lt.Env, id int64) {
		t.Helper()
		if got := row(t, e, id); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != why || got.CommissionedTokenID != nil {
			t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
		}
		if p := event(t, e, "WorkspaceFailed"); len(p) == 0 {
			t.Fatal("no WorkspaceFailed")
		}
		e.Agents.Read(func(a *lt.Agents) {
			if len(a.Stopped) != 0 || a.Kicks == 0 && len(a.Unqueues) == 0 {
				t.Fatalf("agents: %+v", a)
			}
		})
	}
	t.Run("on a node", func(t *testing.T) {
		e := onNodes(t, lt.NodeLab)
		w := slot(t, e)
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		id := row(t, e, w.ID).ContainerID.String()
		e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
		e.Service.ReconcileContainers(ctx)
		failed(t, e, w.ID)
	})
	t.Run("on a lease", func(t *testing.T) {
		e := lt.New(t, "")
		w := slot(t, e)
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		l := e.System.Last()
		e.System.Set(l.ID, leases.StateExited, func(l *leases.Lease) { l.ExitCode = &code })
		e.Service.ReconcileLeases(ctx)
		failed(t, e, w.ID)
	})
	t.Run("stopped by a person", func(t *testing.T) {
		e := onNodes(t, lt.NodeLab)
		w := slot(t, e)
		if _, err := e.Service.Start(ctx, w.ID); err != nil {
			t.Fatal(err)
		}
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		e.Service.ReconcileContainers(ctx)
		if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
			t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
		}
	})
}

// A start in place that a redeploy cut short waits on its row. The agents leave the workspace once its
// node refused it, and not before it was tried (qits-5440).
func TestAStartCutShortSaysWhenItsNodeRefusesIt(t *testing.T) {
	e := onNodes(t, "*")
	w := startedOnNodes(t, e)
	if err := e.Service.Stop(ctx, w.ID, ""); err != nil {
		t.Fatal(err)
	}
	r, now := row(t, e, w.ID), time.Now().UTC()
	why := "waiting to start: qits-workspaces was stopped during the start; it is tried again by itself"
	r.QueuedAt, r.RuntimeError = &now, &why
	if _, err := q(e).UpdateWorkspace(ctx, r.UpdateParams()); err != nil {
		t.Fatal(err)
	}
	if lifecycle.WaitIsRefused(row(t, e, w.ID)) {
		t.Fatal("refused before it was tried")
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[*r.Node] = true })
	e.Service.StartWaiting(ctx)
	eventually(t, "the refusal", func() bool { return lifecycle.WaitIsRefused(row(t, e, w.ID)) })
}
