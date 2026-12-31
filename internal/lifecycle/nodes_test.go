package lifecycle_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

func status(t *testing.T, e *lt.Env, id int64) string { return row(t, e, id).RuntimeStatus }

// onNodes is an Env with the fake nodes-control and the placement nodes given.
func onNodes(t *testing.T, nodes ...string) *lt.Env {
	t.Helper()
	e := lt.New(t, "")
	e.WithNodes(t)
	if len(nodes) > 0 {
		e.PlaceOn(t, nodes...)
	}
	return e
}

// startedOnNodes starts a slot through nodes-control until its daemon provisioned it: RUNNING.
func startedOnNodes(t *testing.T, e *lt.Env) store.Workspace {
	t.Helper()
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, w.ID)
}

func mount(t *testing.T, ms []nodescontrol.Mount, path string) nodescontrol.Mount {
	t.Helper()
	for _, m := range ms {
		if m.Path == path {
			return m
		}
	}
	t.Fatalf("no mount at %s in %+v", path, ms)
	return nodescontrol.Mount{}
}

// With no placement nodes, a start takes a lease as it always did, even with nodes-control there.
func TestNoPlacementNodesKeepTheLease(t *testing.T) {
	e := onNodes(t)
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if e.System.Last().ID == "" {
		t.Fatal("no lease was asked for")
	}
	if len(e.Nodes.WorkspacePuts()) != 0 || len(e.Nodes.PreparePuts()) != 0 {
		t.Fatal("nodes-control was asked for a container")
	}
	got := row(t, e, w.ID)
	if got.LeaseID == nil || str(got.Home) != "lease" || got.ContainerID != nil {
		t.Fatalf("row: home %s lease %v container %v", str(got.Home), got.LeaseID, got.ContainerID)
	}
	if e.Service.PlacesOnNodes(ctx) {
		t.Fatal("places on nodes without placement nodes")
	}
}

// With placement nodes listed, an ad-hoc workspace still gets the lease kept here: it asks
// nodes-control and qits-system for nothing, and takes no part in the capacity.
func TestAnAdhocWorkspaceIsNeverPlacedOnANode(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	before, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := runningHere(t, e)
	e.Service.ReconcileContainers(ctx)
	e.Service.ReconcileLeases(ctx)
	after, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if before.Held != after.Held || before.Grantable != after.Grantable || targets(before) != targets(after) {
		t.Fatalf("the capacity moved from\n%s\nto\n%s", targets(before), targets(after))
	}
	got := isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if got.LeaseID == nil || got.ContainerID != nil || got.Node != nil {
		t.Fatalf("row: lease %v container %v node %s", got.LeaseID, got.ContainerID, str(got.Node))
	}
	if err := e.Service.StopAdhoc(ctx, w.ID, "test"); err != nil {
		t.Fatal(err)
	}
	if len(e.Nodes.WorkspacePuts()) != 0 || len(e.Nodes.PreparePuts()) != 0 || e.System.Last().ID != "" {
		t.Fatal("nodes-control or qits-system was asked for an ad-hoc workspace")
	}
}

