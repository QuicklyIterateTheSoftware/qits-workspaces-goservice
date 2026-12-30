package lifecycle_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// In-place renewal on nodes-control with keepOnPullFailure (qits-5983, imagefirst.go).

const newImage = "2026.1229.999999"

// deskBefore is a desk that runs on nas, before an image that nas does not have.
func deskBefore(t *testing.T, takes time.Duration) (*lt.Env, store.Workspace) {
	t.Helper()
	e := onNodes(t, lt.NodeNas)
	d := desk(t, e)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = takes })
	return e, d
}

func renewOnNodes(t *testing.T, s *lifecycle.Service, id int64) bool {
	t.Helper()
	handled, err := s.RenewOnNodes(ctx, id, "the renewal of a project workspace")
	if err != nil {
		t.Fatal(err)
	}
	return handled
}

// runsOn fails unless the row runs with the container that it had (same ID, generation, token).
func runsOn(t *testing.T, e *lt.Env, was store.Workspace) store.Workspace {
	t.Helper()
	now := row(t, e, was.ID)
	if now.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || now.ContainerID == nil || *now.ContainerID != *was.ContainerID ||
		*now.ContainerGeneration != *was.ContainerGeneration || str(now.CommissionedTokenID) != str(was.CommissionedTokenID) {
		t.Fatalf("the row: %+v", now)
	}
	if c, _, ok := e.Nodes.Container(was.ContainerID.String()); !ok || c.State != nodescontrol.StateRunning || c.Wanted != "running" {
		t.Fatalf("the old container: %+v", c)
	}
	return now
}

func renewalPuts(e *lt.Env, containerID string) []lt.Put {
	var out []lt.Put
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		for _, p := range n.Puts {
			if p.ID == containerID && p.Request.KeepOnPullFailure {
				out = append(out, p)
			}
		}
	})
	return out
}

func TestRenewalPutsKeepOnPullFailureInPlace(t *testing.T) {
	e, d := deskBefore(t, 0)
	prepBefore := len(e.Nodes.PreparePuts())
	if !renewOnNodes(t, e.Service, d.ID) {
		t.Fatal("expected handled=true for nodes-control workspace")
	}
	// Zero 16 MiB pre-pull helper containers, zero extra 512 MiB prepare jobs.
	if n := len(e.Nodes.PullPuts()); n != 0 {
		t.Fatalf("created %d 16 MiB image preparation containers, want 0", n)
	}
	if got := len(e.Nodes.PreparePuts()); got != prepBefore {
		t.Fatalf("prepare puts = %d, want %d (prepare must be skipped on renewal)", got, prepBefore)
	}
	puts := renewalPuts(e, d.ContainerID.String())
	if len(puts) != 1 {
		t.Fatalf("renewal puts = %d, want 1", len(puts))
	}
	req := puts[0].Request
	if !req.KeepOnPullFailure {
		t.Fatal("KeepOnPullFailure = false, want true")
	}
	if !strings.HasSuffix(req.Image, ":"+newImage) {
		t.Fatalf("Image = %q, want suffix :%s", req.Image, newImage)
	}
	if req.RegistryLogin == nil {
		t.Fatal("RegistryLogin is nil")
	}
	if req.Secrets["QITS_TOKEN"] != str(d.CommissionedToken) {
		t.Fatalf("QITS_TOKEN was not reused from existing running workspace")
	}
	if e.Nodes.GaveUp(d.ContainerID.String()) {
		t.Fatal("container was given up")
	}
	got := row(t, e, d.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || *got.ContainerGeneration != *d.ContainerGeneration+1 {
		t.Fatalf("row after renewal PUT: status=%s gen=%v (was %v)", got.RuntimeStatus, got.ContainerGeneration, d.ContainerGeneration)
	}
	// Second pass while pull is in flight does not spam PUTs.
	if !renewOnNodes(t, e.Service, d.ID) {
		t.Fatal("expected handled=true")
	}
	if len(renewalPuts(e, d.ContainerID.String())) != 1 {
		t.Fatalf("spammed PUT while renewal in flight: %d", len(renewalPuts(e, d.ContainerID.String())))
	}
}

// Renewal works on a 100% full node (0 MiB free beyond the running desk) without stopping the old container.
func TestRenewalWorksOnFullNode(t *testing.T) {
	e, d := deskBefore(t, 0)
	// Desk uses 3072 MiB; set available memory to exactly 3072 MiB (0 MiB free).
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Resources[1].Memory.AvailableBytes = 3072 << 20
		if n.Resources[1].ContainerMemory != nil {
			n.Resources[1].ContainerMemory.FreeBytes = 0
		}
	})
	if !renewOnNodes(t, e.Service, d.ID) {
		t.Fatal("expected handled=true")
	}
	if n := len(e.Nodes.PullPuts()); n != 0 {
		t.Fatalf("created %d pre-pull containers, want 0", n)
	}
	puts := renewalPuts(e, d.ContainerID.String())
	if len(puts) != 1 {
		t.Fatalf("renewal puts = %d, want 1", len(puts))
	}
	c, _, ok := e.Nodes.Container(d.ContainerID.String())
	if !ok || c.State != nodescontrol.StateRunning || c.Generation != *d.ContainerGeneration+1 {
		t.Fatalf("container = %+v", c)
	}
}

