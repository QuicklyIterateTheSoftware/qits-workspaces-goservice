package lifecycle_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Two processes of this service on one database, as during a start-first deploy (qits-5490).

const didNotComeUp = "did not come up"

var homes = map[string][]string{"lease": nil, "node": {lt.NodeLab}}

// otherProcess is a second service on e's database, with daemon connections of its own.
func otherProcess(t *testing.T, e *lt.Env) *lifecycle.Service {
	t.Helper()
	was, daemons := e.Service, &lt.Daemons{}
	other := lifecycle.New(&lifecycle.Service{Settings: was.Settings, DB: was.DB, Leases: was.Leases, Tokens: was.Tokens,
		Repositories: was.Repositories, Registry: daemons, AgentDaemons: daemons, Agents: was.Agents, Bus: was.Bus, Log: was.Log,
		Containers: was.Containers})
	back, cancel := context.WithCancel(ctx)
	other.SetBackground(back)
	t.Cleanup(func() { cancel(); other.Wait() })
	return other
}

// waitsFor starts a slot until its start waits for the daemon, and answers the start's process too.
func waitsFor(t *testing.T, e *lt.Env) (store.Workspace, *lifecycle.Process) {
	t.Helper()
	w := begun(t, e)
	eventually(t, "the start waits for the daemon", func() bool {
		_, waits, _ := lifecycle.Kept(e.Service)
		return waits == 1 && status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	p, ok := e.Service.Processes.Find(e.Service.Processes.ActiveFor(w.ID))
	if !ok {
		t.Fatal("the start has no process")
	}
	return w, p
}

// reconciles compares the rows with their leases and their containers.
func reconciles(s *lifecycle.Service) {
	s.ReconcileLeases(ctx)
	s.ReconcileContainers(ctx)
}

// wroteRunning is what the reconcile of a process of a release before qits-5566 does to the row of a lease
// that is RUNNING: it waits for no daemon.
func wroteRunning(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	if _, err := e.Service.DB.Exec(ctx, "update workspace set runtime_status = 'RUNNING', runtime_error = null where id = $1", id); err != nil {
		t.Fatal(err)
	}
	e.Service.Bus.Publish(ctx, eventstream.Event{Name: "WorkspaceStarted", OccurredAt: time.Now(), Payload: map[string]any{}})
}

func kicks(e *lt.Env) (n int) {
	e.Agents.Read(func(a *lt.Agents) { n = a.Kicks })
	return n
}

// cameUpOnce: the row is RUNNING, said once, and the start that waited ended well.
func cameUpOnce(t *testing.T, e *lt.Env, id int64, p *lifecycle.Process, log *logged) {
	t.Helper()
	nothingWaits(t, e)
	isStatus(t, e, id, apigen.WorkspaceRuntimeStatusRunning)
	if names := e.Names(); count(names, "WorkspaceStarted") != 1 || slices.Contains(names, "WorkspaceFailed") {
		t.Errorf("events: %v", names)
	}
	if out := log.String(); strings.Contains(out, didNotComeUp) {
		t.Errorf("logged: %s", out)
	}
	if done, ok := p.Done(); !done || !ok {
		t.Errorf("the start's process: done %v, ok %v", done, ok)
	}
}

// keepsNothing: s has no slot and no wait left.
func keepsNothing(t *testing.T, s *lifecycle.Service) {
	t.Helper()
	eventually(t, "the process keeps nothing", func() bool {
		slots, waits, _ := lifecycle.Kept(s)
		return slots == 0 && waits == 0
	})
}

// waitsToo: s waits for one daemon.
func waitsToo(t *testing.T, s *lifecycle.Service) {
	t.Helper()
	eventually(t, "the process waits for the daemon", func() bool {
		slots, waits, _ := lifecycle.Kept(s)
		return slots == 1 && waits == 1
	})
}

// staysProvisioning: the row is not moved for a while, and nothing is said of it.
func staysProvisioning(t *testing.T, e *lt.Env, id int64, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		isStatus(t, e, id, apigen.WorkspaceRuntimeStatusProvisioning)
	}
	if names := e.Names(); slices.Contains(names, "WorkspaceStarted") || slices.Contains(names, "WorkspaceFailed") {
		t.Fatalf("events: %v", names)
	}
}

// failedOnce: the row is FAILED for why, said once, and the start that waited ended so.
func failedOnce(t *testing.T, e *lt.Env, id int64, p *lifecycle.Process, why string) {
	t.Helper()
	nothingWaits(t, e)
	if got := isStatus(t, e, id, apigen.WorkspaceRuntimeStatusFailed); !strings.Contains(str(got.RuntimeError), why) {
		t.Errorf("error: %s", str(got.RuntimeError))
	}
	eventually(t, "WorkspaceFailed", func() bool { return slices.Contains(e.Names(), "WorkspaceFailed") })
	if names := e.Names(); count(names, "WorkspaceFailed") != 1 || slices.Contains(names, "WorkspaceStarted") {
		t.Errorf("events: %v", names)
	}
	if p != nil {
		eventually(t, "the end of the start's process", func() bool { done, _ := p.Done(); return done })
		if _, ok := p.Done(); ok {
			t.Error("the start's process ended well")
		}
	}
}

// The daemon says its result to the other process first, which waits too (qits-5492, qits-5566).
func TestAResultSaidToTheOtherProcessFirst(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
			log := logging(e)
			w, p := waitsFor(t, e)
			other := otherProcess(t, e)
			other.DaemonConnected(w.ID, daemonVersion)
			other.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			keepsNothing(t, other)
			before := kicks(e)
			reconciles(e.Service)
			if kicks(e) == before {
				t.Error("the agents were not asked for a pass")
			}
			cameUpOnce(t, e, w.ID, p, log)
		})
	}
}

