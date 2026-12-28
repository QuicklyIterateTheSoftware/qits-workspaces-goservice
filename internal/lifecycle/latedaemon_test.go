package lifecycle_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The daemon that connects after its start gave up waiting (qits-5438).

// lateEnv is an Env, with nodes-control when nodes are given, that waits only shortly for a daemon.
func lateEnv(t *testing.T, nodes ...string) *lt.Env {
	t.Helper()
	e := lt.New(t, "")
	if len(nodes) > 0 {
		e.WithNodes(t)
		e.PlaceOn(t, nodes...)
	}
	e.Service.Settings.ProvisionConnectTimeout = 300 * time.Millisecond
	return e
}

// begun starts a slot until its container runs, with no daemon yet.
func begun(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if e.Nodes == nil {
		e.System.Set(e.System.Last().ID, leases.StateRunning)
		e.Service.ReconcileLeases(ctx)
	}
	return w
}

// tooLate is a workspace FAILED since no daemon connected in time.
func tooLate(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	w := begun(t, e)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	nothingWaits(t, e)
	w = row(t, e, w.ID)
	if str(w.RuntimeError) != "no workspace-daemon dialed home within 300ms" || w.CommissionedTokenID == nil {
		t.Fatalf("row: %s token %s", str(w.RuntimeError), str(w.CommissionedTokenID))
	}
	return w
}

func becomes(t *testing.T, e *lt.Env, id int64, want apigen.WorkspaceRuntimeStatus) {
	t.Helper()
	eventually(t, want.String(), func() bool { return status(t, e, id) == want.String() })
}

// nothingWaits waits until no slot and no wait is left.
func nothingWaits(t *testing.T, e *lt.Env) {
	t.Helper()
	eventually(t, "nothing waits for a daemon", func() bool {
		slots, waits, _ := lifecycle.Kept(e.Service)
		return slots == 0 && waits == 0
	})
}

// locksAwaited waits until at least n connections of the test's database wait for a lock.
func locksAwaited(t *testing.T, e *lt.Env, n int, what string) {
	t.Helper()
	eventually(t, what, func() bool {
		var waiting int
		if err := e.Service.DB.QueryRow(ctx, "select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting >= n
	})
}

// daemonVersion is a daemon release that says its result again on every connection.
const daemonVersion = "2026.1227.100225"

func connect(e *lt.Env, s *lifecycle.Service, id int64) {
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: id, ConnectedAt: time.Now()})
	s.DaemonConnected(id, daemonVersion)
}

func TestADaemonThatConnectsLateBringsItsWorkspaceUp(t *testing.T) {
	for name, nodes := range map[string][]string{"lease": nil, "node": {lt.NodeLab}} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			w := tooLate(t, e)
			hints := make(chan string, 100)
			e.Service.OnChange = func(_ string, id int64) { hints <- status(t, e, id) }
			var kicks int
			e.Agents.Read(func(a *lt.Agents) { kicks = a.Kicks })
			connect(e, e.Service, w.ID)
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
			if got := row(t, e, w.ID); got.RuntimeError != nil {
				t.Fatalf("error: %s", str(got.RuntimeError))
			}
			if got := <-hints; got != apigen.WorkspaceRuntimeStatusProvisioning.String() {
				t.Fatalf("hint at %s", got)
			}
			// The reconciles leave the row to the wait.
			e.Service.ReconcileLeases(ctx)
			e.Service.ReconcileContainers(ctx)
			if got := status(t, e, w.ID); got != apigen.WorkspaceRuntimeStatusProvisioning.String() {
				t.Fatalf("not waited for: %s", got)
			}
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			nothingWaits(t, e)
			got := row(t, e, w.ID)
			if got.RuntimeError != nil || !sameID(got.LeaseID, w.LeaseID) || !sameID(got.ContainerID, w.ContainerID) || count(e.Names(), "WorkspaceStarted") != 1 {
				t.Fatalf("row: %+v, events %v", got, e.Names())
			}
			e.Agents.Read(func(a *lt.Agents) {
				if a.Kicks == kicks {
					t.Fatal("the agents were not asked for a pass")
				}
			})
			if _, _, late := lifecycle.Kept(e.Service); late != 0 {
				t.Fatalf("%d late rows are kept", late)
			}
		})
	}
}

