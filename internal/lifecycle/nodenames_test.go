package lifecycle_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// A node has another name at nodes-control, and is still the same machine (qits-5997).

func listNames(t *testing.T, e *lt.Env) (out []string) {
	t.Helper()
	list, err := e.Service.PlacementNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range list {
		out = append(out, n.Name)
	}
	return out
}

func forgetNames(t *testing.T, e *lt.Env) {
	t.Helper()
	if err := lifecycle.ForgetNodeNames(ctx, e.Service); err != nil {
		t.Fatal(err)
	}
}

func stop(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	if err := e.Service.Stop(ctx, id, "alice"); err != nil {
		t.Fatal(err)
	}
}

// ownDirectory starts the workspace and finds it on node, in the one directory that it always had.
func ownDirectory(t *testing.T, e *lt.Env, id int64, node string) {
	t.Helper()
	if _, err := e.Service.Start(ctx, id); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	last := puts[len(puts)-1]
	inDirectory(t, last, id)
	if last.Request.Node != node {
		t.Fatalf("it is requested on %s", last.Request.Node)
	}
	if n := len(e.Nodes.FillPuts()); n != 1 {
		t.Fatalf("it was filled %d times", n)
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].Node != node || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
	if w := row(t, e, id); str(w.Node) != node {
		t.Fatalf("the row says %s", str(w.Node))
	}
}

func TestARenamedNodeKeepsTheDirectoryOfItsWorkspace(t *testing.T) {
	for name, between := range map[string]func(e *lt.Env, container string){
		"at once":                 func(*lt.Env, string) {},
		"after a pass":            func(e *lt.Env, _ string) { e.Service.ReconcileContainers(ctx) },
		"without its container":   func(e *lt.Env, c string) { e.Nodes.Forget(c); e.Service.ReconcileContainers(ctx) },
		"another node took it":    func(e *lt.Env, _ string) { e.Nodes.Rename(lt.NodeNas, lt.NodeLab) },
		"another one, and a pass": func(e *lt.Env, _ string) { e.Nodes.Rename(lt.NodeNas, lt.NodeLab); e.Service.ReconcileContainers(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			w := startedOnNodes(t, e)
			stop(t, e, w.ID)
			e.Nodes.Rename(lt.NodeLab, "bench")
			between(e, w.ContainerID.String())
			ownDirectory(t, e, w.ID, "bench")
		})
	}
}

func TestThePlacementListFollowsARename(t *testing.T) {
	e := onNodes(t, lt.NodeNas, lt.NodeLab)
	e.Nodes.Rename(lt.NodeNas, "attic")
	e.Service.ReconcileContainers(ctx)
	if got := listNames(t, e); !slices.Equal(got, []string{"attic", lt.NodeLab}) {
		t.Fatalf("the list is %q", got)
	}
	// Two swap their names: each stays at its place.
	e.Nodes.Rename("attic", "x")
	e.Nodes.Rename(lt.NodeLab, "attic")
	e.Nodes.Rename("x", lt.NodeLab)
	e.Service.ReconcileContainers(ctx)
	if got := listNames(t, e); !slices.Equal(got, []string{lt.NodeLab, "attic"}) {
		t.Fatalf("after the swap the list is %q", got)
	}
	if w := startedOnNodes(t, e); str(w.Node) != lt.NodeLab {
		t.Fatalf("it is on %s", str(w.Node))
	}
}

// Rows from before node_name, whose node nodes-control has not told yet, go on by the old name.
func TestTheNameGoesOnWhileTheIdIsNotKnown(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	forgetNames(t, e)
	ownDirectory(t, e, w.ID, lt.NodeLab)
}

// The node was renamed under the version before: its watch wrote the new name on the workspace, and nothing on the directory.
func TestADirectoryWhoseNodeWasRenamedBefore(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	forgetNames(t, e)
	if _, err := e.Service.DB.Exec(ctx, "update workspace_directory set node = 'oldlab'"); err != nil {
		t.Fatal(err)
	}
	ownDirectory(t, e, w.ID, lt.NodeLab)
}