// An older release's reconcile writes the row of a lease RUNNING while its start still waits here.
func TestAStartWhoseRowTheOtherProcessWroteRunning(t *testing.T) {
	for name, end := range map[string]func(*lt.Env, int64){
		"the result is repeated": func(e *lt.Env, id int64) {
			connect(e, e.Service, id)
			e.Service.Provisioned(id, true, "")
		},
		"no daemon connects": func(*lt.Env, int64) {},
		"no result comes":    func(e *lt.Env, id int64) { connect(e, e.Service, id) },
	} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t)
			e.Service.Settings.ProvisionConnectTimeout = time.Second
			e.Service.Settings.ProvisionTimeout = 300 * time.Millisecond
			log := logging(e)
			w, p := waitsFor(t, e)
			wroteRunning(t, e, w.ID)
			if done, _ := p.Done(); done {
				t.Fatal("the start did not wait any more")
			}
			before := kicks(e)
			end(e, w.ID)
			cameUpOnce(t, e, w.ID, p, log)
			if kicks(e) == before {
				t.Error("the agents were not asked for a pass")
			}
		})
	}
}

// The other process waits as well: a workspace is RUNNING after its checkout, whichever process sees its
// container (qits-5492, qits-5566).
func TestTheOtherProcessWaitsForTheCheckoutToo(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
			log := logging(e)
			w, p := waitsFor(t, e)
			other := otherProcess(t, e)
			reconciles(other)
			waitsToo(t, other)
			staysProvisioning(t, e, w.ID, 200*time.Millisecond)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			reconciles(other)
			keepsNothing(t, other)
			cameUpOnce(t, e, w.ID, p, log)
		})
	}
}