// A start on a listed node: the shared volumes are made ready, then the container is requested pinned
// to the node with the lease spec's inputs, and the row is RUNNING once the daemon provisioned it.
func TestAStartOnAListedNode(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if e.System.Last().ID != "" {
		t.Fatal("a lease was asked for")
	}
	if str(w.Home) != "nodes" || str(w.Node) != lt.NodeLab || w.ContainerID == nil || w.ContainerGeneration == nil {
		t.Fatalf("row: home %s node %s container %v", str(w.Home), str(w.Node), w.ContainerID)
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 1 || puts[0].ID != w.ContainerID.String() {
		t.Fatalf("puts: %+v", puts)
	}
	r := puts[0].Request
	if r.Consumer != "qits-workspaces" || r.Project != "qits" || r.Component != "qits-workspaces" || r.Reference != "ws-"+lt.Itoa(w.ID) || r.Node != lt.NodeLab || r.User != "1000" ||
		!r.Init || r.SharedMemoryMb != 1024 || r.MemoryMb != 6144 || r.Restart == nil || r.Restart.Policy != "no" || r.Image == "" {
		t.Fatalf("request: %+v", r)
	}
	if r.Environment["CLAUDE_CONFIG_DIR"] != "/claude-home/.claude" {
		t.Fatalf("environment: %v", r.Environment)
	}
	for _, k := range []string{"QITS_TOKEN", "QITS_WORKSPACE_DAEMON_API_TOKEN"} {
		if _, ok := r.Environment[k]; ok {
			t.Fatalf("%s is in the environment", k)
		}
		if r.Secrets[k] == "" {
			t.Fatalf("%s is no secret: %v", k, slices.Collect(mapKeys(r.Secrets)))
		}
	}
	if len(r.Volumes) != 0 {
		t.Fatalf("volumes must be empty: %+v", r.Volumes)
	}
	if len(r.SharedVolumes) != 0 {
		t.Fatalf("shared volumes must be empty: %+v", r.SharedVolumes)
	}
	if d := dirMount(t, r.Directories, "/workspace"); d != (nodescontrol.Directory{Name: "work-ws-" + lt.Itoa(w.ID), Path: "/workspace"}) {
		t.Fatalf("workspace dir: %+v", d)
	}
	// Shared home, caches, mirror routes and project sessions are /srv directories, never Docker volumes.
	if d := dirMount(t, r.Directories, "/claude-home"); d != (nodescontrol.Directory{Name: "dot-claude", Path: "/claude-home"}) {
		t.Fatalf("dot-claude: %+v", d)
	}
	if d := dirMount(t, r.Directories, "/caches/m2"); d != (nodescontrol.Directory{Name: "m2", Path: "/caches/m2", Cache: true}) {
		t.Fatalf("m2: %+v", d)
	}
	if d := dirMount(t, r.Directories, "/caches/pnpm"); d != (nodescontrol.Directory{Name: "pnpm", Path: "/caches/pnpm", Cache: true}) {
		t.Fatalf("pnpm: %+v", d)
	}
	if d := dirMount(t, r.Directories, "/run/qits-node"); d != (nodescontrol.Directory{Source: "/srv/qits/qits-mirror/node-git", Path: "/run/qits-node", ReadOnly: true, Create: true, Cache: true}) {
		t.Fatalf("node git: %+v", d)
	}
	sessionsPrefix := "/srv/qits/qits-workspaces/sessions-" + lt.ProjectID + "/"
	sessions := 0
	for _, d := range r.Directories {
		if strings.HasPrefix(d.Path, "/claude-home/") {
			sessions++
			sub := strings.TrimPrefix(d.Path, "/claude-home/")
			if d != (nodescontrol.Directory{Source: sessionsPrefix + sub, Path: "/claude-home/" + sub}) {
				t.Fatalf("session mount: %+v", d)
			}
		}
	}
	if sessions != 13 {
		t.Fatalf("%d session mounts, want 13", sessions)
	}
	prep := e.Nodes.PreparePuts()
	if len(prep) != 1 || prep[0].Request.Node != lt.NodeLab || prep[0].Request.User != "1000" || prep[0].Request.Image != r.Image ||
		prep[0].Request.Project != "qits" || prep[0].Request.Component != "qits-workspaces" || len(prep[0].Request.SharedVolumes) != 0 {
		t.Fatalf("preparation: %+v", prep)
	}
	if d := dirMount(t, prep[0].Request.Directories, "/claude-home"); d != (nodescontrol.Directory{Name: "dot-claude", Path: "/claude-home"}) {
		t.Fatalf("the preparation's dot-claude dir: %+v", d)
	}
	if d := dirMount(t, prep[0].Request.Directories, "/workspace"); d != (nodescontrol.Directory{Name: "sessions-" + lt.ProjectID, Path: "/workspace"}) {
		t.Fatalf("the preparation's session dir: %+v", d)
	}
	script := strings.Join(prep[0].Request.Command, " ")
	if !strings.Contains(script, ".claude/projects") || !strings.Contains(script, "hasCompletedOnboarding") {
		t.Fatalf("the preparation does not make the session files and first-run keys: %s", script)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Contains(n.GiveUps, prep[0].ID) {
			t.Fatalf("the preparation container was not given up: %v", n.GiveUps)
		}
	})
	dto, err := e.Service.Get(ctx, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dto.Node != lt.NodeLab || dto.Home != apigen.WorkspaceHomeNodes {
		t.Fatalf("dto: node %q home %v", dto.Node, dto.Home)
	}
	if !e.Service.PlacesOnNodes(ctx) {
		t.Fatal("does not place on nodes")
	}
}

func mapKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// A node without the memory, or one that cannot take it, passes the start on to the next listed one;
// the shared volumes there are the runner's default names when qits-system names none.
func TestTheNextNodeTakesWhatOneCannot(t *testing.T) {
	e := onNodes(t, lt.NodeLab, lt.NodeNas)
	e.Nodes.NoSpace[lt.NodeLab] = 512
	w := startedOnNodes(t, e)
	if str(w.Node) != lt.NodeNas {
		t.Fatalf("placed on %s", str(w.Node))
	}
	// lab refused the preparation already; nas took both.
	prep := e.Nodes.PreparePuts()
	if len(prep) != 2 || prep[0].Request.Node != lt.NodeLab || prep[1].Request.Node != lt.NodeNas {
		t.Fatalf("preparations: %+v", prep)
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 1 || puts[0].Request.Node != lt.NodeNas || puts[0].ID != w.ContainerID.String() {
		t.Fatalf("puts: %+v", puts)
	}
	if d := dirMount(t, puts[0].Request.Directories, "/claude-home"); d.Name != "dot-claude" {
		t.Fatalf("dot-claude dir: %+v", d)
	}

	e2 := onNodes(t, lt.NodeLab, lt.NodeNas)
	e2.Nodes.Unfit[lt.NodeLab] = true
	if w := startedOnNodes(t, e2); str(w.Node) != lt.NodeNas {
		t.Fatalf("an unfit node took it: %s", str(w.Node))
	}
}

// With * the nodes with Docker are tried, the most free memory first.
func TestAllNodesTryTheFreestFirst(t *testing.T) {
	e := onNodes(t, lifecycle.AllNodes)
	if w := startedOnNodes(t, e); str(w.Node) != lt.NodeNas {
		t.Fatalf("placed on %s, want the freer nas", str(w.Node))
	}
}

// No node with the memory: the row stays STOPPED with "no space available" and the best free MiB, the
// start is refused with CodeNoSpace, and nothing is queued or leased.
func TestNoSpaceOnAnyNode(t *testing.T) {
	e := onNodes(t, lt.NodeLab, lt.NodeNas)
	e.Nodes.NoSpace[lt.NodeLab] = 512
	e.Nodes.NoSpace[lt.NodeNas] = 1024
	w := slot(t, e)
	_, err := e.Service.Start(ctx, w.ID)
	r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	if !lifecycle.IsNoSpace(err) || !strings.HasPrefix(r.Message, "no space available") || !strings.Contains(r.Message, "1024 MiB") {
		t.Fatalf("refusal: %v", r)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || str(got.RuntimeError) != r.Message ||
		got.QueuedAt != nil || got.LeaseID != nil || got.Node != nil || got.CommissionedTokenID != nil {
		t.Fatalf("row: %s %s queued %v node %s", got.RuntimeStatus, str(got.RuntimeError), got.QueuedAt, str(got.Node))
	}
	if e.System.Last().ID != "" {
		t.Fatal("a lease was asked for")
	}
	// The next try, once a node has the memory, starts it.
	delete(e.Nodes.NoSpace, lt.NodeNas)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	if got := row(t, e, w.ID); str(got.Node) != lt.NodeNas || got.RuntimeError != nil {
		t.Fatalf("after the retry: node %s error %s", str(got.Node), str(got.RuntimeError))
	}
}

// A stopped container is started again with the same id on the same node, so /workspace comes back,
// even once the node left the list.
func TestAStoppedContainerComesBackOnItsNode(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.ContainerID == nil || *got.ContainerID != *w.ContainerID || str(got.Node) != lt.NodeLab {
		t.Fatalf("after the stop: %s %v %s", got.RuntimeStatus, got.ContainerID, str(got.Node))
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Equal(n.Stops, []string{w.ContainerID.String()}) || len(n.GiveUps) != 1 {
			t.Fatalf("stops %v give-ups %v", n.Stops, n.GiveUps)
		}
	})
	e.PlaceOn(t, lt.NodeNas)
	again := startedOnNodes2(t, e, w.ID)
	if *again.ContainerID != *w.ContainerID || str(again.Node) != lt.NodeLab {
		t.Fatalf("restarted as %v on %s", again.ContainerID, str(again.Node))
	}
	puts := e.Nodes.WorkspacePuts()
	if len(puts) != 2 || puts[1].ID != w.ContainerID.String() || puts[1].Request.Node != lt.NodeLab {
		t.Fatalf("puts: %+v", puts)
	}
}

// startedOnNodes2 starts an existing row through until RUNNING.
func startedOnNodes2(t *testing.T, e *lt.Env, id int64) store.Workspace {
	t.Helper()
	if _, err := e.Service.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	e.Service.DaemonConnected(id, daemonVersion)
	e.Service.Provisioned(id, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, id) == apigen.WorkspaceRuntimeStatusRunning.String() })
	return row(t, e, id)
}

