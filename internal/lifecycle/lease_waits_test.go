package lifecycle_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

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