// A checkout that failed is no success. The other process waits too, and the row is FAILED (qits-5492,
// qits-5566); one of an older release wrote the row of a lease RUNNING before.
func TestAFailedCheckoutOfARowTheOtherProcessSees(t *testing.T) {
	t.Run("lease, older release", func(t *testing.T) {
		e := lateEnv(t)
		e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
		log := logging(e)
		w, p := waitsFor(t, e)
		wroteRunning(t, e, w.ID)
		connect(e, e.Service, w.ID)
		e.Service.Provisioned(w.ID, false, "clone failed")
		nothingWaits(t, e)
		isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
		if done, ok := p.Done(); !done || ok {
			t.Errorf("the start's process: done %v, ok %v", done, ok)
		}
		if out := log.String(); strings.Contains(out, didNotComeUp) || !strings.Contains(out, "clone failed") {
			t.Errorf("logged: %s", out)
		}
	})
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
			w, p := waitsFor(t, e)
			other := otherProcess(t, e)
			reconciles(other)
			waitsToo(t, other)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, false, "clone failed")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
			reconciles(other)
			keepsNothing(t, other)
			failedOnce(t, e, w.ID, p, "clone failed")
		})
	}
}

// A daemon that connects, says its result, and a watch that sees its container, all at once: one of them
// begins the wait, and the result is not lost (qits-5492).
func TestAConnectionAndAReconcileAtOnceAreOneWait(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	e.Service.Settings.ProvisionTimeout = 10 * time.Second
	e.Service.Settings.ContainerMemoryMb = 64
	var ids []int64
	for range 6 {
		ids = append(ids, begun(t, e).ID)
	}
	other := otherProcess(t, e)
	var all sync.WaitGroup
	for _, id := range ids {
		all.Go(func() { other.ReconcileContainers(ctx) })
		all.Go(func() {
			other.DaemonConnected(id, daemonVersion)
			other.Provisioned(id, true, "")
		})
	}
	all.Wait()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		running := 0
		for _, id := range ids {
			if status(t, e, id) == apigen.WorkspaceRuntimeStatusRunning.String() {
				running++
			}
		}
		if running == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d are RUNNING: a result was lost", running, len(ids))
		}
	}
	e.Service.ReconcileContainers(ctx)
	other.ReconcileContainers(ctx)
	nothingWaits(t, e)
	keepsNothing(t, other)
	if names := e.Names(); count(names, "WorkspaceStarted") != len(ids) || slices.Contains(names, "WorkspaceFailed") {
		t.Fatalf("events: %v", names)
	}
}

// The daemon says its result once the watch has taken the wait, and before that wait has begun: the
// connection does not take the slot away from it (qits-5492).
func TestAConnectionLeavesTheWatchItsSlot(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	w, _ := waitsFor(t, e)
	other := otherProcess(t, e)
	var once sync.Once
	other.OnChange = func(string, int64) { // between the watch's write and its wait
		once.Do(func() {
			other.DaemonConnected(w.ID, daemonVersion)
			other.Provisioned(w.ID, true, "")
			eventually(t, "the connection is kept", func() bool { return row(t, e, w.ID).DaemonConnectedAt != nil })
			time.Sleep(100 * time.Millisecond) // a slot dropped would be so by now
		})
	}
	e.Nodes.Set(row(t, e, w.ID).ContainerID.String(), func(c *nodescontrol.Container) { c.Generation++ }) // a change to write
	other.ReconcileContainers(ctx)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	keepsNothing(t, other)
}

// The daemon is connected to the other process, and its checkout takes longer than this one waits for a
// connection (qits-5492).
func TestADaemonConnectedToTheOtherProcessIsNotMissing(t *testing.T) {
	for home, nodes := range homes {
		t.Run(home, func(t *testing.T) {
			for name, good := range map[string]bool{"good": true, "failed": false} {
				t.Run(name, func(t *testing.T) {
					e := lateEnv(t, nodes...)
					e.Service.Settings.ProvisionConnectTimeout = time.Second
					log := logging(e)
					w, p := waitsFor(t, e)
					other := otherProcess(t, e)
					other.DaemonConnected(w.ID, daemonVersion)
					staysProvisioning(t, e, w.ID, 1500*time.Millisecond)
					waitsToo(t, e.Service)
					other.Provisioned(w.ID, good, "clone failed")
					if good {
						becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
					} else {
						becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
					}
					reconciles(e.Service)
					keepsNothing(t, other)
					if good {
						cameUpOnce(t, e, w.ID, p, log)
					} else {
						failedOnce(t, e, w.ID, p, "clone failed")
					}
				})
			}
		})
	}
}

