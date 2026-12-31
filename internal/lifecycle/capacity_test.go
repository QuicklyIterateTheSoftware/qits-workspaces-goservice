package lifecycle_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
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

// Without placement nodes, no new workspace can be granted; an unlisted node holding a container still shows as held.
func TestCapacityWithoutPlacementNodes(t *testing.T) {
	e := onNodes(t)
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Held != 0 || c.Grantable != 0 || c.Queued != 0 || c.MemoryMb != 6144 || len(c.Targets) != 0 {
		t.Fatalf("%+v", c)
	}
	e.Nodes.Add(nodescontrol.Container{ID: "c1", Consumer: lifecycle.Consumer, Reference: ref("ws-1"), Node: nodescontrol.NodeRef{Target: lt.NodeLab},
		MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning})
	c, err = e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.Held != 1 || c.Grantable != 0 || c.Queued != 0 || targets(c) != "lab/node 1+0 - node lab is no placement node: new workspaces go elsewhere" {
		t.Fatalf("%+v\n%s", c, targets(c))
	}
}

// A placement node counts as its free memory, by nodes-control's rule.
func TestCapacityCountsAPlacementNode(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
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
	if got := targets(c); got != "nas/node 1+1 8704 " {
		t.Fatal(got)
	}
	if c.Held != 1 || c.Grantable != 1 || c.Queued != 0 || c.Targets[0].PartitionMb != nil || c.Targets[0].ReleaseReserveMb != nil {
		t.Fatalf("%+v", c)
	}

	// Full: the node says why, and grants none.
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Resources[1].Memory.AvailableBytes = 12 * gib })
	c, err = e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(c); got != "nas/node 1+0 4608 node nas has 4608 MiB free, and a workspace takes 6144 MiB" || c.Grantable != 0 {
		t.Fatal(got, c.Grantable)
	}
}

// With * every node with Docker is a placement node. A node away, without memory or unknown grants
// none and says why; a node that holds a workspace of this service and is no placement node any more
// counts it as held.
func TestCapacityOfEveryNode(t *testing.T) {
	e := onNodes(t, "*")
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Nodes = append(n.Nodes, nodescontrol.Node{ID: "00000000-0000-4000-8000-0000000000aa", Target: "pi"})
		n.Resources[0].State = "out-of-date"
	})
	c, err := e.Service.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := targets(c); got != "lab/node 0+0 - node lab is away: its resources are out-of-date\nnas/node 0+2 16384 " {
		t.Fatal(got)
	}
	if c.Held != 0 || c.Grantable != 2 || c.Queued != 0 {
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
	want := "lab/node 0+0 - nodes-control has no node lab\npi/node 0+0 - node pi has no Docker that answers\n" +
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
	if c.Held != 1 || c.Grantable != 0 {
		t.Fatalf("%+v", c)
	}
}

// nodes-control away: unknown.
func TestCapacityWithoutNodesControlIsUnknown(t *testing.T) {
	e := onNodes(t, lt.NodeLab)
	e.Service.Containers = &nodescontrol.Client{BaseURL: lt.DownURL(t), HTTP: http.DefaultClient}
	_, err := e.Service.Capacity(ctx)
	if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusServiceUnavailable || r.Code != "CAPACITY_UNKNOWN" ||
		!strings.Contains(r.Message, "nodes-control could not be asked") {
		t.Fatal(err)
	}
}

// An ending container counts while it may still run: one of this service with an exit code has ended
// and takes nothing; one without, and another consumer's with one, take their memory (qits-5406).
func TestCapacityCountsAnEndingContainerWhileItMayRun(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	split(e, 2*6144)
	code := 0
	add := func(id, consumer string, memoryMb int, exit *int) {
		e.Nodes.Add(nodescontrol.Container{ID: id, Consumer: consumer, Reference: ref(id), Node: nodescontrol.NodeRef{Target: lt.NodeNas},
			MemoryMb: memoryMb, Wanted: "ended", State: nodescontrol.StateEnding, ExitCode: exit})
	}
	node := func(freeMb int64, held, grantable int) {
		t.Helper()
		c, err := e.Service.Capacity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r := c.Targets[len(c.Targets)-1]
		if r.Name != lt.NodeNas || r.FreeMb == nil || *r.FreeMb != freeMb || r.Held != held || r.Grantable != grantable {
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

// A start passes over a listed node whose free memory is too small, before asking nodes-control
// for anything there; with no node left it is refused no-space.
func TestAStartPassesOverANodeWithoutEnoughFreeMemory(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	// nas: 4384 MiB available; lab: 8 GiB available.
	split(e, 4384)
	w := startedOnNodes(t, e)
	if str(w.Node) != lt.NodeLab {
		t.Fatalf("placed on %s", str(w.Node))
	}
	for _, p := range append(e.Nodes.PreparePuts(), e.Nodes.WorkspacePuts()...) {
		if p.Request.Node == lt.NodeNas {
			t.Fatalf("nas was asked: %+v", p.Request.Reference)
		}
	}

	e2 := onNodes(t, lt.NodeNas)
	split(e2, 4384)
	_, err := e2.Service.Start(ctx, slot(t, e2).ID)
	r := refusal(t, err, http.StatusConflict, lifecycle.CodeNoSpace)
	if !strings.Contains(r.Message, "the most that a fitting node has free is 4384 MiB") || len(e2.Nodes.PreparePuts())+len(e2.Nodes.WorkspacePuts()) != 0 {
		t.Fatalf("%v, puts %d", r, len(e2.Nodes.PreparePuts())+len(e2.Nodes.WorkspacePuts()))
	}
}