// Giving a placement up ends the container at nodes-control and takes it off the row, which keeps its
// home; the next start gets a new container.
func TestGiveUpPlacement(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.GiveUpPlacement(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.ContainerID != nil || got.Node != nil || got.ContainerGeneration != nil || str(got.Home) != "nodes" ||
		got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil {
		t.Fatalf("row: %+v", got)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Contains(n.GiveUps, w.ContainerID.String()) {
			t.Fatalf("give-ups %v", n.GiveUps)
		}
	})
	// Its node removed it: until then the container, ending, keeps its memory.
	e.Nodes.Forget(w.ContainerID.String())
	again := startedOnNodes2(t, e, w.ID)
	if again.ContainerID == nil || *again.ContainerID == *w.ContainerID {
		t.Fatalf("the next start took %v", again.ContainerID)
	}
}

// delete-container on a nodes row gives the placement up; discard does too, and purges nothing.
func TestDeleteAndDiscardGiveThePlacementUp(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	if err := e.Service.Delete(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.ContainerID != nil || got.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("after delete-container: %+v", got)
	}
	// Its node removed it: until then the container, ending, keeps its memory.
	e.Nodes.Forget(w.ContainerID.String())
	v := startedOnNodes(t, e)
	if err := e.Service.Discard(ctx, v.ID, ""); err != nil {
		t.Fatal(err)
	}
	eventually(t, "given up", func() bool {
		var ok bool
		e.Nodes.Snapshot(func(n *lt.NodesControl) { ok = slices.Contains(n.GiveUps, v.ContainerID.String()) })
		return ok
	})
	e.System.Snapshot(func(s *lt.System) {
		if len(s.Purged) != 0 {
			t.Fatalf("purged %v", s.Purged)
		}
	})
}