// No daemon connects to either process: both wait, and one of them says so (qits-5492).
func TestAStartWithoutADaemonFailsOnceWithTwoProcesses(t *testing.T) {
	for home, nodes := range homes {
		t.Run(home, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = time.Second
			w, p := waitsFor(t, e)
			other := otherProcess(t, e)
			other.Settings.ProvisionConnectTimeout = 300 * time.Millisecond
			lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap) }) // the overlap is over
			reconciles(other)
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
			keepsNothing(t, other)
			failedOnce(t, e, w.ID, p, "no workspace-daemon dialed home within 300ms")
			// It may still connect late, to the process that did not write the row.
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			nothingWaits(t, e)
		})
	}
}

// The other process gave the daemon up while this one still waits: it connects here, and the start goes on.
func TestADaemonTheOtherProcessGaveUpIsTakenOver(t *testing.T) {
	for home, nodes := range homes {
		t.Run(home, func(t *testing.T) {
			for name, atOnce := range map[string]bool{"the result comes at once": true, "the result comes later": false} {
				t.Run(name, func(t *testing.T) {
					e := lateEnv(t, nodes...)
					e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
					w, p := waitsFor(t, e)
					other := otherProcess(t, e)
					other.Settings.ProvisionConnectTimeout = 300 * time.Millisecond
					lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap) }) // the overlap is over
					reconciles(other)
					becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
					keepsNothing(t, other)
					reconciles(e.Service)
					waitsToo(t, e.Service)
					connect(e, e.Service, w.ID)
					if !atOnce {
						becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
					}
					e.Service.Provisioned(w.ID, true, "")
					becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
					nothingWaits(t, e)
					eventually(t, "the end of the start's process", func() bool { done, ok := p.Done(); return done && ok })
					if n := count(e.Names(), "WorkspaceStarted"); n != 1 {
						t.Fatalf("%d WorkspaceStarted", n)
					}
				})
			}
		})
	}
}

// The service is started again in the middle of a start (qits-5492).
func TestARestartDuringAStart(t *testing.T) {
	for home, nodes := range homes {
		t.Run(home, func(t *testing.T) {
			for name, connects := range map[string]bool{"the result is repeated": true, "no daemon connects": false} {
				t.Run(name, func(t *testing.T) {
					e := lateEnv(t, nodes...)
					e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
					back, stop := context.WithCancel(ctx)
					defer stop()
					e.Service.SetBackground(back)
					w, _ := waitsFor(t, e)
					stop()
					e.Service.Wait()
					again := otherProcess(t, e)
					again.Settings.ProvisionConnectTimeout = 300 * time.Millisecond
					if connects {
						again.DaemonConnected(w.ID, daemonVersion) // before its first reconcile
						again.Provisioned(w.ID, true, "")
						reconciles(again)
						becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
						keepsNothing(t, again)
						if names := e.Names(); count(names, "WorkspaceStarted") != 1 || slices.Contains(names, "WorkspaceFailed") {
							t.Fatalf("events: %v", names)
						}
						return
					}
					lifecycle.SetClock(again, func() time.Time { return time.Now().Add(lifecycle.Overlap) }) // the overlap is over
					reconciles(again)
					isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
					becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
					keepsNothing(t, again)
					failedOnce(t, e, w.ID, nil, "no workspace-daemon dialed home")
				})
			}
		})
	}
}