// Nobody knows the node of a directory in use, although the container is on another one: the start waits, and gets no empty /workspace.
func TestAKnownDirectoryIsNeverReplacedByAnEmptyOne(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	// The node is deleted, and another machine gets its name.
	e.Nodes.Forget(w.ContainerID.String())
	e.Service.ReconcileContainers(ctx)
	joinedAgain(e, lt.NodeLab)
	before := len(e.Nodes.WorkspacePuts())
	if _, err := e.Service.Start(ctx, w.ID); err == nil || !strings.Contains(err.Error(), "knows none of the nodes") ||
		!strings.Contains(err.Error(), "same-machine lab 'lab (before: "+lt.NodeLabID+")'") {
		t.Fatalf("the start says %v", err)
	}
	// New workspaces go on to the list's node of that name (qits-5997).
	if got := listNames(t, e); !slices.Equal(got, []string{lt.NodeLab}) {
		t.Fatalf("the list is %q", got)
	}
	if n := len(e.Nodes.WorkspacePuts()); n != before {
		t.Fatalf("%d containers were requested", n-before)
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
}

// nodes-control does not answer: nothing changes, and the start says so.
func TestASilentNodesControlChangesNoName(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	real := e.Service.Containers
	e.Service.Containers = &noNodes{Containers: real, refused: true}
	e.Service.ReconcileContainers(ctx)
	if _, err := e.Service.Start(ctx, w.ID); err == nil {
		t.Fatal("it started")
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].Node != lt.NodeLab || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
	e.Service.Containers = real
	ownDirectory(t, e, w.ID, lt.NodeLab)
}

// The node is renamed while a start runs: the container is recorded under the new name, and the directory with it.
func TestARenameDuringAStart(t *testing.T) {
	e := filled(t, lt.NodeLab)
	real := e.Service.Containers
	e.Service.Containers = &renames{Containers: real, then: func() { e.Nodes.Rename(lt.NodeLab, "bench") }}
	w := startedOnNodes(t, e)
	if ds := directories(t, e); len(ds) != 1 || ds[0].Node != "bench" || ds[0].UsedAt == nil || ds[0].EndedAt != nil || str(w.Node) != "bench" {
		t.Fatalf("the workspace is on %s, directories: %+v", str(w.Node), ds)
	}
}

// renames has before happen when a workspace's container is asked for, and then once it is placed and the answer is not there yet.
type renames struct {
	lifecycle.Containers
	before, then func()
}

func (r *renames) PutContainer(ctx context.Context, id string, req nodescontrol.Request) (nodescontrol.Container, bool, error) {
	workspace := !req.Job && slices.ContainsFunc(req.Directories, func(d nodescontrol.Directory) bool { return d.Path == "/workspace" })
	if workspace && r.before != nil {
		r.before()
	}
	c, made, err := r.Containers.PutContainer(ctx, id, req)
	if err != nil || !workspace || r.then == nil {
		return c, made, err
	}
	r.then()
	c, _, err = r.Containers.GetContainer(ctx, id)
	return c, made, err
}

// Whatever the two rows say: a directory in use is mounted, on the node that has it.
func TestTheDirectoryDecidesTheNode(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	if _, err := e.Service.DB.Exec(ctx, "update workspace_directory set node = $1", lt.NodeNas); err != nil {
		t.Fatal(err)
	}
	e.Nodes.Forget(w.ContainerID.String())
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	puts := e.Nodes.WorkspacePuts()
	if last := puts[len(puts)-1]; last.Request.Node != lt.NodeNas {
		t.Fatalf("it is requested on %s", last.Request.Node)
	}
	inDirectory(t, puts[len(puts)-1], w.ID)
}

// joinedAgain is the node lab deleted and joined again as name: another id, and none of the containers.
func joinedAgain(e *lt.Env, name string) {
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		for i := range n.Nodes {
			if n.Nodes[i].Target == lt.NodeLab {
				n.Nodes[i] = nodescontrol.Node{ID: "7e000000-0000-4000-8000-000000000007", Target: name, Capabilities: nodescontrol.Capabilities{Docker: true}}
			}
		}
	})
}

