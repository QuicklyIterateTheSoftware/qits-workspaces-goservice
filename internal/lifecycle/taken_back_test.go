package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Containers that are granted and taken back, or whose answer is lost (qits-5839).

var noAnswer = errors.New("nodes-control does not answer")

// breaks is a nodes-control where one call goes wrong once: the grant of a workspace's container loses its answer ("grant"), or after it
// the measurement fails ("measure"), or the stop does not arrive ("stop") or loses its answer ("stop lost").
type breaks struct {
	lifecycle.Containers
	call    string
	before  func() // the first grant, nil for nothing
	granted bool
	broke   bool
}

func (b *breaks) breaksAt(call string) bool {
	if b.broke || !b.granted || b.call != call {
		return false
	}
	b.broke = true
	return true
}

func (b *breaks) grant(call func() (nodescontrol.Container, error)) (nodescontrol.Container, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}
	c, err := call()
	b.granted = b.granted || err == nil
	if b.breaksAt("grant") {
		return nodescontrol.Container{}, noAnswer
	}
	return c, err
}

func (b *breaks) PutContainer(ctx context.Context, id string, r nodescontrol.Request) (c nodescontrol.Container, created bool, err error) {
	if r.Job {
		return b.Containers.PutContainer(ctx, id, r)
	}
	c, err = b.grant(func() (c nodescontrol.Container, err error) {
		c, created, err = b.Containers.PutContainer(ctx, id, r)
		return c, err
	})
	return c, created, err
}

func (b *breaks) StartContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	return b.grant(func() (nodescontrol.Container, error) { return b.Containers.StartContainer(ctx, id) })
}

func (b *breaks) StopContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	if b.breaksAt("stop") {
		return nodescontrol.Container{}, noAnswer
	}
	c, err := b.Containers.StopContainer(ctx, id)
	if b.breaksAt("stop lost") {
		return nodescontrol.Container{}, noAnswer
	}
	return c, err
}

func (b *breaks) ListNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	if b.breaksAt("measure") {
		return nil, noAnswer
	}
	return b.Containers.ListNodes(ctx)
}

// goesOn passes the time until the row's container runs, and starts a desk whose start does not wait, as the scheduler of its agents does.
func goesOn(t *testing.T, e *lt.Env, pass func(time.Duration), id int64) store.Workspace {
	t.Helper()
	for range 60 {
		pass(10 * time.Second)
		e.Service.ReconcileContainers(ctx)
		if w := row(t, e, id); w.ProjectAgents && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.QueuedAt == nil {
			_, _ = e.Service.Start(ctx, id)
		}
		e.Service.StartWaiting(ctx)
		if w := row(t, e, id); w.ContainerID != nil && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
			if k, _, _ := e.Nodes.Container(w.ContainerID.String()); k.State == nodescontrol.StateRunning {
				return w
			}
		}
	}
	w := row(t, e, id)
	t.Fatalf("it does not run: %s queued %v %s", w.RuntimeStatus, w.QueuedAt, str(w.RuntimeError))
	return w
}

// A new workspace whose container was taken back is not on that node yet, and its next one has the directory that was filled.
func TestANewWorkspaceThatIsTakenBackHasItsDirectory(t *testing.T) {
	for _, call := range []string{"", "measure", "stop", "stop lost"} {
		t.Run("breaks:"+call, func(t *testing.T) {
			e := shared(t, 50)
			e.FillFromMirror(lt.NodeNas)
			pass := clock(e)
			d := desk(t, e)
			another(e, "c1", 32000)
			w := startRefused(t, e, memoryIs)
			first := w.ContainerID.String()
			b := &breaks{Containers: e.Service.Containers, call: call, before: func() { gone(e, d) }}
			e.Service.Containers = b
			pass(2*time.Minute + time.Second)
			e.Service.StartWaiting(ctx)
			if !b.granted || b.broke != (call != "") {
				t.Fatalf("granted %v, broke %v", b.granted, b.broke)
			}
			e.Service.ReconcileContainers(ctx)
			if got := waits(t, e, w.ID, ""); got.ContainerID != nil || !e.Nodes.GaveUp(first) {
				t.Fatalf("it still names %v", got.ContainerID)
			}
			e.Nodes.Forget(first) // it has ended
			goesOn(t, e, pass, d.ID)
			waits(t, e, w.ID, "")
			e.Nodes.Forget("c1")
			goesOn(t, e, pass, w.ID)
			puts := e.Nodes.WorkspacePuts()
			inDirectory(t, puts[len(puts)-1], w.ID)
			ds := slices.DeleteFunc(directories(t, e), func(d store.WorkspaceDirectory) bool { return d.WorkspaceID != w.ID })
			if len(ds) != 1 || ds[0].UsedAt == nil || ds[0].EndedAt != nil {
				t.Fatalf("directories: %+v", ds)
			}
		})
	}
}

