package agents_test

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const silentError = "workspace-daemon self-provision failed: no result within 900000ms"

func (e *env) makeSilent(slot int64) {
	e.t.Helper()
	e.down(slot, failed, silentError)
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = ptr("token-silent") })
}

// During a deploy, when the silent daemon is connected to the other process (so this process does not see it in its
// daemon registry), neither drive nor bringUp starts a new container over it during the 5-minute grace (qits-5974).
func TestASilentDaemonAtTheOtherProcessGetsItsGrace(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-silent-other", "go")
	// Daemon is connected to the OTHER process, not this one.
	e.daemon.setLive(slot, false)
	e.makeSilent(slot)

	before := e.lifeStarts(slot)
	e.pass()
	if r := e.row(id); e.lifeStarts(slot) != before || r.StartRefusal != nil {
		t.Fatalf("drive did not hold for silent daemon on other process: starts=%d refusal=%v", e.lifeStarts(slot)-before, r.StartRefusal)
	}

	// A message delivery (bringUp) also holds for the silent daemon.
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(id), "please continue", false, ""); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if r := e.row(id); e.lifeStarts(slot) != before || r.StartRefusal != nil || r.PendingText == nil {
		t.Fatalf("bringUp did not hold for silent daemon on other process: starts=%d refusal=%v", e.lifeStarts(slot)-before, r.StartRefusal)
	}

	// Once endDeadStarts clears the token at minute 20, retries begin.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("starts=%d after token cleared, want %d", e.lifeStarts(slot), before+1)
	}
}

// An agent without a worktree stays on its workspace while the silent daemon may still be cloning (drive).
func TestAnAgentWithNoWorktreeStaysWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-silent-new", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	e.leaseWaits()
	e.daemon.setLive(slot, false)
	e.makeSilent(slot)

	starts := e.lifeStarts(slot)
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot || r.RunState != apigen.AgentRunStateRunning.String() ||
		r.ProvisionFailures != 0 || len(e.payloads(agents.EventRequeued)) != 0 || e.lifeStarts(slot) != starts {
		t.Fatalf("agent did not stay while daemon may still clone: %+v", r)
	}

	// Once the token is cleared, it is requeued as usual.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if r := e.row(id); r.ProvisionFailures != 1 || len(e.payloads(agents.EventRequeued)) != 1 {
		t.Fatalf("not requeued after token cleared: %+v", r)
	}
}

// A project workspace is not restarted in place while its silent daemon may still be cloning (restartInPlace).
func TestAProjectWorkspaceIsNotRestartedInPlaceWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	w, err := e.q.InsertProjectSlot(context.Background(), store.InsertProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	e.makeSilent(w.ID)
	e.pass()
	e.pass()
	if a := e.agentRow(desk); a.RunState != apigen.AgentRunStateQueued.String() || e.lifeStarts(w.ID) != 0 {
		t.Fatalf("desk=%s starts=%d while daemon may still clone", a.RunState, e.lifeStarts(w.ID))
	}
	e.setWorkspace(w.ID, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(w.ID) != 1 {
		t.Fatalf("starts=%d after token cleared, want 1", e.lifeStarts(w.ID))
	}
}

// Cleanup does not start or remove an obsolete agent on a failed slot while its silent daemon may still be cloning.
func TestTheCleanupHoldsWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-silent-cleanup", "go")
	e.daemon.setLive(slot, false)
	long := time.Now().Add(-time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.ObsoleteAt = apigen.AgentStateObsolete.String(), ptr("DONE"), &long
		a.LastActivityAt, a.PendingText = &long, nil
	})
	e.makeSilent(slot)
	before := e.lifeStarts(slot)
	e.pass()
	if e.lifeStarts(slot) != before || len(e.deferrals()) != 0 {
		t.Fatalf("cleanup acted while daemon may still clone: starts=%d deferrals=%v", e.lifeStarts(slot)-before, e.deferrals())
	}
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if e.lifeStarts(slot) != before+1 {
		t.Fatalf("cleanup did not start slot after token cleared: starts=%d", e.lifeStarts(slot)-before)
	}
}

// A queued worker does not discard its failed workspace while its silent daemon may still be cloning (workerSlotFor).
func TestAQueuedWorkerHoldsWhileDaemonMayStillClone(t *testing.T) {
	e := newEnv(t, func(a *config.Agents) { a.Workers, a.GoalQuiet = true, 0 })
	e.projects.set(func(f *fakeProjects) {
		f.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}
	})
	id := e.newWorker("go").ID
	slot := *e.row(id).WorkspaceID
	// Put the worker back to QUEUED without ever having started in the slot, with the slot silent.
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.RunState = apigen.AgentRunStateQueued.String()
		a.WorkspaceID, a.PlacedAt, a.StartedWorkspaceID, a.StartedAt, a.LastActivityAt, a.CommandID, a.SessionID = nil, nil, nil, nil, nil, nil, nil
	})
	e.makeSilent(slot)

	e.pass()
	if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("worker workspace was discarded while daemon may still clone: status=%s", w.Status)
	}
	if r := e.row(id); r.RunState != apigen.AgentRunStateQueued.String() {
		t.Fatalf("worker runState=%s, want QUEUED", r.RunState)
	}

	// Once the token is cleared, workerSlotFor discards the failed workspace and creates a new one.
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil })
	e.pass()
	if w := e.workspace(slot); w.Status == apigen.WorkspaceStatusActive.String() {
		t.Fatalf("worker workspace was not discarded after token cleared")
	}
}

