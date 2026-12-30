package lifecycle_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A daemon that is connected but says nothing for ProvisionTimeout (15m) leaves its workspace FAILED while keeping
// its token and container/lease for LeaselessGrace (5m) in case it is still cloning (qits-5974).

// silentStart starts a workspace, connects its daemon, and lets ProvisionTimeout elapse with no Provisioned frame.
func silentStart(t *testing.T, e *lt.Env) (store.Workspace, string) {
	t.Helper()
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	e.Service.Settings.ProvisionTimeout = 200 * time.Millisecond
	w, p := waitsFor(t, e)
	token := str(row(t, e, w.ID).CommissionedTokenID)
	connect(e, e.Service, w.ID)
	failedOnce(t, e, w.ID, p, "no result within")
	e.Service.Wait()
	got := row(t, e, w.ID)
	if !lifecycle.MayStillClone(got) || lifecycle.DaemonIsOver(got) {
		t.Fatalf("expected MayStillClone=true and DaemonIsOver=false, got %+v", got)
	}
	return got, token
}

func TestASilentDaemonIsEndedAfterGraceOnBothHomes(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			pass := clock(e)
			w, token := silentStart(t, e)

			// First reconcile records tokenSince; just before LeaselessGrace nothing is ended.
			reconciles(e.Service)
			pass(e.Service.Settings.LeaselessGrace - time.Second)
			reconciles(e.Service)
			got := row(t, e, w.ID)
			if !lifecycle.MayStillClone(got) || got.CommissionedTokenID == nil || e.Daemons.DropsOf(w.ID) != 0 {
				t.Fatalf("ended too early: token=%s drops=%d", str(got.CommissionedTokenID), e.Daemons.DropsOf(w.ID))
			}
			if nodes == nil {
				if l := e.System.Lease(got.LeaseID.String()); l.State != leases.StateRunning {
					t.Fatalf("lease ended too early: %s", l.State)
				}
			} else if c, _, _ := e.Nodes.Container(got.ContainerID.String()); c.Wanted != "running" {
				t.Fatalf("container stopped too early: %s", c.Wanted)
			}

			// Past LeaselessGrace: token cleared on row and deleted at qits-idp, daemon dropped, lease/container ended, agents kicked.
			var kicksBefore int
			e.Agents.Read(func(a *lt.Agents) { kicksBefore = a.Kicks })
			pass(time.Second)
			reconciles(e.Service)

			got = row(t, e, w.ID)
			if got.CommissionedTokenID != nil || got.CommissionedToken != nil || lifecycle.MayStillClone(got) || !lifecycle.DaemonIsOver(got) {
				t.Fatalf("not ended after grace: status=%s token=%s", got.RuntimeStatus, str(got.CommissionedTokenID))
			}
			eventually(t, "token deleted at qits-idp", func() bool { return slices.Contains(e.Tokens.DeletedIDs(), token) })
			if n := e.Daemons.DropsOf(w.ID); n != 1 || e.Daemons.Connected(w.ID) {
				t.Fatalf("daemon drops=%d connected=%v", n, e.Daemons.Connected(w.ID))
			}
			var kicksAfter int
			e.Agents.Read(func(a *lt.Agents) { kicksAfter = a.Kicks })
			if kicksAfter <= kicksBefore {
				t.Fatalf("agents not kicked: before=%d after=%d", kicksBefore, kicksAfter)
			}
			if nodes == nil {
				if l := e.System.Lease(w.LeaseID.String()); l.State == leases.StateRunning {
					t.Fatalf("lease still running after grace: %s", l.State)
				}
			} else if c, _, _ := e.Nodes.Container(w.ContainerID.String()); c.Wanted != "stopped" {
				t.Fatalf("container wanted=%s after grace, want stopped", c.Wanted)
			}
		})
	}
}

type failEndLeases struct {
	lifecycle.Leases
	fail bool
}

func (f *failEndLeases) EndLease(ctx context.Context, id, reason string) (leases.Lease, bool, error) {
	if f.fail {
		return leases.Lease{}, false, errors.New("temporary qits-system error")
	}
	return f.Leases.EndLease(ctx, id, reason)
}