// Two renames within one start: the request by name reaches another machine. Its container is given up, and the directory stays in use.
func TestAContainerOnAnotherMachineThanTheDirectory(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	e.Nodes.Forget(w.ContainerID.String())
	real := e.Service.Containers
	e.Service.Containers = &renames{Containers: real, before: func() { e.Nodes.Rename(lt.NodeLab, "bench"); e.Nodes.Rename(lt.NodeNas, lt.NodeLab) }}
	if _, err := e.Service.Start(ctx, w.ID); err == nil || !strings.Contains(err.Error(), "another machine than the workspace's directory") {
		t.Fatalf("the start says %v", err)
	}
	puts := e.Nodes.WorkspacePuts()
	if last := puts[len(puts)-1]; !e.Nodes.GaveUp(last.ID) {
		t.Fatal("the container on the wrong machine goes on")
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
	if got := row(t, e, w.ID); got.ContainerID != nil {
		t.Fatalf("the row still names the container %s", got.ContainerID)
	}
	e.Service.Containers = real
	e.Nodes.Forget(puts[len(puts)-1].ID) // it has ended
	ownDirectory(t, e, w.ID, "bench")
}

// The same during the first start, when the directory was only filled.
func TestAContainerOnAnotherMachineThanTheFilledDirectory(t *testing.T) {
	e := filled(t, lt.NodeLab)
	real := e.Service.Containers
	e.Service.Containers = &renames{Containers: real, before: func() { e.Nodes.Rename(lt.NodeLab, "bench"); e.Nodes.Rename(lt.NodeNas, lt.NodeLab) }}
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err == nil || !strings.Contains(err.Error(), "another machine than the workspace's directory") {
		t.Fatalf("the start says %v", err)
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].UsedAt != nil || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
}

// A person says that the machine that joined again is the one of before, under its old name or another.
func TestTheSameMachineUnderANewId(t *testing.T) {
	for name, before := range map[string]string{lt.NodeLab: "lab (before: " + lt.NodeLabID + ")", "bench": lt.NodeLab} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			w := startedOnNodes(t, e)
			stop(t, e, w.ID)
			e.Nodes.Forget(w.ContainerID.String())
			if _, err := e.Service.SameMachine(ctx, lt.NodeNas, lt.NodeLab, "alice"); err == nil {
				t.Fatal("a node that is there is another one")
			}
			joinedAgain(e, name)
			for _, bad := range [][2]string{{"moon", before}, {name, "moon"}, {name, lt.NodeNas}, {name, ""}, {name, name}} {
				if _, err := e.Service.SameMachine(ctx, bad[0], bad[1], "alice"); err == nil {
					t.Fatalf("%q was taken", bad)
				}
			}
			if n, err := e.Service.SameMachine(ctx, name, before, "alice"); err != nil || n == 0 {
				t.Fatalf("%d rows changed: %v", n, err)
			}
			if got := listNames(t, e); !slices.Equal(got, []string{name}) {
				t.Fatalf("the list is %q", got)
			}
			ownDirectory(t, e, w.ID, name)
		})
	}
}

// Two nodes have one name: neither is taken for the other, and all others are compared as ever.
func TestTwoNodesOfOneName(t *testing.T) {
	e := filled(t, lt.NodeLab, lt.NodeNas)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	const twin = "7e000000-0000-4000-8000-000000000008"
	e.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.Nodes = append(n.Nodes, nodescontrol.Node{ID: twin, Target: lt.NodeLab, Capabilities: nodescontrol.Capabilities{Docker: true}})
	})
	e.Nodes.Rename(lt.NodeNas, "attic")
	if _, err := e.Service.Start(ctx, w.ID); err == nil || !strings.Contains(err.Error(), "two nodes have this name") {
		t.Fatalf("the start says %v", err)
	}
	if got := listNames(t, e); !slices.Equal(got, []string{lt.NodeLab, "attic"}) {
		t.Fatalf("the list is %q", got)
	}
	if ds := directories(t, e); len(ds) != 1 || ds[0].Node != lt.NodeLab || ds[0].EndedAt != nil {
		t.Fatalf("directories: %+v", ds)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Nodes[len(n.Nodes)-1].Target = "twin" })
	ownDirectory(t, e, w.ID, lt.NodeLab)
}

// What this process compared last says nothing of the table: another one, or an older answer that came late, wrote it since.
func TestAnOlderNameInTheTableIsMended(t *testing.T) {
	e := filled(t, lt.NodeLab)
	w := startedOnNodes(t, e)
	stop(t, e, w.ID)
	e.Service.ReconcileContainers(ctx)
	for _, q := range []string{"update node_name set name = 'old' where name = 'lab'", "update workspace set node = 'old' where node = 'lab'",
		"update workspace_directory set node = 'old'", "update placement_node set name = 'old'"} {
		if _, err := e.Service.DB.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	e.Service.ReconcileContainers(ctx)
	if got := listNames(t, e); !slices.Equal(got, []string{lt.NodeLab}) {
		t.Fatalf("the list is %q", got)
	}
	ownDirectory(t, e, w.ID, lt.NodeLab)
}