// Failed pull (pullFailed: true or 409 node-unfit) leaves the workspace RUNNING with its token intact,
// writes notRenewed to runtimeError, notifies open pages, respects the 5m cooldown, and retries after.
func TestPullFailedLeavesOldContainerAndRetriesAfterCooldown(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(e *lt.Env)
		mends  func(n *lt.NodesControl)
		why    string
	}{
		"pullFailed from registry": {
			func(e *lt.Env) { e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" }) },
			func(n *lt.NodesControl) { n.PullFails = "" },
			"manifest unknown",
		},
		"409 node-unfit (older agent)": {
			func(e *lt.Env) { e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Unfit[lt.NodeNas] = true }) },
			func(n *lt.NodesControl) { clear(n.Unfit) },
			"node-unfit",
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			pages, live := feedtest.Listen(t)
			e.Service.Feed = pages
			d := desk(t, e)
			e.Service.Settings.ImageVersion = newImage
			pass := clock(e)
			live.Forget()
			ids, err := e.Service.LiveAgentIDs(ctx, d.ID)
			if err != nil || len(ids) != 1 {
				t.Fatalf("live agents: %v %v", ids, err)
			}

			c.breaks(e)
			if !renewOnNodes(t, e.Service, d.ID) {
				t.Fatal("expected handled=true")
			}
			got := row(t, e, d.ID)
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || str(got.CommissionedTokenID) != str(d.CommissionedTokenID) {
				t.Fatalf("workspace disrupted: status=%s token=%q", got.RuntimeStatus, str(got.CommissionedTokenID))
			}
			if !strings.HasPrefix(str(got.RuntimeError), "not renewed yet") || !strings.Contains(str(got.RuntimeError), c.why) {
				t.Fatalf("runtimeError = %q, want not renewed yet with %q", str(got.RuntimeError), c.why)
			}
			live.Hears(ids[0])

			// Cooldown: calling again before 5m does not send another PUT.
			tried := len(renewalPuts(e, d.ContainerID.String()))
			pass(4 * time.Minute)
			renewOnNodes(t, e.Service, d.ID)
			if len(renewalPuts(e, d.ContainerID.String())) != tried {
				t.Fatalf("retried before 5m cooldown: %d != %d", len(renewalPuts(e, d.ContainerID.String())), tried)
			}

			// After 5m cooldown and issue fixed, retry succeeds with a fresh login.
			e.Nodes.Snapshot(c.mends)
			pass(2 * time.Minute)
			renewOnNodes(t, e.Service, d.ID)
			if len(renewalPuts(e, d.ContainerID.String())) != tried+1 {
				t.Fatalf("did not retry after 5m cooldown: got %d puts, want %d", len(renewalPuts(e, d.ContainerID.String())), tried+1)
			}
			// Once the new daemon connects with newImage, notRenewed clears.
			e.Daemons.Connect(lifecycle.DaemonInfo{RowID: d.ID, ConnectedAt: time.Now(), Version: newImage})
			e.Service.DaemonConnected(d.ID, newImage)
			e.Service.Wait()
			e.Service.ReconcileContainers(ctx)
			if got := row(t, e, d.ID); got.RuntimeError != nil {
				t.Fatalf("runtimeError did not clear after renewal succeeded: %q", *got.RuntimeError)
			}
		})
	}
}

// ReconcileContainers handles asynchronous pullFailed: true on both running and restarting states,
// without resetting the 5-minute retry cooldown on repeated reconciliation ticks.
func TestReconcileHandlesAsyncPullFailedWithoutStarvingCooldown(t *testing.T) {
	for _, state := range []string{nodescontrol.StateRunning, nodescontrol.StateRestarting} {
		t.Run(state, func(t *testing.T) {
			e, d := deskBefore(t, 0)
			pass := clock(e)
			renewOnNodes(t, e.Service, d.ID)
			tried := len(renewalPuts(e, d.ContainerID.String()))

			// Simulate node agent reporting pullFailed asynchronously after PUT.
			why := "pull access denied"
			e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) {
				c.State, c.PullFailed, c.Problem = state, true, &why
			})
			e.Service.ReconcileContainers(ctx)
			got := row(t, e, d.ID)
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || !strings.Contains(str(got.RuntimeError), why) {
				t.Fatalf("after pullFailed: status=%s err=%q", got.RuntimeStatus, str(got.RuntimeError))
			}

			// Repeated reconciliation ticks over 4m must not push the cooldown forward.
			for range 4 {
				pass(time.Minute)
				e.Service.ReconcileContainers(ctx)
				renewOnNodes(t, e.Service, d.ID)
				if len(renewalPuts(e, d.ContainerID.String())) != tried {
					t.Fatal("retried before 5m cooldown")
				}
			}

			// At 5m+1s, retry fires.
			pass(time.Minute + time.Second)
			renewOnNodes(t, e.Service, d.ID)
			if len(renewalPuts(e, d.ContainerID.String())) != tried+1 {
				t.Fatalf("did not retry after 5m: puts=%d want=%d", len(renewalPuts(e, d.ContainerID.String())), tried+1)
			}
		})
	}
}