// If ending the lease fails transiently when endDeadStarts clears the token, the next reconcile's applyToActive retries it.
func TestASilentDaemonLeaseEndRetryInReconcile(t *testing.T) {
	e := lateEnv(t)
	pass := clock(e)
	w, token := silentStart(t, e)

	flaky := &failEndLeases{Leases: e.Service.Leases, fail: true}
	e.Service.Leases = flaky

	e.Service.ReconcileLeases(ctx)
	pass(e.Service.Settings.LeaselessGrace)
	e.Service.ReconcileLeases(ctx)

	got := row(t, e, w.ID)
	if got.CommissionedTokenID != nil {
		t.Fatalf("token was not cleared: %s", *got.CommissionedTokenID)
	}
	eventually(t, "token deleted at qits-idp", func() bool { return slices.Contains(e.Tokens.DeletedIDs(), token) })
	if l := e.System.Lease(w.LeaseID.String()); l.State != leases.StateRunning {
		t.Fatalf("expected lease still running while EndLease failed, got %s", l.State)
	}

	// Once qits-system answers again, applyToActive sees a live lease on a non-live row with no token and ends it.
	flaky.fail = false
	e.Service.ReconcileLeases(ctx)
	if l := e.System.Lease(w.LeaseID.String()); l.State == leases.StateRunning {
		t.Fatalf("stray live lease was not ended on retry reconcile: %s", l.State)
	}
}

// A container on a node that exits/stops/fails/goes gone during minutes 15-20 clears its token immediately.
func TestASilentDaemonContainerEndingBeforeGraceClearsToken(t *testing.T) {
	for _, state := range []string{nodescontrol.StateExited, nodescontrol.StateStopped, nodescontrol.StateFailed, nodescontrol.StateGone} {
		t.Run(state, func(t *testing.T) {
			e := lateEnv(t, lt.NodeLab)
			w, token := silentStart(t, e)
			e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = state })
			e.Service.ReconcileContainers(ctx)
			got := row(t, e, w.ID)
			if got.CommissionedTokenID != nil || lifecycle.MayStillClone(got) || !lifecycle.DaemonIsOver(got) {
				t.Fatalf("state %s did not clear token: %+v", state, got)
			}
			eventually(t, "token deleted at qits-idp", func() bool { return slices.Contains(e.Tokens.DeletedIDs(), token) })
		})
	}
}

// A clone that finishes well in minutes 15-20 transitions cleanly to RUNNING and is not killed at minute 20.
func TestASilentDaemonLateProvisionedSuccessMovesToRunning(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			pass := clock(e)
			w, _ := silentStart(t, e)

			e.Service.ReconcileLeases(ctx)
			pass(2 * time.Minute)

			var kicksBefore int
			e.Agents.Read(func(a *lt.Agents) { kicksBefore = a.Kicks })
			e.Service.Provisioned(w.ID, true, "")
			e.Service.Wait()

			got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			if got.RuntimeError != nil || got.CommissionedTokenID == nil || lifecycle.MayStillClone(got) {
				t.Fatalf("unexpected row after late Provisioned(ok): %+v", got)
			}
			if n := count(e.Names(), lifecycle.EventWorkspaceStarted); n != 1 {
				t.Fatalf("WorkspaceStarted count=%d, want 1", n)
			}
			var kicksAfter int
			e.Agents.Read(func(a *lt.Agents) { kicksAfter = a.Kicks })
			if kicksAfter <= kicksBefore {
				t.Fatalf("agents not kicked after late Provisioned(ok): before=%d after=%d", kicksBefore, kicksAfter)
			}

			// Past minute 20: stays RUNNING, token intact, daemon not dropped, lease/container still live.
			pass(e.Service.Settings.LeaselessGrace + time.Minute)
			reconciles(e.Service)
			got = isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			if got.CommissionedTokenID == nil || e.Daemons.DropsOf(w.ID) != 0 {
				t.Fatalf("killed at minute 20: token=%s drops=%d", str(got.CommissionedTokenID), e.Daemons.DropsOf(w.ID))
			}
			if nodes == nil {
				if l := e.System.Lease(w.LeaseID.String()); l.State != leases.StateRunning {
					t.Fatalf("lease ended at minute 20: %s", l.State)
				}
			} else if c, _, _ := e.Nodes.Container(w.ContainerID.String()); c.Wanted != "running" {
				t.Fatalf("container stopped at minute 20: %s", c.Wanted)
			}
		})
	}
}

// During a deploy in minutes 15-20, the daemon reconnects to the other process and repeats Provisioned(true).
func TestASilentDaemonReconnectingToOtherProcessMovesToRunning(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			w, _ := silentStart(t, e)
			other := otherProcess(t, e)

			other.DaemonConnected(w.ID, daemonVersion)
			other.Provisioned(w.ID, true, "")
			other.Wait()

			got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			if got.RuntimeError != nil || got.CommissionedTokenID == nil {
				t.Fatalf("row not RUNNING after reconnect Provisioned: %+v", got)
			}
			if n := count(e.Names(), lifecycle.EventWorkspaceStarted); n != 1 {
				t.Fatalf("WorkspaceStarted count=%d, want 1", n)
			}
		})
	}
}