// Emptying the list sends new workspaces back to leases; a row placed on a node stays there.
func TestEmptyingTheListSendsNewWorkspacesToLeases(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	placed := startedOnNodes(t, e)
	e.PlaceOn(t)
	if e.Service.PlacesOnNodes(ctx) {
		t.Fatal("still places on nodes")
	}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, w.ID); got.LeaseID == nil || got.ContainerID != nil {
		t.Fatalf("a new workspace: lease %v container %v", got.LeaseID, got.ContainerID)
	}
	if err := e.Service.Stop(ctx, placed.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	again := startedOnNodes2(t, e, placed.ID)
	if again.LeaseID != nil || *again.ContainerID != *placed.ContainerID {
		t.Fatalf("the placed row moved: lease %v container %v", again.LeaseID, again.ContainerID)
	}
}

// The list takes only nodes nodes-control has, each once, or * alone.
func TestSetPlacementNodesValidates(t *testing.T) {
	e := onNodes(t)
	for _, bad := range [][]string{{"moon"}, {lt.NodeLab, lt.NodeLab}, {lifecycle.AllNodes, lt.NodeLab}} {
		_, err := e.Service.SetPlacementNodes(ctx, bad, "alice")
		refusal(t, err, http.StatusBadRequest, "INVALID_PLACEMENT_NODES")
	}
	list, err := e.Service.SetPlacementNodes(ctx, []string{lt.NodeNas, lt.NodeLab}, "alice")
	if err != nil || len(list) != 2 || list[0].Name != lt.NodeNas || list[1].Position != 2 || str(list[0].AddedBy) != "alice" {
		t.Fatalf("list: %+v %v", list, err)
	}
	first := list[1].AddedAt
	list, err = e.Service.SetPlacementNodes(ctx, []string{lt.NodeLab}, "bob")
	if err != nil || len(list) != 1 || str(list[0].AddedBy) != "alice" || !list[0].AddedAt.Equal(first) || list[0].Position != 1 {
		t.Fatalf("a node that stays keeps who added it: %+v %v", list, err)
	}
	if list, err := e.Service.SetPlacementNodes(ctx, []string{""}, "bob"); err != nil || len(list) != 0 {
		t.Fatalf("a blank name empties it: %+v %v", list, err)
	}
}