// When the old container exits after pullFailed (state=failed, pullFailed=false, problem set),
// reconciliation transitions the workspace to FAILED with problem.
func TestPullFailedThenOldContainerExitsTransitionsToFailed(t *testing.T) {
	e, d := deskBefore(t, 0)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	renewOnNodes(t, e.Service, d.ID)
	if got := row(t, e, d.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatalf("expected RUNNING while old container lives, got %s", got.RuntimeStatus)
	}
	why := "the image could not be pulled: manifest unknown"
	e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) {
		c.State, c.PullFailed, c.Problem = nodescontrol.StateFailed, false, &why
	})
	e.Service.ReconcileContainers(ctx)
	got := row(t, e, d.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || str(got.RuntimeError) != why {
		t.Fatalf("after old container exited: status=%s err=%q", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// Desk stuck on pullFailed for 3+ hours opens a RENEWAL desk trouble issue and auto-closes it when renewal succeeds.
func TestPullFailedOpensAndClosesRenewalDeskTrouble(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	filed := &issues{}
	d, _, look := told(t, e, filed)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	renewOnNodes(t, e.Service, d.ID)
	for range 4 {
		look(time.Hour)
	}
	if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
		t.Fatalf("expected 1 open RENEWAL trouble, got %+v", filed.filed)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "" })
	renewOnNodes(t, e.Service, d.ID)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: d.ID, ConnectedAt: time.Now(), Version: newImage})
	e.Service.DaemonConnected(d.ID, newImage)
	e.Service.Wait()
	e.Service.ReconcileContainers(ctx)
	look(time.Second)
	look(time.Second)
	if len(filed.filed) != 1 || filed.filed[0].resolved == "" {
		t.Fatalf("expected RENEWAL trouble to auto-close, got %+v", filed.filed)
	}
}

// A container that exits while its row says not renewed leaves no such text.
func TestTheNoteGoesWithTheContainer(t *testing.T) {
	e, d := deskBefore(t, 0)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	renewOnNodes(t, e.Service, d.ID)
	if row(t, e, d.ID).RuntimeError == nil {
		t.Fatal("expected notRenewed note")
	}
	code := 1
	e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) {
		c.State, c.PullFailed, c.ExitCode = nodescontrol.StateExited, false, &code
	})
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, d.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
		t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// A requested recreate stays set when pullFailed happens (so it retries after cooldown) and clears when the new daemon connects.
func TestRecreateRequestPreservedOnPullFailureAndClearedOnConnect(t *testing.T) {
	e, d := deskBefore(t, 0)
	pass := clock(e)
	asked := time.Now().UTC()
	if _, err := e.Service.DB.Exec(ctx, "update workspace set recreate_requested_at = $1, recreate_requested_by = 'desk' where id = $2", asked, d.ID); err != nil {
		t.Fatal(err)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	renewOnNodes(t, e.Service, d.ID)
	if got := row(t, e, d.ID); got.RecreateRequestedAt == nil {
		t.Fatal("RecreateRequestedAt was cleared despite pullFailed")
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "" })
	pass(5*time.Minute + time.Second)
	renewOnNodes(t, e.Service, d.ID)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: d.ID, ConnectedAt: time.Now(), Version: newImage})
	e.Service.DaemonConnected(d.ID, newImage)
	e.Service.Wait()
	if got := row(t, e, d.ID); got.RecreateRequestedAt != nil {
		t.Fatalf("RecreateRequestedAt did not clear after new daemon connected: %v", got.RecreateRequestedAt)
	}
}

// Lease-based workspaces return handled=false so the caller uses Stop + restartOnNewDaemon.
func TestNonNodesWorkspaceReturnsNotHandled(t *testing.T) {
	e := lt.New(t, "")
	w, _ := started(t, e)
	if renewOnNodes(t, e.Service, w.ID) {
		t.Fatal("expected handled=false for lease-based workspace")
	}
}