// A late Provisioned(false) in minutes 15-20 cleans up immediately without waiting for minute 20.
func TestASilentDaemonLateProvisionedFailureCleansUpAtOnce(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			w, token := silentStart(t, e)

			var kicksBefore int
			e.Agents.Read(func(a *lt.Agents) { kicksBefore = a.Kicks })
			e.Service.Provisioned(w.ID, false, "git clone exited 128")
			e.Service.Wait()

			got := row(t, e, w.ID)
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
				!strings.Contains(str(got.RuntimeError), "git clone exited 128") ||
				got.CommissionedTokenID != nil || lifecycle.MayStillClone(got) || !lifecycle.DaemonIsOver(got) {
				t.Fatalf("unexpected row after late failure: %+v", got)
			}
			eventually(t, "token deleted at qits-idp", func() bool { return slices.Contains(e.Tokens.DeletedIDs(), token) })
			if n := e.Daemons.DropsOf(w.ID); n != 1 {
				t.Fatalf("daemon drops=%d, want 1", n)
			}
			var kicksAfter int
			e.Agents.Read(func(a *lt.Agents) { kicksAfter = a.Kicks })
			if kicksAfter <= kicksBefore {
				t.Fatalf("agents not kicked: before=%d after=%d", kicksBefore, kicksAfter)
			}
			if nodes == nil {
				if l := e.System.Lease(w.LeaseID.String()); l.State == leases.StateRunning {
					t.Fatalf("lease still running after late failure: %s", l.State)
				}
			} else {
				e.Service.ReconcileContainers(ctx)
				if c, _, _ := e.Nodes.Container(w.ContainerID.String()); c.Wanted != "stopped" {
					t.Fatalf("container wanted=%s after late failure, want stopped", c.Wanted)
				}
			}
		})
	}
}

// A person's Stop always wins over a silent daemon, a late Provisioned, and endDeadStarts.
func TestAStopWinsOverASilentDaemon(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			pass := clock(e)
			w, _ := silentStart(t, e)
			e.Service.ReconcileLeases(ctx)

			if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
				t.Fatal(err)
			}
			got := row(t, e, w.ID)
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil ||
				lifecycle.MayStillClone(got) || lifecycle.DownByFailure(got) || lifecycle.DaemonIsOver(got) {
				t.Fatalf("stop did not take hold: %+v", got)
			}

			// A late Provisioned(true) after Stop is a no-op.
			e.Service.Provisioned(w.ID, true, "")
			e.Service.Wait()
			stoppedAndSilent(t, e, w.ID)

			// Past minute 20: stays STOPPED with no reason and no token.
			pass(e.Service.Settings.LeaselessGrace + time.Minute)
			reconciles(e.Service)
			stoppedAndSilent(t, e, w.ID)
		})
	}
}

// endDeadStarts skips a lease row whose daemon is awaited under LateDaemonGrace.
func TestALateDaemonOnLeaseIsNotEndedDuringLateDaemonGrace(t *testing.T) {
	e := lateEnv(t)
	e.Service.Settings.LateDaemonGrace = 5 * time.Minute
	e.Service.Settings.LeaselessGrace = 2 * time.Minute
	pass := clock(e)
	w := tooLate(t, e)

	e.Service.ReconcileLeases(ctx)
	pass(3 * time.Minute) // past LeaselessGrace (2m), still within LateDaemonGrace (5m)
	e.Service.ReconcileLeases(ctx)
	got := row(t, e, w.ID)
	if got.CommissionedTokenID == nil || e.System.Lease(w.LeaseID.String()).State != leases.StateRunning {
		t.Fatalf("ended during LateDaemonGrace: token=%s lease=%s", str(got.CommissionedTokenID), e.System.Lease(w.LeaseID.String()).State)
	}

	pass(2 * time.Minute) // now past LateDaemonGrace (5m) as well
	e.Service.ReconcileLeases(ctx)
	got = row(t, e, w.ID)
	if got.CommissionedTokenID != nil || e.System.Lease(w.LeaseID.String()).State == leases.StateRunning {
		t.Fatalf("not ended after LateDaemonGrace: token=%s lease=%s", str(got.CommissionedTokenID), e.System.Lease(w.LeaseID.String()).State)
	}
}
