package lifecycle_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const gib = int64(1) << 30

func mibs(n int64) *int64 {
	b := n << 20
	return &b
}

func ref(s string) *string { return &s }

// targets renders the capacity's rows: name/home held+grantable free detail.
func targets(c lifecycle.Capacity) string {
	var out []string
	for _, t := range c.Targets {
		free := "-"
		if t.FreeMb != nil {
			free = fmt.Sprint(*t.FreeMb)
		}
		out = append(out, fmt.Sprintf("%s/%s %d+%d %s %s", t.Name, t.Home, t.Held, t.Grantable, free, t.Detail))
	}
	return strings.Join(out, "\n")
}

// Without placement nodes the capacity is qits-system's as it answered it, its own sums included.
func TestCapacityWithoutPlacementNodesIsQitsSystems(t *testing.T) {
	e := onNodes(t)
	e.System.Capacity = leases.Capacity{Held: 4, Queued: 2, Grantable: 1, Targets: []leases.TargetCapacity{
		{Name: lt.NodeLab, Held: 3, Grantable: 1}, {Name: "full", Held: 0, Grantable: 0, Detail: " target full has no free WORKSPACE slot "}}}
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Held != 4 || c.Grantable != 1 || c.Queued != 2 || c.MemoryMb != 6144 {
		t.Fatalf("%+v", c)
	}
	if got := targets(c); got != "lab/lease 3+1 - \nfull/lease 0+0 - target full has no free WORKSPACE slot" {
		t.Fatal(got)
	}
	// qits-system away and no node to count instead: unknown.
	e.System.RefuseCapacity = true
	_, err = e.Service.Capacity(ctx)
	if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusServiceUnavailable || r.Code != "CAPACITY_UNKNOWN" ||
		!strings.Contains(r.Message, "qits-system could not be asked") {
		t.Fatal(err)
	}
}

// A placement node counts as its free memory, by nodes-control's rule, in place of its lease target;
// the other targets stay qits-system's.
func TestCapacityCountsAPlacementNodeInsteadOfItsTarget(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	e.System.Capacity = leases.Capacity{Held: 4, Queued: 1, Grantable: 3, Targets: []leases.TargetCapacity{
		{Name: lt.NodeLab, Held: 1, Grantable: 2}, {Name: lt.NodeNas, Held: 3, Grantable: 1}}}
	// nas has 16 GiB available. This service's workspace there may take 5120 MiB more, another
	// consumer's container its node has not taken over 2048, a preparation container 512; a stopped
	// container and one wanted stopped that was never made take none. 16384-5120-2048-512 = 8704.
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning, MemoryUsedBytes: mibs(1024)})
	e.Nodes.Add(nodescontrol.Container{ID: "c2", Consumer: "someone", Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 2048, Wanted: "running", State: nodescontrol.StateWaiting})
	e.Nodes.Add(nodescontrol.Container{ID: "c3", Consumer: lifecycle.Consumer, Reference: ref("ws-2 preparation"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 512, Wanted: "running", State: nodescontrol.StateStarting})
	e.Nodes.Add(nodescontrol.Container{ID: "c4", Consumer: lifecycle.Consumer, Reference: ref("ws-3"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "stopped", State: nodescontrol.StateStopped})
	e.Nodes.Add(nodescontrol.Container{ID: "c5", Consumer: "someone", Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "stopped", State: nodescontrol.StateWaiting})
	// Over its limit: it takes nothing more, and never less than nothing.
	e.Nodes.Add(nodescontrol.Container{ID: "c6", Consumer: "someone", Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 16, Wanted: "running", State: nodescontrol.StateRunning, MemoryUsedBytes: mibs(64)})
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(c); got != "lab/lease 1+2 - not used for new workspaces while placement nodes are listed\nnas/node 4+1 8704 " {
		t.Fatal(got)
	}
	// While nodes are listed a new workspace goes only to a node: the lease target's room is no part of the sum.
	if c.Held != 5 || c.Grantable != 1 || c.Queued != 1 {
		t.Fatalf("%+v", c)
	}

	// Full: the node says why, and grants none.
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = 12 * gib })
	c, err = e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(c); got != "lab/lease 1+2 - not used for new workspaces while placement nodes are listed\nnas/node 4+0 4608 node nas has 4608 MiB free, and a workspace takes 6144 MiB" || c.Grantable != 0 {
		t.Fatal(got, c.Grantable)
	}

	// qits-system away: its targets count none, and a row says why; the node still counts.
	e.System.RefuseCapacity = true
	c, err = e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Held != 1 || c.Grantable != 0 || !strings.HasPrefix(targets(c), "qits-system/lease 0+0 - qits-system's WORKSPACE capacity could not be read: ") {
		t.Fatalf("%+v\n%s", c, targets(c))
	}
}

