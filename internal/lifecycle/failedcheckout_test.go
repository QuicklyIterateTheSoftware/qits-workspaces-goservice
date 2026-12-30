package lifecycle_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// The daemon stays connected after its checkout failed, and never tries it again (qits-5949).

func TestAFailedCheckoutEndsItsDaemonAtOnce(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
			w, p := waitsFor(t, e)
			token := str(row(t, e, w.ID).CommissionedTokenID)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, false, "clone failed")
			failedOnce(t, e, w.ID, p, "clone failed")
			got := row(t, e, w.ID)
			if got.CommissionedTokenID != nil || got.CommissionedToken != nil || !lifecycle.DaemonIsOver(got) {
				t.Fatalf("the row has token %s", str(got.CommissionedTokenID))
			}
			eventually(t, "the token is deleted at qits-idp", func() bool { return slices.Contains(e.Tokens.DeletedIDs(), token) })
			if n := e.Daemons.DropsOf(w.ID); n != 1 || e.Daemons.Connected(w.ID) {
				t.Fatalf("its daemon was dropped %d times", n)
			}
			if nodes == nil {
				lease := got.LeaseID.String()
				eventually(t, "its lease ends", func() bool { return e.System.Lease(lease).State != leases.StateRunning })
			} else {
				reconciles(e.Service)
				if c, _, _ := e.Nodes.Container(got.ContainerID.String()); c.Wanted != "stopped" {
					t.Fatalf("its container is wanted %s", c.Wanted)
				}
			}
			// The next one is an ordinary start.
			if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			if nodes == nil {
				e.System.Set(e.System.Last().ID, leases.StateRunning)
				e.Service.ReconcileLeases(ctx)
			}
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			nothingWaits(t, e)
			reconciles(e.Service)
			if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning); got.CommissionedTokenID == nil || e.Daemons.DropsOf(w.ID) != 1 {
				t.Fatalf("a healthy daemon was ended: %+v", got)
			}
		})
	}
}

// One that did not say its result in time may still be cloning.
func TestADaemonThatStillClonesIsNotEnded(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout, e.Service.Settings.ProvisionTimeout = 10*time.Second, 300*time.Millisecond
			w, p := waitsFor(t, e)
			connect(e, e.Service, w.ID)
			failedOnce(t, e, w.ID, p, "no result within")
			e.Service.Wait()
			reconciles(e.Service)
			got := row(t, e, w.ID)
			if got.CommissionedTokenID == nil || lifecycle.DaemonIsOver(got) || e.Daemons.DropsOf(w.ID) != 0 {
				t.Fatalf("ended: token %s, %d drops", str(got.CommissionedTokenID), e.Daemons.DropsOf(w.ID))
			}
			if nodes == nil {
				if l := e.System.Lease(got.LeaseID.String()); l.State != leases.StateRunning {
					t.Fatalf("its lease is %s", l.State)
				}
			} else if c, _, _ := e.Nodes.Container(got.ContainerID.String()); c.Wanted != "running" {
				t.Fatalf("its container is wanted %s", c.Wanted)
			}
		})
	}
}

// The workspace runs, as another process wrote: this one's word of a failed checkout ends nothing.
func TestAFailedCheckoutOfARunningWorkspaceEndsNothing(t *testing.T) {
	e := lateEnv(t)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	w, _ := waitsFor(t, e)
	wroteRunning(t, e, w.ID)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, false, "clone failed")
	nothingWaits(t, e)
	e.Service.Wait()
	got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if got.CommissionedTokenID == nil || e.Daemons.DropsOf(w.ID) != 0 || e.System.Lease(got.LeaseID.String()).State != leases.StateRunning {
		t.Fatalf("ended: %+v", got)
	}
}

// A person stops the workspace after its checkout failed: no reason and no token stay.
func TestAStopAfterAFailedCheckoutHolds(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	w, p := waitsFor(t, e)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, false, "clone failed")
	failedOnce(t, e, w.ID, p, "clone failed")
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Service.Wait()
	reconciles(e.Service)
	stoppedAndSilent(t, e, w.ID)
	if lifecycle.DaemonIsOver(row(t, e, w.ID)) {
		t.Error("a workspace that is stopped counts as one whose checkout failed")
	}
}

// An ad-hoc workspace keeps its token until its lease has ended on the person's machine, as before.
func TestAFailedCheckoutOfAnAdhocWorkspace(t *testing.T) {
	e := here(t)
	w, id := waiting(t, e)
	mustClaim(t, e, id)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, false, "clone failed")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	nothingWaits(t, e)
	e.Service.Wait()
	if got := row(t, e, w.ID); !strings.Contains(str(got.RuntimeError), "clone failed") || got.CommissionedTokenID == nil || e.Daemons.DropsOf(w.ID) != 0 {
		t.Fatalf("token %s, %d drops: %s", str(got.CommissionedTokenID), e.Daemons.DropsOf(w.ID), str(got.RuntimeError))
	}
}