// A daemon too old to repeat its result may have said it to the process that started the workspace: for
// another one its connection is the result. The one that started it waits as before (qits-5492).
func TestADaemonTooOldToRepeatItsResult(t *testing.T) {
	for home, nodes := range homes {
		t.Run(home, func(t *testing.T) {
			for _, version := range []string{"2026.1227.100224", "", "dev"} {
				t.Run("version "+version, func(t *testing.T) {
					e := lateEnv(t, nodes...)
					e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
					log := logging(e)
					w, p := waitsFor(t, e)
					e.Service.DaemonConnected(w.ID, version)
					eventually(t, "the connection is kept", func() bool { return row(t, e, w.ID).DaemonConnectedAt != nil })
					staysProvisioning(t, e, w.ID, 200*time.Millisecond)
					other := otherProcess(t, e)
					other.DaemonConnected(w.ID, version)
					becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
					keepsNothing(t, other)
					reconciles(e.Service)
					cameUpOnce(t, e, w.ID, p, log)
					// It connects again after a deploy, and nothing happens.
					otherProcess(t, e).DaemonConnected(w.ID, version)
					e.Service.DaemonConnected(w.ID, version)
					cameUpOnce(t, e, w.ID, p, log)
				})
			}
			t.Run("connects late to the process that started it", func(t *testing.T) {
				e := lateEnv(t, nodes...)
				w := tooLate(t, e)
				e.Service.DaemonConnected(w.ID, "")
				becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
				time.Sleep(200 * time.Millisecond)
				isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
				e.Service.Provisioned(w.ID, false, "clone failed")
				becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
				nothingWaits(t, e)
			})
		})
	}
}

// Before its hello is read a connection has no version, and says nothing of the daemon's age (qits-5492).
func TestAConnectionWithoutItsHelloIsNoResult(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	w, _ := waitsFor(t, e)
	other := otherProcess(t, e)
	other.Registry.(*lt.Daemons).Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	other.ReconcileContainers(ctx)
	waitsToo(t, other)
	staysProvisioning(t, e, w.ID, 200*time.Millisecond)
	other.DaemonConnected(w.ID, daemonVersion)
	staysProvisioning(t, e, w.ID, 200*time.Millisecond)
	other.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

// The other process ends the start before the one that made it saw the container run, so that one never
// began its wait (qits-5492).
func TestAStartTheOtherProcessEndedBeforeItsWait(t *testing.T) {
	ends := map[string]func(*testing.T, *lifecycle.Service, int64){
		"up": func(_ *testing.T, other *lifecycle.Service, id int64) {
			other.DaemonConnected(id, daemonVersion)
			other.Provisioned(id, true, "")
		},
		"failed": func(_ *testing.T, other *lifecycle.Service, id int64) {
			other.DaemonConnected(id, daemonVersion)
			other.Provisioned(id, false, "clone failed")
		},
		"stopped": func(t *testing.T, other *lifecycle.Service, id int64) {
			if err := other.Stop(ctx, id, "alice"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, lt.NodeLab)
			log := logging(e)
			e.Nodes.StartsLong = true
			w := begun(t, e)
			p, ok := e.Service.Processes.Find(e.Service.Processes.ActiveFor(w.ID))
			if !ok {
				t.Fatal("the start has no process")
			}
			if slots, waits, _ := lifecycle.Kept(e.Service); slots != 1 || waits != 0 {
				t.Fatalf("%d slots, %d waits", slots, waits)
			}
			other := otherProcess(t, e)
			end(t, other, w.ID)
			eventually(t, "the end of the start", func() bool {
				return status(t, e, w.ID) != apigen.WorkspaceRuntimeStatusProvisioning.String()
			})
			keepsNothing(t, other)
			if name != "stopped" {
				e.Nodes.Set(row(t, e, w.ID).ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateRunning })
			}
			e.Service.ReconcileContainers(ctx)
			switch name {
			case "up":
				cameUpOnce(t, e, w.ID, p, log)
			case "failed":
				failedOnce(t, e, w.ID, p, "clone failed")
			case "stopped":
				nothingWaits(t, e)
				if done, ok := p.Done(); !done || ok {
					t.Errorf("the start's process: done %v, ok %v", done, ok)
				}
			}
		})
	}
}