func sameID(a, b *uuid.UUID) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// The result may follow the connection at once, and is not lost.
func TestALateDaemonsResultRightAfterItsConnectionCounts(t *testing.T) {
	e := lateEnv(t)
	w := tooLate(t, e)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

func TestALateDaemonIsTakenOverAfterARestartOfTheService(t *testing.T) {
	e := lateEnv(t)
	w := tooLate(t, e)
	was := e.Service
	again := lifecycle.New(&lifecycle.Service{Settings: was.Settings, DB: was.DB, Leases: was.Leases, Tokens: was.Tokens,
		Repositories: was.Repositories, Registry: was.Registry, AgentDaemons: was.AgentDaemons, Agents: was.Agents, Bus: was.Bus, Log: was.Log})
	back, cancel := context.WithCancel(ctx)
	again.SetBackground(back)
	t.Cleanup(func() { cancel(); again.Wait() })
	now := time.Now().Add(time.Hour)
	lifecycle.SetClock(again, func() time.Time { return now })
	if !again.AwaitsLateDaemon(w) {
		t.Fatal("the time does not begin when first asked")
	}
	now = now.Add(5 * time.Minute)
	if again.AwaitsLateDaemon(w) {
		t.Fatal("still held back after the grace")
	}
	connect(e, again, w.ID)
	again.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

func TestALateDaemonWhoseProvisionFailsFailsTheRow(t *testing.T) {
	e := lateEnv(t)
	w := tooLate(t, e)
	connect(e, e.Service, w.ID)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	e.Service.Provisioned(w.ID, false, "clone failed")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	nothingWaits(t, e)
	if got := str(row(t, e, w.ID).RuntimeError); got != "workspace-daemon self-provision failed: clone failed" {
		t.Fatalf("error: %s", got)
	}
	// It is no missed connection any more: the daemon connecting again changes nothing.
	connect(e, e.Service, w.ID)
	nothingWaits(t, e)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || e.Service.AwaitsLateDaemon(got) {
		t.Fatalf("row: %s", got.RuntimeStatus)
	}
}

// Only the missed connection is taken over, and only while the row names its container.
func TestAnotherFailureIsNotTakenOver(t *testing.T) {
	for name, change := range map[string]string{
		"target": "runtime_error = 'the target could not start the workspace'",
		"ended":  "lease_id = null",
		"closed": "status = 'ABANDONED'",
	} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t)
			w := tooLate(t, e)
			if _, err := e.Service.DB.Exec(ctx, "update workspace set "+change+" where id = $1", w.ID); err != nil {
				t.Fatal(err)
			}
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			nothingWaits(t, e)
			if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || e.Service.AwaitsLateDaemon(got) {
				t.Fatalf("row: %s", got.RuntimeStatus)
			}
		})
	}
}

// The lease of an ad-hoc workspace ends when its daemon does not connect: nothing is taken over.
func TestALateDaemonOfAnAdhocWorkspaceIsNotTakenOver(t *testing.T) {
	e := here(t)
	e.Service.Settings.AdhocConnectTimeout = 300 * time.Millisecond
	w, id := waiting(t, e)
	mustClaim(t, e, id)
	mustReport(t, e, id, "RUNNING", "RUNNING")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
	nothingWaits(t, e)
	if got := str(row(t, e, w.ID).RuntimeError); got != "no workspace-daemon dialed home within 300ms" {
		t.Fatalf("error: %s", got)
	}
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	nothingWaits(t, e)
	if got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed); e.Service.AwaitsLateDaemon(got) {
		t.Fatal("awaited")
	}
}

// The daemon connects, and says its result, after the wait ended and before FAILED is written.
func TestADaemonThatConnectsWhileTheRowIsWrittenFailedIsTakenOver(t *testing.T) {
	e := lateEnv(t)
	w := begun(t, e)
	tx, err := e.Service.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "select 1 from workspace where id = $1 for update", w.ID); err != nil {
		t.Fatal(err)
	}
	locksAwaited(t, e, 1, "the write of FAILED waits for the row")
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	// Without this the takeover can get the row first, and then nothing fails (qits-5635).
	locksAwaited(t, e, 2, "the takeover waits for the row, behind the write of FAILED")
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
	if names := e.Names(); !slices.Contains(names, "WorkspaceFailed") || count(names, "WorkspaceStarted") != 1 {
		t.Fatalf("events: %v", names)
	}
}

