package lifecycle_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// Every process that sees a lease RUNNING waits for the workspace's daemon, whoever asked for the lease
// (qits-5566). See two_processes_test.go for what leases and nodes have in common.

// The process that asked for the lease is of an older release, which does not write down that the daemon is
// connected to it: the other one does not call the daemon missing while the two may run at once.
func TestADaemonAtAnOlderReleaseIsNotMissing(t *testing.T) {
	e := lateEnv(t) // the daemon has 300ms to connect
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	w, _ := waitsFor(t, e)
	other := otherProcess(t, e)
	other.Settings.ProvisionConnectTimeout = 300 * time.Millisecond
	other.ReconcileLeases(ctx)
	waitsToo(t, other)
	staysProvisioning(t, e, w.ID, 700*time.Millisecond)
	// The older one ends, and the daemon connects here.
	other.DaemonConnected(w.ID, daemonVersion)
	other.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	keepsNothing(t, other)
}

// The service is started again twice in the middle of a start, and the daemon was connected in between: the
// last process gets its result, or ends the start when none comes.
func TestTwoRestartsDuringAStart(t *testing.T) {
	for name, comes := range map[string]bool{"the daemon comes": true, "it does not": false} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t)
			back, stop := context.WithCancel(ctx)
			defer stop()
			e.Service.SetBackground(back)
			w, _ := asks(t, e)
			stop()
			e.Service.Wait()
			e.System.Set(e.System.Last().ID, leases.StateRunning, onTarget)

			second := otherProcess(t, e)
			back, stop = context.WithCancel(ctx)
			defer stop()
			second.SetBackground(back)
			second.ReconcileLeases(ctx)
			second.DaemonConnected(w.ID, daemonVersion)
			eventually(t, "the connection is kept", func() bool { return row(t, e, w.ID).DaemonConnectedAt != nil })
			stop()
			second.Wait()

			third := otherProcess(t, e)
			third.Settings.ProvisionTimeout = 500 * time.Millisecond
			lifecycle.SetClock(third, func() time.Time { return time.Now().Add(lifecycle.Overlap) })
			third.ReconcileLeases(ctx)
			waitsToo(t, third)
			staysProvisioning(t, e, w.ID, 400*time.Millisecond) // it was connected, so it is not missing
			if comes {
				third.DaemonConnected(w.ID, daemonVersion)
				third.Provisioned(w.ID, true, "")
				becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
				keepsNothing(t, third)
				return
			}
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
			keepsNothing(t, third)
			if got := row(t, e, w.ID); !strings.Contains(str(got.RuntimeError), "no result within 500ms") {
				t.Errorf("error: %s", str(got.RuntimeError))
			}
			if names := e.Names(); count(names, "WorkspaceFailed") != 1 {
				t.Errorf("events: %v", names)
			}
		})
	}
}

// The other process still waits for the daemon of a lease that is gone when the workspace has the next one:
// that one gets a wait of its own.
func TestAWaitForTheLeaseBeforeIsNoWaitForThisOne(t *testing.T) {
	e := lt.New(t, "")
	w, _ := asks(t, e)
	e.System.Set(e.System.Last().ID, leases.StateRunning, onTarget)
	other := otherProcess(t, e)
	other.ReconcileLeases(ctx)
	waitsToo(t, other)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.System.Set(e.System.Last().ID, leases.StateRunning, onTarget)
	other.ReconcileLeases(ctx)
	time.Sleep(100 * time.Millisecond) // the wait before has ended by now, and took nothing with it
	waitsToo(t, other)
	other.DaemonConnected(w.ID, daemonVersion)
	other.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	keepsNothing(t, other)
}

// A connection of the lease before says nothing of this one's daemon.
func TestANewLeaseForgetsTheConnection(t *testing.T) {
	e := lateEnv(t)
	w, _ := asks(t, e)
	connect(e, e.Service, w.ID)
	eventually(t, "the connection is kept", func() bool { return row(t, e, w.ID).DaemonConnectedAt != nil })
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Disconnect(w.ID)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.DaemonConnectedAt != nil {
		t.Fatalf("connected at %s", got.DaemonConnectedAt)
	}
	e.System.Set(e.System.Last().ID, leases.StateRunning, onTarget)
	e.Service.ReconcileLeases(ctx)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
}