// A listed node's row is held by every workspace of this service running there: its node containers
// and the leases of the target it replaces (qits-system's held, else this service's own live lease rows).
func TestCapacityHeldOfAListedNodeCountsItsLeaseWorkspaces(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas}}
	e.System.Capacity = leases.Capacity{Held: 2, Grantable: 1, Targets: []leases.TargetCapacity{{Name: lt.NodeNas, Held: 2, Grantable: 1}}}
	leaseOn(t, e, lt.NodeNasID)
	leaseOn(t, e, lt.NodeNasID)
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning})
	row := func() (lifecycle.Capacity, lifecycle.TargetCapacity) {
		t.Helper()
		c, err := e.Service.Capacity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c, c.Targets[len(c.Targets)-1]
	}
	if c, r := row(); r.Name != lt.NodeNas || r.Held != 3 || c.Held != 3 {
		t.Fatalf("%+v %s", c, targets(c))
	}
	// qits-system away: this service's own two live lease rows stand in for its held.
	e.System.RefuseCapacity = true
	if c, r := row(); r.Name != lt.NodeNas || r.Held != 3 || c.Held != 3 {
		t.Fatalf("%+v %s", c, targets(c))
	}
}

// With * every node with Docker is a placement node, and every node's target leaves qits-system's part.
// A node away, without memory or unknown grants none and says why; a node that holds a workspace of
// this service and is no placement node any more counts it as held.
func TestCapacityOfEveryNode(t *testing.T) {
	e := onNodes(t, "*")
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Nodes = append(n.Nodes, nodescontrol.Node{ID: "00000000-0000-4000-8000-0000000000aa", Target: "pi"})
		n.Resources[0].State = "out-of-date"
	})
	e.System.Capacity = leases.Capacity{Held: 2, Grantable: 2, Targets: []leases.TargetCapacity{
		{Name: lt.NodeLab, Held: 1, Grantable: 1}, {Name: "pi", Held: 0, Grantable: 0, Detail: "target pi has no Docker"},
		{Name: "old", Held: 1, Grantable: 1}}}
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(c); got != "old/lease 1+1 - not used for new workspaces while placement nodes are listed\nlab/node 1+0 - node lab is away: its resources are out-of-date\nnas/node 0+2 16384 " {
		t.Fatal(got)
	}
	if c.Held != 2 || c.Grantable != 2 {
		t.Fatalf("%+v", c)
	}

	// Listed by name: a node nodes-control forgot, one without Docker, one without memory, and a
	// workspace left on a node that is no placement node now.
	e.PlaceOn(t, lt.NodeLab, "pi")
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Nodes = n.Nodes[1:]
		n.Resources = n.Resources[1:]
	})
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "running", State: nodescontrol.StatePulling})
	c, err = e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := "old/lease 1+1 - not used for new workspaces while placement nodes are listed\nlab/node 1+0 - nodes-control has no node lab\npi/node 0+0 - node pi has no Docker that answers\n" +
		"nas/node 1+0 - node nas is no placement node: new workspaces go elsewhere"
	if got := targets(c); got != want {
		t.Fatal(got)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Nodes[1].Capabilities.Docker = true
	})
	c, err = e.Service.Capacity(ctx)
	if err != nil || !strings.Contains(targets(c), "pi/node 0+0 - node pi has not told its memory") {
		t.Fatal(targets(c), err)
	}
	if c.Held != 3 || c.Grantable != 0 {
		t.Fatalf("%+v", c)
	}
}