// The watch: exited is STOPPED, failed FAILED with its problem, a node away is left alone, gone is
// started once and FAILED when it is gone again soon, and a container nodes-control does not list any
// more is STOPPED without it.
func TestTheContainerWatch(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	id := w.ContainerID.String()

	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
	e.Service.ReconcileContainers(ctx)
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || !strings.HasPrefix(str(got.RuntimeError), "node away") {
		t.Fatalf("node away: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.Starts) != 0 || len(n.Stops) != 0 || len(n.GiveUps) != 1 {
			t.Fatalf("a node away was touched: starts %v stops %v give-ups %v", n.Starts, n.Stops, n.GiveUps)
		}
	})
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateRunning })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeError != nil {
		t.Fatalf("back from away: %s", str(got.RuntimeError))
	}

	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Service.ReconcileContainers(ctx)
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if !slices.Equal(n.Starts, []string{id}) {
			t.Fatalf("gone: starts %v", n.Starts)
		}
	})
	if got := row(t, e, w.ID); got.ContainerGoneAt == nil || got.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
		t.Fatalf("gone once: %s gone at %v", got.RuntimeStatus, got.ContainerGoneAt)
	}
	e.Service.ReconcileContainers(ctx)
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
		t.Fatalf("gone again: %s", got.RuntimeStatus)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(n.Starts) != 1 {
			t.Fatalf("gone again was started: %v", n.Starts)
		}
	})

	v := startedOnNodes(t, e)
	problem := "the image could not be pulled"
	e.Nodes.Set(v.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.Problem = nodescontrol.StateFailed, &problem })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, v.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.Contains(str(got.RuntimeError), problem) {
		t.Fatalf("failed: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}

	x := startedOnNodes(t, e)
	code := 0
	e.Nodes.Set(x.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, x.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.ContainerID == nil {
		t.Fatalf("exited: %s %v", got.RuntimeStatus, got.ContainerID)
	}

	y := startedOnNodes(t, e)
	e.Nodes.Forget(y.ContainerID.String())
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, y.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.ContainerID != nil {
		t.Fatalf("not listed: %s %v", got.RuntimeStatus, got.ContainerID)
	}
}

// The OOM killer in a container on a node is told to the agents there, as on a lease.
func TestAnOutOfMemoryContainerTellsItsAgents(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	agent := e.Agent(t, uuid.New(), w.ID, "contract-00000001-9", false)
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.OutOfMemory = true })
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); got.OomKills == nil || *got.OomKills != 1 {
		t.Fatalf("oom kills: %v", got.OomKills)
	}
	e.Agents.Read(func(a *lt.Agents) {
		if said := a.Delivered[agent.String()]; len(said) != 1 || !strings.Contains(said[0], "node "+lt.NodeLab) {
			t.Fatalf("the agent was told %v", said)
		}
	})
	e.Service.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); *got.OomKills != 1 {
		t.Fatalf("the same OOM was counted twice: %d", *got.OomKills)
	}
}

// A preparation container that fails fails the start, with its last lines on the row; it is given up
// and no workspace container is requested.
func TestAFailedPreparationSurfacesItsLogs(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	e.Nodes.PrepareExit = 3
	e.Nodes.PrepareLog = []string{"starting", "mkdir: cannot create directory '/workspace/.claude': Permission denied"}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	got := row(t, e, w.ID)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || !strings.Contains(str(got.RuntimeError), "Permission denied") ||
		!strings.Contains(str(got.RuntimeError), "exit 3") {
		t.Fatalf("row: %s %s", got.RuntimeStatus, str(got.RuntimeError))
	}
	if len(e.Nodes.WorkspacePuts()) != 0 {
		t.Fatal("a workspace container was requested")
	}
	prep := e.Nodes.PreparePuts()
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		if len(prep) != 1 || !slices.Contains(n.GiveUps, prep[0].ID) {
			t.Fatalf("preparation %v give-ups %v", prep, n.GiveUps)
		}
	})
}