func newEnvOnLeases(t *testing.T, l *lt.Env) *env {
	t.Helper()
	settings := config.AgentDefaults()
	settings.SweepInterval, settings.ActivitySweepInterval, settings.StandingReconcileInterval = time.Hour, time.Hour, time.Hour
	settings.SettleBeforeTurn = 0
	pool := l.Service.DB.(*db.Pool)
	e := &env{t: t, db: pool, q: store.New(pool), bus: l.Bus, logs: l.Logs, daemon: newDaemon(), tokens: &fakeTokens{}, projects: newProjects()}
	e.svc = agents.New(&agents.Service{Settings: settings, Domain: "example.test", DB: pool, Lifecycle: l.Service,
		Repositories: l.Repos, Projects: e.projects, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus,
		Log: l.Logs.Logger(slog.DiscardHandler)})
	l.Service.Agents = e.svc.Port()
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.svc.Run(ctx)
	t.Cleanup(func() {
		cancel()
		e.svc.Wait()
	})
	e.idle()
	return e
}

// End-to-end on a qits-system lease: a silent daemon is ended after 5 minutes, its token is deleted, and the scheduler
// retries the workspace on a fresh lease (AC 1 & AC 2).
func TestASilentDaemonOnALeaseIsEndedAndRetried(t *testing.T) {
	l := lt.New(t, "")
	l.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	l.Service.Settings.ProvisionTimeout = 200 * time.Millisecond
	l.Service.Settings.LeaselessGrace = 200 * time.Millisecond
	e := newEnvOnLeases(t, l)
	l.Daemons.OnDrop = func(rowID int64) {
		e.daemon.setLive(rowID, false)
		e.svc.Listener().DaemonDisconnected(rowID)
	}

	d := e.dispatch("w-lease-silent", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	// First start succeeds so the agent has a worktree in this slot.
	e.until("first lease", slot, func(w store.Workspace) bool { return w.LeaseID != nil })
	firstLease := e.workspace(slot).LeaseID.String()
	l.System.Set(firstLease, leases.StateRunning)
	l.Service.ReconcileLeases(context.Background())
	e.until("PROVISIONING", slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	e.hello(slot, "2026.1229.1")
	l.Service.Provisioned(slot, true, "")
	e.until("RUNNING", slot, runs)
	e.pass()
	e.setAgent(id, func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })

	// Container exits, then a person starts it again and the daemon connects but stays silent.
	l.System.Set(firstLease, leases.StateExited)
	l.Daemons.Disconnect(slot)
	e.gone(slot)
	l.Service.ReconcileLeases(context.Background())
	l.System.Set(firstLease, leases.StateEnded)
	l.Service.ReconcileLeases(context.Background())
	e.idle()

	if _, err := l.Service.Start(context.Background(), slot); err != nil {
		t.Fatal(err)
	}
	silentLease := e.workspace(slot).LeaseID.String()
	silentToken := deref(e.workspace(slot).CommissionedTokenID)
	l.System.Set(silentLease, leases.StateRunning)
	l.Service.ReconcileLeases(context.Background())
	e.until("PROVISIONING 2", slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	e.hello(slot, "2026.1229.1")

	// Wait for ProvisionTimeout -> FAILED with MayStillClone=true.
	e.until("FAILED silent", slot, func(w store.Workspace) bool { return lifecycle.MayStillClone(w) })
	l.Service.Wait()

	// Reconcile records tokenSince; during the grace, no new lease is requested.
	l.Service.ReconcileLeases(context.Background())
	e.pass()
	if got := e.workspace(slot); got.LeaseID == nil || got.LeaseID.String() != silentLease {
		t.Fatalf("lease changed during grace: %+v", got)
	}

	// After LeaselessGrace: reconcile ends the lease, clears token on row and at qits-idp, and kicks scheduler to retry.
	time.Sleep(l.Service.Settings.LeaselessGrace + 50*time.Millisecond)
	l.Service.ReconcileLeases(context.Background())
	e.until("token deleted at qits-idp", slot, func(store.Workspace) bool {
		return slices.Contains(l.Tokens.DeletedIDs(), silentToken)
	})
	if l.System.Lease(silentLease).State == leases.StateRunning {
		t.Fatalf("silent lease still running after grace")
	}
	// Mark old lease ended so the retry can proceed cleanly.
	l.System.Set(silentLease, leases.StateEnded)
	l.Service.ReconcileLeases(context.Background())
	e.pass()

	// A new lease is requested by the scheduler retry.
	e.until("retried on new lease", slot, func(w store.Workspace) bool {
		return w.LeaseID != nil && w.LeaseID.String() != silentLease
	})
	retriedLease := e.workspace(slot).LeaseID.String()
	l.System.Set(retriedLease, leases.StateRunning)
	l.Service.ReconcileLeases(context.Background())
	e.until("PROVISIONING 3", slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	e.hello(slot, "2026.1229.1")
	l.Service.Provisioned(slot, true, "")
	e.until("RUNNING after retry", slot, runs)
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("agent did not restart after retry succeeded")
	}
}