// The row keeps its old status while a new start of it is placed, and the start keeps its slot (qits-5492).
func TestAReconcileLeavesANewStartItsSlot(t *testing.T) {
	for _, old := range []apigen.WorkspaceRuntimeStatus{apigen.WorkspaceRuntimeStatusRunning, apigen.WorkspaceRuntimeStatusFailed} {
		t.Run(old.String(), func(t *testing.T) {
			e := onNodes(t, lt.NodeLab)
			w := startedOnNodes(t, e)
			nothingWaits(t, e)
			if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
				t.Fatal(err)
			}
			lifecycle.SetAnswerWithin(e.Service, 50*time.Millisecond)
			preparing, end := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(end) })
			defer release()
			e.Nodes.BeforePrepare = func() { close(preparing); <-end }
			id, err := e.Service.Start(ctx, w.ID)
			if err != nil {
				t.Fatal(err)
			}
			<-preparing
			if _, err := e.Service.DB.Exec(ctx, "update workspace set runtime_status = $2, runtime_error = null where id = $1", w.ID, old.String()); err != nil {
				t.Fatal(err)
			}
			e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.Wanted, c.State = "running", nodescontrol.StateRunning })
			e.Service.ReconcileContainers(ctx)
			if slots, _, _ := lifecycle.Kept(e.Service); slots != 1 {
				t.Fatalf("%d slots", slots)
			}
			p, ok := e.Service.Processes.Find(id)
			if !ok {
				t.Fatal("the start has no process")
			}
			if done, _ := p.Done(); done {
				t.Fatal("the start's process ended")
			}
			release()
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			nothingWaits(t, e)
			eventually(t, "the end of the start's process", func() bool { done, ok := p.Done(); return done && ok })
		})
	}
}

func TestAStartThatFailsIsLogged(t *testing.T) {
	for name, end := range map[string]func(*lt.Env, int64){
		"no daemon connects": func(*lt.Env, int64) {},
		"no result comes":    func(e *lt.Env, id int64) { connect(e, e.Service, id) },
		"provision failed": func(e *lt.Env, id int64) {
			connect(e, e.Service, id)
			e.Service.Provisioned(id, false, "clone failed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, lt.NodeLab)
			e.Service.Settings.ProvisionTimeout = 300 * time.Millisecond
			log := logging(e)
			w, p := waitsFor(t, e)
			end(e, w.ID)
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
			nothingWaits(t, e)
			if n := strings.Count(log.String(), didNotComeUp); n != 1 {
				t.Errorf("logged %d times: %s", n, log)
			}
			if names := e.Names(); count(names, "WorkspaceFailed") != 1 || slices.Contains(names, "WorkspaceStarted") {
				t.Errorf("events: %v", names)
			}
			if done, ok := p.Done(); !done || ok {
				t.Errorf("the start's process: done %v, ok %v", done, ok)
			}
		})
	}
}

func TestARepeatedResultOfARunningWorkspaceChangesNothing(t *testing.T) {
	e := lateEnv(t)
	w, _ := started(t, e)
	nothingWaits(t, e)
	before, events := row(t, e, w.ID), e.Names()
	for range 3 {
		connect(e, e.Service, w.ID)
		e.Service.Provisioned(w.ID, true, "")
	}
	nothingWaits(t, e)
	if got := row(t, e, w.ID); got.RuntimeStatus != before.RuntimeStatus || got.RuntimeError != nil || !slices.Equal(e.Names(), events) {
		t.Fatalf("row: %s %s, events %v", got.RuntimeStatus, str(got.RuntimeError), e.Names())
	}
}