func TestAReconnectOfARunningWorkspaceLeavesNothingBehind(t *testing.T) {
	e := lateEnv(t)
	w, _ := started(t, e)
	nothingWaits(t, e)
	for range 3 {
		connect(e, e.Service, w.ID)
	}
	nothingWaits(t, e)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

// A daemon that connects again and again is waited for once.
func TestTwoLateConnectionsAreOneWait(t *testing.T) {
	e := lateEnv(t)
	w := tooLate(t, e)
	for range 5 {
		connect(e, e.Service, w.ID)
	}
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	e.Daemons.Disconnect(w.ID)
	connect(e, e.Service, w.ID)
	if slots, waits, _ := lifecycle.Kept(e.Service); slots != 1 || waits != 1 {
		t.Fatalf("%d slots, %d waits", slots, waits)
	}
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
	if n := count(e.Names(), "WorkspaceStarted"); n != 1 {
		t.Fatalf("%d WorkspaceStarted", n)
	}
}

// A stop ends the wait of a row taken over, so the next start does not wait for it.
func TestAStartAfterTheStopOfARowTakenOverIsAnOrdinaryOne(t *testing.T) {
	e := lateEnv(t)
	e.Service.Settings.ProvisionTimeout = time.Minute
	w := tooLate(t, e)
	connect(e, e.Service, w.ID)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Daemons.Disconnect(w.ID)
	nothingWaits(t, e)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.System.Set(e.System.Last().ID, leases.StateRunning)
	e.Service.ReconcileLeases(ctx)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
}

// whileFetching runs while a start, which has its token, fetches the agent configuration.
type whileFetching func()

func (f whileFetching) Fetch(context.Context) (lifecycle.AgentConfigurationResult, error) {
	f()
	return lifecycle.AgentConfigurationResult{Raw: "{}"}, nil
}

// A daemon of the old container does not take over the row of a start under way, whose container on a
// node has the same id.
func TestALateDaemonDoesNotTakeOverANewStart(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	w := tooLate(t, e)
	asked := false
	e.Service.AgentConfigurations = whileFetching(func() {
		asked = true
		e.Service.DaemonConnected(w.ID, daemonVersion)
		nothingWaits(t, e)
		if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
			str(got.CommissionedTokenID) == str(w.CommissionedTokenID) || e.Service.AwaitsLateDaemon(got) {
			t.Errorf("row: %s", got.RuntimeStatus)
		}
	})
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	if startedOnNodes2(t, e, w.ID); !asked {
		t.Fatal("the start fetched no agent configuration")
	}
}

func TestALateDaemonIsAwaitedForTheGrace(t *testing.T) {
	e := lateEnv(t)
	pass := clock(e)
	w := tooLate(t, e)
	pass(5*time.Minute - time.Second)
	if !e.Service.AwaitsLateDaemon(w) {
		t.Fatal("not awaited within the grace")
	}
	e.Service.Settings.LateDaemonGrace = 0
	if e.Service.AwaitsLateDaemon(w) {
		t.Fatal("awaited though it is switched off")
	}
	e.Service.Settings.LateDaemonGrace = 5 * time.Minute
	pass(time.Second)
	if e.Service.AwaitsLateDaemon(w) {
		t.Fatal("awaited after the grace")
	}
}

// Once the container is seen ended nothing is coming up any more.
func TestALateDaemonIsNotAwaitedOnceItsContainerEnded(t *testing.T) {
	ended := func(t *testing.T, e *lt.Env, w store.Workspace) {
		t.Helper()
		if !e.Service.AwaitsLateDaemon(row(t, e, w.ID)) {
			t.Fatal("not awaited before")
		}
		e.Service.ReconcileLeases(ctx)
		e.Service.ReconcileContainers(ctx)
		got := row(t, e, w.ID)
		if e.Service.AwaitsLateDaemon(got) || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
			!strings.HasPrefix(str(got.RuntimeError), "no workspace-daemon") {
			t.Fatalf("still awaited: %s %s", got.RuntimeStatus, str(got.RuntimeError))
		}
		if !slices.Contains(e.Tokens.DeletedIDs(), *w.CommissionedTokenID) {
			t.Fatal("its token was not deleted")
		}
	}
	for _, state := range []leases.LeaseState{leases.StateExited, leases.StateFailed, leases.StateEnded} {
		t.Run("lease "+string(state), func(t *testing.T) {
			e := lateEnv(t)
			w := tooLate(t, e)
			e.System.Set(w.LeaseID.String(), state)
			ended(t, e, w)
		})
	}
	for _, state := range []string{nodescontrol.StateExited, nodescontrol.StateStopped, nodescontrol.StateFailed, nodescontrol.StateGone, ""} {
		t.Run("node "+state, func(t *testing.T) {
			e := lateEnv(t, lt.NodeLab)
			w := tooLate(t, e)
			if state == "" {
				e.Nodes.Forget(w.ContainerID.String())
			} else {
				e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = state })
			}
			ended(t, e, w)
		})
	}
}

// A person's start does not wait for the late daemon.
func TestAPersonsStartWhileADaemonIsAwaitedStartsAtOnce(t *testing.T) {
	e := lateEnv(t)
	w := tooLate(t, e)
	if !e.Service.AwaitsLateDaemon(w) {
		t.Fatal("not awaited")
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || got.LeaseID == nil || *got.LeaseID == *w.LeaseID {
		t.Fatalf("row: %s lease %v", got.RuntimeStatus, got.LeaseID)
	}
}