// The daemon connects before this process heard that the lease was granted: the start goes on at once.
func TestADaemonThatWasFasterThanTheStream(t *testing.T) {
	e := lt.New(t, "")
	w, l := asks(t, e)
	connect(e, e.Service, w.ID)
	if becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning); row(t, e, w.ID).QueuedAt != nil {
		t.Error("the row is still queued")
	}
	for _, state := range []leases.LeaseState{leases.StateGranted, leases.StateRunning} {
		e.System.Set(l.ID, state, onTarget)
		e.Service.ReconcileLeases(ctx)
	}
	staysProvisioning(t, e, w.ID, 200*time.Millisecond)
	if row(t, e, w.ID).TargetID == nil {
		t.Error("the row names no target")
	}
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
}

// The database is away while the daemon connects to a process that did not ask for the lease: what the daemon
// said is kept for the reconcile.
func TestAResultIsKeptWhenItsConnectionCouldNotBeWritten(t *testing.T) {
	e := lt.New(t, "")
	w, l := asks(t, e)
	other := otherProcess(t, e)
	other.Settings.ProvisionTimeout = 500 * time.Millisecond
	db := &flakyDB{DB: other.DB}
	other.DB = db
	db.fail.Store(1)
	other.DaemonConnected(w.ID, daemonVersion)
	other.Provisioned(w.ID, true, "")
	eventually(t, "the failed commit", func() bool { return db.fail.Load() < 1 })
	eventually(t, "no wait is left", func() bool { _, waits, _ := lifecycle.Kept(other); return waits == 0 })
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued)
	e.System.Set(l.ID, leases.StateRunning, onTarget)
	other.ReconcileLeases(ctx)
	eventually(t, "the end of the start", func() bool { return status(t, e, w.ID) != apigen.WorkspaceRuntimeStatusProvisioning.String() })
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	keepsNothing(t, other)
}

// The daemon of an ad-hoc workspace is connected to the other process, and its checkout takes longer than
// this one waits for a connection: the lease is not ended.
func TestAnAdhocDaemonConnectedToTheOtherProcessIsNotMissing(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	mustClaim(t, e, id)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	connect(e, e.Service, w.ID)
	eventually(t, "the connection is kept", func() bool { return row(t, e, w.ID).DaemonConnectedAt != nil })
	other := otherProcess(t, e)
	other.Settings.AdhocConnectTimeout = 300 * time.Millisecond
	lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap) })
	other.ReconcileLeases(ctx)
	waitsToo(t, other)
	staysProvisioning(t, e, w.ID, 700*time.Millisecond)
	if got := keptRow(t, e, id); got.State != "RUNNING" {
		t.Errorf("the lease is %s", got.State)
	}
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

// The agents' scheduler is asked for a pass for what the stream alone moves.
func TestALeaseThatMovesLiveAsksForAPass(t *testing.T) {
	for state, want := range map[leases.LeaseState]apigen.WorkspaceRuntimeStatus{
		leases.StateGranted: apigen.WorkspaceRuntimeStatusProvisioning,
		leases.StateExited:  apigen.WorkspaceRuntimeStatusFailed,
		leases.StateFailed:  apigen.WorkspaceRuntimeStatusFailed,
		leases.StateEnded:   apigen.WorkspaceRuntimeStatusStopped,
	} {
		t.Run(string(state), func(t *testing.T) {
			e := lt.New(t, "")
			lifecycle.SetOutcomeAfter(e.Service, 0)
			e.System.Live(true)
			follow(t, e.Service)
			followed(t, e, 1)
			w, l := asks(t, e)
			before := kicks(e)
			tells(e, l.ID, state, onTarget)
			becomes(t, e, w.ID, want)
			eventually(t, "a pass", func() bool { return kicks(e) > before })
			if slices.Contains(e.Names(), "WorkspaceStarted") {
				t.Errorf("events: %v", e.Names())
			}
		})
	}
}