// Also without percentages: the answer to the request is lost. A new workspace may go to another node then. One that ran before gets the
// directory that was in use, whichever node is first.
func TestAContainerThatWasNeverRecordedBindsNobody(t *testing.T) {
	lost := func(t *testing.T, e *lt.Env, id int64) {
		t.Helper()
		nodes := e.Service.Containers
		b := &breaks{Containers: nodes, call: "grant"}
		e.Service.Containers = b
		if _, err := e.Service.Start(ctx, id); err == nil || !b.broke {
			t.Fatalf("started: %v, broke %v", err, b.broke)
		}
		e.Service.Containers = nodes
		unused := row(t, e, id).ContainerID.String()
		e.Service.ReconcileContainers(ctx)
		if got := row(t, e, id); got.ContainerID != nil || got.Node != nil || !e.Nodes.GaveUp(unused) {
			t.Fatalf("it still names %v on %s", got.ContainerID, str(got.Node))
		}
		e.Nodes.Forget(unused)
	}
	t.Run("new", func(t *testing.T) {
		e := onNodes(t, lt.NodeLab, lt.NodeNas)
		w := slot(t, e)
		lost(t, e, w.ID)
		e.Nodes.NoSpace[lt.NodeLab] = 100
		if got := startedOnNodes2(t, e, w.ID); str(got.Node) != lt.NodeNas {
			t.Fatalf("it is on %s", str(got.Node))
		}
	})
	t.Run("ran before", func(t *testing.T) {
		e := filled(t, lt.NodeLab)
		w := startedOnNodes(t, e)
		e.Nodes.Forget(w.ContainerID.String())
		e.Service.ReconcileContainers(ctx)
		e.Daemons.Disconnect(w.ID)
		e.PlaceOn(t, lt.NodeNas, lt.NodeLab)
		lost(t, e, w.ID)
		if got := startedOnNodes2(t, e, w.ID); str(got.Node) != lt.NodeLab {
			t.Fatalf("it is on %s", str(got.Node))
		}
		puts := e.Nodes.WorkspacePuts()
		inDirectory(t, puts[len(puts)-1], w.ID)
		if ds := directories(t, e); len(ds) != 1 || ds[0].EndedAt != nil || len(e.Nodes.FillPuts()) != 1 {
			t.Fatalf("directories: %+v", ds)
		}
	})
}

// The container of a worker that went is started again in the moment that the desk's goes too, and a call fails: the worker waits, in its
// own container and place, and the desk has its memory.
func TestAWorkerWaitsWhenItsRestartCannotBeTakenBack(t *testing.T) {
	for _, percentages := range []bool{true, false} {
		for _, call := range []string{"grant", "measure", "stop", "stop lost"} {
			t.Run(fmt.Sprintf("percentages %v/%s", percentages, call), func(t *testing.T) {
				e := onNodes(t, lt.NodeNas)
				split(e, 20000)
				if percentages {
					e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: 50}
				}
				pass := clock(e)
				d := desk(t, e)
				w := startedOnNodes(t, e)
				gone(e, w)
				if percentages {
					another(e, "c1", 32000)
				} else {
					split(e, 5000)
				}
				b := &breaks{Containers: e.Service.Containers, call: call, before: func() {
					gone(e, d)
					if !percentages {
						split(e, 6200)
					}
				}}
				e.Service.Containers = b
				e.Service.ReconcileContainers(ctx)
				if !b.broke {
					t.Fatal("no call failed")
				}
				if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil ||
					got.CommissionedTokenID != nil || got.RuntimeError == nil {
					t.Fatalf("the worker: %s queued %v %s", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
				}
				e.Service.ReconcileContainers(ctx) // stops it, where the stop did not arrive
				goesOn(t, e, pass, d.ID)
				if k, _, _ := e.Nodes.Container(w.ContainerID.String()); k.State != nodescontrol.StateStopped {
					t.Fatalf("the worker's container is %s", k.State)
				}
				e.Nodes.Forget("c1")
				split(e, 20000)
				if got := goesOn(t, e, pass, w.ID); *got.ContainerID != *w.ContainerID || str(got.Node) != lt.NodeNas {
					t.Fatalf("it is in %v on %s", got.ContainerID, str(got.Node))
				}
			})
		}
	}
}