// nodes-control away while nodes are listed: unknown, since new workspaces go to the nodes.
func TestCapacityWithoutNodesControlIsUnknown(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	e.Service.Containers = &nodescontrol.Client{BaseURL: lt.DownURL(t), HTTP: http.DefaultClient}
	_, err := e.Service.Capacity(ctx)
	if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusServiceUnavailable || r.Code != "CAPACITY_UNKNOWN" ||
		!strings.Contains(r.Message, "nodes-control could not be asked") {
		t.Fatal(err)
	}
}

// leaseOn makes a row a live workspace lease of qits-system on the target with id.
func leaseOn(t *testing.T, e *lt.Env, targetID string) {
	t.Helper()
	w := slot(t, e)
	lease, target := uuid.New(), uuid.MustParse(targetID)
	if _, err := q(e).UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: apigen.WorkspaceStatusActive.String(),
		RuntimeStatus: apigen.WorkspaceRuntimeStatusRunning.String(), LeaseID: &lease, TargetID: &target, Home: ref("lease")}); err != nil {
		t.Fatal(err)
	}
}

// A placement node that is also a qits-system target is split statically, as the runner sizes its
// slots: its memoryMax less the release budget, the node reserve, each workspace lease there at its
// limit and each container of nodes-control there at its memoryMb is the partition, and a workspace
// gets the smaller of the partition and the measured free memory. ws-proof's figures: memoryMax 42 GiB,
// a 20000 MiB budget and a 2 GiB reserve leave 20960 MiB: three workspaces of 6144.
func TestCapacityPartitionsANodeThatIsATarget(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	available := func(bytes int64) {
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = bytes })
	}
	nasRow := func() lifecycle.TargetCapacity {
		t.Helper()
		c, err := e.Service.Capacity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r := c.Targets[len(c.Targets)-1]
		if r.Name != lt.NodeNas {
			t.Fatal(targets(c))
		}
		return r
	}
	mb := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 20000, NodeReserveBytes: 2 * gib, MemoryMaxBytes: 42 * gib}}
	available(60 * gib)
	if r := nasRow(); r.Grantable != 3 || mb(r.PartitionMb) != 20960 || mb(r.ReleaseReserveMb) != 22048 || mb(r.FreeMb) != 61440 ||
		!strings.Contains(r.Detail, "its partition is 20960 MiB: memoryMax 43008 MiB less the release budget of 20000 MiB") {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	// Releases running use memory: 22.7 GB measured free is still three (the partition is the smaller).
	available(22_700_000_000)
	if r := nasRow(); r.Grantable != 3 || mb(r.FreeMb) != 21648 {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	// The measured free memory smaller than the partition: it decides.
	available(15 * gib)
	if r := nasRow(); r.Grantable != 2 {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	// A container of nodes-control there counts at its whole memoryMb in the partition, at its rest in the free.
	available(60 * gib)
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
		MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning, MemoryUsedBytes: mibs(1024)})
	if r := nasRow(); r.Grantable != 2 || mb(r.PartitionMb) != 14816 || r.Held != 1 {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	e.Nodes.Forget("c1")
	// Three workspace leases still running there take 18432: no room, and the row says why.
	for range 3 {
		leaseOn(t, e, lt.NodeNasID)
	}
	if r := nasRow(); r.Grantable != 0 || mb(r.PartitionMb) != 2528 ||
		!strings.HasPrefix(r.Detail, "node nas has room for 2528 MiB, and a workspace takes 6144 MiB; its partition is 2528 MiB") ||
		!strings.Contains(r.Detail, "3 workspace lease(s) at 6144 MiB each") {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	// qits-system tells no memoryMax: the whole budget, reserve and leases' limits off the measured free.
	e.Reserves.List[0].MemoryMaxBytes = 0
	if r := nasRow(); r.Grantable != 3 || r.PartitionMb != nil || mb(r.ReleaseReserveMb) != 22048 ||
		!strings.Contains(r.Detail, "qits-system tells no memoryMax") {
		t.Fatalf("%+v %s", r, r.Detail)
	}
	// qits-system cannot tell the reserves: no room is counted, and the row says why.
	e.Reserves.Err = fmt.Errorf("qits-system answered 503 when asked for its targets")
	if r := nasRow(); r.Grantable != 0 || r.ReleaseReserveMb != nil || r.PartitionMb != nil ||
		!strings.Contains(r.Detail, "qits-system could not tell the release budget of node nas") {
		t.Fatalf("%+v %s", r, r.Detail)
	}
}

// An ending container counts while it may still run: one of this service with an exit code has ended
// and takes nothing; one without, and another consumer's with one, take their memory (qits-5406).
func TestCapacityCountsAnEndingContainerWhileItMayRun(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 16000, NodeReserveBytes: 2 * gib,
		MemoryMaxBytes: (16000 + 2048 + 2*6144) << 20}}
	code := 0
	add := func(id, consumer string, memoryMb int, exit *int) {
		e.Nodes.Add(nodescontrol.Container{ID: id, Consumer: consumer, Reference: ref(id), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
			MemoryMb: memoryMb, Wanted: "ended", State: nodescontrol.StateEnding, ExitCode: exit})
	}
	node := func(partitionMb int64, held, grantable int) {
		t.Helper()
		c, err := e.Service.Capacity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r := c.Targets[len(c.Targets)-1]
		if r.Name != lt.NodeNas || r.PartitionMb == nil || *r.PartitionMb != partitionMb || r.Held != held || r.Grantable != grantable {
			t.Fatal(targets(c))
		}
	}
	add("c1", lifecycle.Consumer, 6144, &code)
	node(12288, 0, 2)
	add("c2", lifecycle.Consumer, 6144, nil)
	node(6144, 1, 1)
	add("c3", "someone", 2048, &code)
	node(4096, 1, 0)
}