// seesAsBefore is a nodes-control whose list of containers is one from before: that of a process whose pass began then.
type seesAsBefore struct {
	lifecycle.Containers
	list []nodescontrol.Container
}

func (s *seesAsBefore) ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error) {
	if consumer != "" {
		return s.list, nil
	}
	return s.Containers.ListContainers(ctx, consumer)
}

// Two processes see the same container gone (qits-5836). While one starts it again, or after that, also when the answer was lost, the
// other one comes with what it saw before, and finds no memory for it. The row ends as the container is, and keeps its token.
func TestTwoProcessesStartAGoneContainerOnce(t *testing.T) {
	for _, when := range []string{"during", "after", "after a lost answer"} {
		t.Run(when, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			gone(e, w)
			other := otherProcess(t, e)
			before, err := e.Service.Containers.ListContainers(ctx, lifecycle.Consumer)
			if err != nil {
				t.Fatal(err)
			}
			other.Containers = &seesAsBefore{other.Containers, before}
			switch when {
			case "during":
				e.Service.Containers = &moment{Containers: e.Service.Containers, at: "request", event: func() { other.ReconcileContainers(ctx) }}
			case "after a lost answer":
				e.Service.Containers = &breaks{Containers: e.Service.Containers, call: "grant"}
			}
			e.Service.ReconcileContainers(ctx)
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.StartNoSpace = true })
			for range 2 {
				other.ReconcileContainers(ctx)
				e.Service.ReconcileContainers(ctx)
			}
			got := row(t, e, w.ID)
			k, _, _ := e.Nodes.Container(w.ContainerID.String())
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || str(got.CommissionedTokenID) != str(w.CommissionedTokenID) ||
				got.CommissionedTokenID == nil || *got.ContainerGeneration != k.Generation {
				t.Fatalf("the row: %s %s, token %v, generation %d of %d", got.RuntimeStatus, str(got.RuntimeError), got.CommissionedTokenID != nil,
					*got.ContainerGeneration, k.Generation)
			}
			if k.State != nodescontrol.StateRunning || len(e.Nodes.Starts) != 1 {
				t.Fatalf("the container is %s after %d starts", k.State, len(e.Nodes.Starts))
			}
		})
	}
}

// The process that was to start a gone container again ended before it did: another one does after 5 minutes.
func TestARestartThatItsProcessDidNotMake(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	pass := clock(e)
	w := startedOnNodes(t, e)
	gone(e, w)
	if _, err := e.Service.DB.Exec(ctx, "update workspace set container_gone_at = $2, container_generation = container_generation + 1 where id = $1", w.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.Service.ReconcileContainers(ctx)
	if got := status(t, e, w.ID); got != apigen.WorkspaceRuntimeStatusRunning.String() || len(e.Nodes.Starts) != 0 {
		t.Fatalf("%s after %d starts", got, len(e.Nodes.Starts))
	}
	pass(5*time.Minute + time.Second)
	e.Service.ReconcileContainers(ctx)
	if got := status(t, e, w.ID); got != apigen.WorkspaceRuntimeStatusRunning.String() || len(e.Nodes.Starts) != 1 {
		t.Fatalf("%s after %d starts", got, len(e.Nodes.Starts))
	}
}

// Somebody stops the workspace while its gone container is started again, which is refused: its start does not wait then.
func TestAStopDuringTheRestartOfAGoneContainer(t *testing.T) {
	e := shared(t, 50)
	w := startedOnNodes(t, e)
	another(e, "c1", 36000)
	gone(e, w)
	e.Service.Containers = &moment{Containers: e.Service.Containers, at: "request", event: func() {
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Error(err)
		}
	}}
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.QueuedAt != nil || got.RuntimeError != nil {
		t.Fatalf("%s queued %v %s", got.RuntimeStatus, got.QueuedAt, str(got.RuntimeError))
	}
}