// failsFor is a nodes-control that stops answering at the first StartContainer for left calls in a row (including it).
// With reached, that StartContainer still runs on nodes-control before its answer is lost; without, it fails before reaching it.
type failsFor struct {
	lifecycle.Containers
	mu      sync.Mutex
	before  func()
	reached bool
	left    int
	active  bool
	failed  int
}

func (f *failsFor) fail() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.active || f.left <= 0 {
		return false
	}
	f.left--
	f.failed++
	return true
}

func (f *failsFor) remaining() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.left
}

func (f *failsFor) totalFailed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

func (f *failsFor) StartContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	f.mu.Lock()
	first := !f.active && f.left > 0
	var before func()
	reached := f.reached
	if first {
		before, f.before = f.before, nil
		f.active = true
		f.left--
		f.failed++
	}
	f.mu.Unlock()
	if first {
		if before != nil {
			before()
		}
		if reached {
			_, _ = f.Containers.StartContainer(ctx, id)
		}
		return nodescontrol.Container{}, noAnswer
	}
	if f.fail() {
		return nodescontrol.Container{}, noAnswer
	}
	return f.Containers.StartContainer(ctx, id)
}

func (f *failsFor) PutContainer(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, bool, error) {
	if f.fail() {
		return nodescontrol.Container{}, false, noAnswer
	}
	return f.Containers.PutContainer(ctx, id, r)
}

func (f *failsFor) GetContainer(ctx context.Context, id string) (nodescontrol.Container, bool, error) {
	if f.fail() {
		return nodescontrol.Container{}, false, noAnswer
	}
	return f.Containers.GetContainer(ctx, id)
}

func (f *failsFor) ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error) {
	if f.fail() {
		return nil, noAnswer
	}
	return f.Containers.ListContainers(ctx, consumer)
}

func (f *failsFor) StopContainer(ctx context.Context, id string) (nodescontrol.Container, error) {
	if f.fail() {
		return nodescontrol.Container{}, noAnswer
	}
	return f.Containers.StopContainer(ctx, id)
}

func (f *failsFor) GiveUpContainer(ctx context.Context, id string) (bool, error) {
	if f.fail() {
		return false, noAnswer
	}
	return f.Containers.GiveUpContainer(ctx, id)
}

func (f *failsFor) Logs(ctx context.Context, id string, limit int) (nodescontrol.Logs, error) {
	if f.fail() {
		return nodescontrol.Logs{}, noAnswer
	}
	return f.Containers.Logs(ctx, id, limit)
}

func (f *failsFor) ListNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	if f.fail() {
		return nil, noAnswer
	}
	return f.Containers.ListNodes(ctx)
}

func (f *failsFor) ListResources(ctx context.Context) ([]nodescontrol.Resources, error) {
	if f.fail() {
		return nil, noAnswer
	}
	return f.Containers.ListResources(ctx)
}

func (f *failsFor) ListAllotments(ctx context.Context, node string) ([]nodescontrol.ServiceMemory, error) {
	if f.fail() {
		return nil, noAnswer
	}
	return f.Containers.ListAllotments(ctx, node)
}