// A start passes over a listed node whose room, less what it keeps for qits-system, is too small,
// before asking nodes-control for anything there; with no node left it is refused no-space.
func TestAStartPassesOverANodeThatKeepsItsMemoryForReleases(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	// nas: 16 GiB available, 12000 MiB of release budget: 4384 MiB left. lab: 8 GiB, no target.
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 12000}}
	w := startedOnNodes(t, e)
	if str(w.Node) != lt.NodeLab {
		t.Fatalf("placed on %s", str(w.Node))
	}
	for _, p := range append(e.Nodes.PreparePuts(), e.Nodes.WorkspacePuts()...) {
		if p.Request.Node == lt.NodeNas {
			t.Fatalf("nas was asked: %+v", p.Request.Reference)
		}
	}

	// Both keep too much: refused before any request.
	e2 := onNodes(t, lt.NodeNas, lt.NodeLab)
	e2.Reserves.Err = fmt.Errorf("qits-system answered 503 when asked for its targets")
	w2 := slot(t, e2)
	_, err := e2.Service.Start(ctx, w2.ID)
	r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	if !strings.Contains(r.Message, "qits-system could not tell the release budget") || len(e2.Nodes.PreparePuts())+len(e2.Nodes.WorkspacePuts()) != 0 {
		t.Fatalf("%v, puts %d", r, len(e2.Nodes.PreparePuts())+len(e2.Nodes.WorkspacePuts()))
	}
	// By the partition: ws-proof's figures with three leases leave 2528 MiB on nas, so lab takes it.
	e4 := onNodes(t, lt.NodeNas, lt.NodeLab)
	e4.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 20000, NodeReserveBytes: 2 * gib, MemoryMaxBytes: 42 * gib}}
	for range 3 {
		leaseOn(t, e4, lt.NodeNasID)
	}
	if w := startedOnNodes(t, e4); str(w.Node) != lt.NodeLab {
		t.Fatalf("placed on %s", str(w.Node))
	}
	e3 := onNodes(t, lt.NodeNas)
	e3.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 12000}}
	_, err = e3.Service.Start(ctx, slot(t, e3).ID)
	r = refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	if !strings.Contains(r.Message, "the most that a fitting node has free is 4384 MiB") || !strings.Contains(r.Message, "12000 MiB") {
		t.Fatal(r.Message)
	}
}