// An outOfMemory told once is not told again by a restarted service: the row keeps the generation it
// was told of. A newer generation that runs out of memory is told.
func TestAnOutOfMemoryIsToldOnceAcrossRestarts(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	agent := e.Agent(t, uuid.New(), w.ID, "contract-00000001-9", false)
	id := w.ContainerID.String()
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.OutOfMemory = true })
	e.Service.ReconcileContainers(ctx)
	told := func() int {
		n := 0
		e.Agents.Read(func(a *lt.Agents) { n = len(a.Delivered[agent.String()]) })
		return n
	}
	gen, _, _ := e.Nodes.Container(id)
	if got := row(t, e, w.ID); told() != 1 || got.ContainerOomGeneration == nil || *got.ContainerOomGeneration != gen.Generation {
		t.Fatalf("told %d, oom generation %v", told(), got.ContainerOomGeneration)
	}

	// A restart: a new Service over the same database and the same fakes.
	client, err := leases.New(leases.Options{URL: e.System.URL, Client: &http.Client{Timeout: 10 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	restarted := lifecycle.New(&lifecycle.Service{
		Settings: lt.Settings(), DB: e.Service.DB, Leases: client, Tokens: e.Tokens, Repositories: e.Repos,
		Registry: e.Daemons, AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus, Containers: e.Service.Containers,
	})
	bg, cancel := context.WithCancel(context.Background())
	restarted.SetBackground(bg)
	t.Cleanup(func() {
		cancel()
		restarted.Wait()
	})
	restarted.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); told() != 1 || *got.OomKills != 1 {
		t.Fatalf("the restarted service told it again: told %d, oom kills %d", told(), *got.OomKills)
	}

	// The next generation runs out of memory too.
	e.Nodes.Set(id, func(c *nodescontrol.Container) { c.Generation++ })
	restarted.ReconcileContainers(ctx)
	if got := row(t, e, w.ID); told() != 2 || *got.OomKills != 2 || *got.ContainerOomGeneration != gen.Generation+1 {
		t.Fatalf("a new generation: told %d, oom kills %d, generation %v", told(), *got.OomKills, *got.ContainerOomGeneration)
	}
}

// Two starts at once on a node with room for one workspace beside its partition (qits-5341): both
// measured the room before preparing, so only the check under the node's lock keeps the second off.
func TestTwoStartsAtOnceTakeTheLastPlaceOnce(t *testing.T) {
	for name, nodes := range map[string][]string{"next node": {lt.NodeNas, lt.NodeLab}, "no other node": {lt.NodeNas}} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, nodes...)
			// memoryMax less the 20000 MiB budget and the 2 GiB reserve leaves 7144 MiB: one of 6144.
			e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 20000, NodeReserveBytes: 2 * gib,
				MemoryMaxBytes: (20000 + 2048 + 7144) << 20}}
			// Both starts have measured, and both prepare, before either asks for its container.
			var arrived sync.WaitGroup
			arrived.Add(2)
			var once [2]sync.Once
			var turn atomic.Int32
			e.Nodes.BeforePrepare = func() {
				i := turn.Add(1)
				if i > 2 {
					return
				}
				once[i-1].Do(func() { arrived.Done() })
				arrived.Wait()
			}
			a, b := slot(t, e), slot(t, e)
			errs := make(chan error, 2)
			for _, w := range []store.Workspace{a, b} {
				go func() { _, err := e.Service.Start(ctx, w.ID); errs <- err }()
			}
			var refused int
			for range 2 {
				if err := <-errs; err != nil {
					if !lifecycle.IsNoSpace(err) {
						t.Fatal(err)
					}
					refused++
				}
			}
			onNas := 0
			for _, w := range []store.Workspace{a, b} {
				if str(row(t, e, w.ID).Node) == lt.NodeNas {
					onNas++
				}
			}
			if onNas != 1 {
				t.Fatalf("%d workspaces placed on nas", onNas)
			}
			wantRefused := 0
			if len(nodes) == 1 {
				wantRefused = 1
			}
			if refused != wantRefused {
				t.Fatalf("%d starts refused, want %d", refused, wantRefused)
			}
			nasPuts := 0
			for _, p := range e.Nodes.WorkspacePuts() {
				if p.Request.Node == lt.NodeNas {
					nasPuts++
				}
			}
			if nasPuts != 1 {
				t.Fatalf("%d containers requested on nas", nasPuts)
			}
		})
	}
}