// Several calls fail in a row (for instance during a deploy) right when a gone worker container is started again and the desk goes too:
// whether the start reached nodes-control or failed before, the worker waits, the desk gets its memory when nodes-control comes back,
// and the worker resumes in its same container once room is free (qits-5842).
func TestAWorkerWaitsWhenSeveralCallsFailInARow(t *testing.T) {
	for _, percentages := range []bool{true, false} {
		for _, tc := range []struct {
			name    string
			reached bool
			calls   int
		}{
			{"answer lost/2", true, 2},
			{"answer lost/4", true, 4},
			{"answer lost/40", true, 40},
			{"failed before/2", false, 2},
			{"failed before/4", false, 4},
		} {
			t.Run(fmt.Sprintf("percentages %v/%s", percentages, tc.name), func(t *testing.T) {
				e := onNodes(t, lt.NodeNas)
				split(e, 20000)
				if percentages {
					e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: 50}
				}
				pass := clock(e)
				d := desk(t, e)
				w := startedOnNodes(t, e)
				gone(e, w)
				if percentages {
					another(e, "c1", 32000)
				} else {
					split(e, 5000)
				}
				f := &failsFor{Containers: e.Service.Containers, reached: tc.reached, left: tc.calls, before: func() {
					gone(e, d)
					if !percentages {
						split(e, 6200)
					}
				}}
				e.Service.Containers = f
				e.Service.ReconcileContainers(ctx)

				got := row(t, e, w.ID)
				if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil ||
					got.CommissionedTokenID != nil || got.RuntimeError == nil {
					t.Fatalf("the worker after failed calls: %s queued %v token %v %s",
						got.RuntimeStatus, got.QueuedAt, got.CommissionedTokenID != nil, str(got.RuntimeError))
				}
				if tc.reached {
					if k, _, _ := e.Nodes.Container(w.ContainerID.String()); k.State != nodescontrol.StateRunning {
						t.Fatalf("stray container state = %s, want running", k.State)
					}
				} else if len(e.Nodes.Starts) != 0 {
					t.Fatalf("starts = %d, want 0", len(e.Nodes.Starts))
				}

				for f.remaining() > 0 {
					pass(10 * time.Second)
					e.Service.ReconcileContainers(ctx)
					e.Service.StartWaiting(ctx)
					if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil || got.CommissionedTokenID != nil {
						t.Fatalf("while failing: %s queued %v token %v", got.RuntimeStatus, got.QueuedAt, got.CommissionedTokenID != nil)
					}
				}
				if f.totalFailed() != tc.calls {
					t.Fatalf("failed calls = %d, want %d", f.totalFailed(), tc.calls)
				}

				e.Service.ReconcileContainers(ctx) // stops stray running container, or ignores gone on a stopped row
				if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil {
					t.Fatalf("after recovery reconcile: %s queued %v %s", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
				}
				goesOn(t, e, pass, d.ID)
				wantState := nodescontrol.StateGone
				if tc.reached {
					wantState = nodescontrol.StateStopped
				}
				if k, _, _ := e.Nodes.Container(w.ContainerID.String()); k.State != wantState {
					t.Fatalf("the worker's container is %s, want %s", k.State, wantState)
				}
				if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt == nil {
					t.Fatalf("the worker while room is short: %s queued %v %s", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
				}
				e.Nodes.Forget("c1")
				split(e, 20000)
				if got = goesOn(t, e, pass, w.ID); *got.ContainerID != *w.ContainerID || str(got.Node) != lt.NodeNas {
					t.Fatalf("it is in %v on %s", got.ContainerID, str(got.Node))
				}
			})
		}
	}
}

// A node that goes away in the moment a gone container is about to be started again is not treated as already restarted:
// when the node comes back within 5 minutes with the container still gone, the worker is started again rather than marked FAILED (qits-5842).
func TestANodeAwayDuringGoneRestartDoesNotFailItsWorker(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	pass := clock(e)
	w := startedOnNodes(t, e)
	id := w.ContainerID.String()
	gone(e, w)
	e.Service.Containers = &moment{Containers: e.Service.Containers, at: "get", event: func() {
		e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
	}}

	e.Service.ReconcileContainers(ctx)
	if len(e.Nodes.Starts) != 0 {
		t.Fatalf("starts = %d, want 0", len(e.Nodes.Starts))
	}
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.ContainerGoneAt != nil {
		t.Fatalf("after node-away during restart: %s goneAt %v %s", got.RuntimeStatus, got.ContainerGoneAt, str(got.RuntimeError))
	}

	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || !strings.HasPrefix(str(got.RuntimeError), "node away") {
		t.Fatalf("while node-away: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}

	pass(time.Minute)
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Service.ReconcileContainers(ctx)
	got := row(t, e, w.ID)
	k, _, _ := e.Nodes.Container(id)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || got.RuntimeError != nil ||
		len(e.Nodes.Starts) != 1 || k.State != nodescontrol.StateRunning ||
		got.ContainerGeneration == nil || *got.ContainerGeneration != k.Generation {
		t.Fatalf("after node returned: status=%s err=%q starts=%d container=%s gen=%v/%d",
			got.RuntimeStatus, str(got.RuntimeError), len(e.Nodes.Starts), k.State, got.ContainerGeneration, k.Generation)
	}

	pass(time.Minute)
	gone(e, w)
	e.Service.ReconcileContainers(ctx)
	if got = row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || len(e.Nodes.Starts) != 1 {
		t.Fatalf("gone again after real restart: %s starts=%d %s", got.RuntimeStatus, len(e.Nodes.Starts), str(got.RuntimeError))
	}
}