// A start's own preparation container is given up and still listed, ending, while the workspace's
// container is requested: it has ended, so a partition of one workspace takes the start (qits-5406).
func TestAStartIsNotRefusedForItsEndedPreparation(t *testing.T) {
	for _, extra := range []int64{0, 511, 512} {
		t.Run(fmt.Sprintf("%d MiB to spare", extra), func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 16000, NodeReserveBytes: 2 * gib,
				MemoryMaxBytes: (16000 + 2048 + 6144 + extra) << 20}}
			c, err := e.Service.Capacity(ctx)
			if err != nil || c.Grantable != 1 {
				t.Fatal(targets(c), err)
			}
			w := slot(t, e)
			if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			if puts := e.Nodes.WorkspacePuts(); len(puts) != 1 || puts[0].Request.Node != lt.NodeNas {
				t.Fatalf("puts: %+v", puts)
			}
		})
	}
}

// A project workspace, the desk's, asks for its own smaller memory at every start, and a node with room
// for that alone takes it; the standing developer's and a work item's keep the full size (qits-5402).
func TestAProjectWorkspaceHasItsOwnMemory(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	// 16 GiB available less 12000 MiB for releases: 4384 MiB, room for 3072 and not for 6144.
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 12000}}
	work := slot(t, e)
	_, err := e.Service.Start(ctx, work.ID)
	if r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace); !strings.Contains(r.Message, "6144 MiB") {
		t.Fatalf("a work item's workspace: %v", r)
	}
	desk, err := e.Service.CreateProjectSlot(ctx, *work.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	memory := func(id int64) (out []int) {
		for _, p := range e.Nodes.WorkspacePuts() {
			if p.Request.Reference == fmt.Sprintf("ws-%d", id) {
				out = append(out, p.Request.MemoryMb)
			}
		}
		return out
	}
	eventually(t, "the desk's request", func() bool { return slices.Equal(memory(desk.ID), []int{3072}) })
	eventually(t, "PROVISIONING", func() bool { return status(t, e, desk.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: desk.ID, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(desk.ID, daemonVersion)
	e.Service.Provisioned(desk.ID, true, "")
	eventually(t, "RUNNING", func() bool { return status(t, e, desk.ID) == apigen.WorkspaceRuntimeStatusRunning.String() })

	// Stopped and started again, it asks for the same.
	if err := e.Service.Stop(ctx, desk.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	startedOnNodes2(t, e, desk.ID)
	if got := memory(desk.ID); !slices.Equal(got, []int{3072, 3072}) {
		t.Fatalf("the desk asked for %v MiB", got)
	}

	e.Reserves.List = nil
	standing, err := e.Service.CreateStandingSlot(ctx, *work.RepositoryID)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the standing developer's request", func() bool { return slices.Equal(memory(standing.ID), []int{6144}) })
}

// A stop of a row that is STOPPED already tells the agents who asked for it, and announces no stop: nothing stopped.
func TestAStopOfAStoppedWorkspaceIsAsked(t *testing.T) {
	leased := lt.New(t, "")
	onLease, _ := started(t, leased)
	placed := onNodes(t, lt.NodeLab)
	for name, c := range map[string]struct {
		e *lt.Env
		w store.Workspace
	}{"on a lease": {leased, onLease}, "on a node": {placed, startedOnNodes(t, placed)}} {
		t.Run(name, func(t *testing.T) {
			for range 2 {
				if err := c.e.Service.Stop(ctx, c.w.ID, "alice"); err != nil {
					t.Fatal(err)
				}
			}
			c.e.Agents.Read(func(a *lt.Agents) {
				if len(a.Stopped) != 1 || len(a.StopAsks) == 0 || a.StopAsks[0] != fmt.Sprintf("%d alice", c.w.ID) {
					t.Fatalf("stopped %v, asked %v", a.Stopped, a.StopAsks)
				}
			})
			if s := c.e.Stops(); len(s) != 1 {
				t.Fatalf("the stops: %v", s)
			}
		})
	}
}
