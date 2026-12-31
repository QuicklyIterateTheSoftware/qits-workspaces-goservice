package lifecycle

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The desk's capacity (qits-5341, qits-5398): how many more workspaces can start now on
// nodes-control. A node holds as many containers of ContainerMemoryMb as its free memory, by
// nodes-control's own rule (its internal/nodes/placement.go): the available memory less, for each
// container on it that takes memory, what that container may still take up to its limit. On a node
// whose percentages apply (allotments.go) none of that counts, but this service's own row at
// nodes-control.

// CapacityNode is the home of a capacity's targets.
const CapacityNode = "node"

// codeCapacityUnknown: the capacity could not be read now.
const codeCapacityUnknown = "CAPACITY_UNKNOWN"

// mib is a MiB in bytes.
const mib = 1 << 20

// Capacity is how many more workspaces can start now.
type Capacity struct {
	// MemoryMb is what one workspace container takes on a node.
	MemoryMb int
	// Grantable is the targets' sum; Held is this service's workspace containers that take memory on any node;
	// Queued is always 0 on nodes (kept in the response shape for API compatibility).
	Grantable, Held, Queued int
	Targets                 []TargetCapacity
}

// TargetCapacity is one placement node's part of workspace capacity.
type TargetCapacity struct {
	Name string
	// Home is always CapacityNode.
	Home            string
	Held, Grantable int
	// FreeMb is a node's free memory; nil for a node whose memory is not known.
	FreeMb *int64
	// ReleaseReserveMb and PartitionMb are always nil (kept in the response shape for API compatibility).
	ReleaseReserveMb, PartitionMb *int64
	// Detail says why it grants no more; "" when it does.
	Detail string
}

// Capacity reads how many more workspaces can start now from nodes-control alone.
func (s *Service) Capacity(ctx context.Context) (Capacity, error) {
	out := Capacity{MemoryMb: s.Settings.ContainerMemoryMb, Targets: []TargetCapacity{}}
	if s.Containers == nil {
		return out, &Refusal{Status: http.StatusServiceUnavailable, Code: codeCapacityUnknown,
			Message: "The workspace capacity is unknown: this service has no nodes-control"}
	}
	listed, err := s.q.ListPlacementNodes(ctx)
	if err != nil {
		return out, err
	}
	names := make([]string, 0, len(listed))
	for _, l := range listed {
		names = append(names, l.Name)
	}
	nodes, err := s.nodeCapacity(ctx, names)
	if err != nil {
		return out, &Refusal{Status: http.StatusServiceUnavailable, Code: codeCapacityUnknown,
			Message: "The workspace capacity is unknown: nodes-control could not be asked (" + err.Error() + ")"}
	}
	for _, n := range nodes {
		out.Held += n.Held
		out.Grantable += n.Grantable
		out.Targets = append(out.Targets, n)
	}
	return out, nil
}

// nodeCapacity is each placement node's part, in the order of names: the listed names, or with
// AllNodes every node with Docker. A listed node is a row whatever its state, and says why it can
// take none. Held counts this service's workspace containers that take memory on every node, listed
// or not: a row placed on a node stays there when the list changes, so a node that holds one and is
// not listed is a row too, granting none.
func (s *Service) nodeCapacity(ctx context.Context, names []string) ([]TargetCapacity, error) {
	m, err := s.measure(ctx, nil)
	if err != nil {
		return nil, err
	}
	every := len(names) == 1 && names[0] == AllNodes
	if every {
		names = nil
		for _, n := range m.known {
			if n.Capabilities.Docker {
				names = append(names, n.Target)
			}
		}
	}
	size := int64(max(s.Settings.ContainerMemoryMb, 1)) * mib
	out := make([]TargetCapacity, 0, len(names))
	for _, name := range names {
		t := TargetCapacity{Name: name, Home: CapacityNode, Held: m.held[name]}
		r := m.room(s, name)
		switch {
		case r.unfit != "":
			t.Detail = r.unfit
		default:
			freeMb := max(r.free, 0) / mib
			t.FreeMb = &freeMb
			if r.room != nil {
				t.Grantable = int(max(*r.room, 0) / size)
			}
			t.Detail = r.keeps
			switch {
			case t.Grantable > 0 || r.room == nil:
			case r.keeps == "":
				t.Detail = fmt.Sprintf("node %s has %d MiB free, and a workspace takes %d MiB", name, freeMb, size/mib)
			case r.left != nil:
				t.Detail = fmt.Sprintf("%s: it has room for %d MiB, and a workspace takes %d MiB; %s", cmp.Or(r.forOthers(size), reasonOn(name, *r.left < size)), max(*r.room, 0)/mib, size/mib, r.keeps)
			default:
				t.Detail = fmt.Sprintf("node %s has room for %d MiB, and a workspace takes %d MiB; %s",
					name, max(*r.room, 0)/mib, size/mib, r.keeps)
			}
		}
		out = append(out, t)
	}
	// A row placed on a node that is no placement node now stays there: its container is held all the same.
	var elsewhere []string
	for name := range m.held {
		if !slices.Contains(names, name) {
			elsewhere = append(elsewhere, name)
		}
	}
	slices.Sort(elsewhere)
	for _, name := range elsewhere {
		out = append(out, TargetCapacity{Name: name, Home: CapacityNode, Held: m.held[name],
			Detail: "node " + name + " is no placement node: new workspaces go elsewhere"})
	}
	return out, nil
}

// measured is what nodes-control tells of the nodes now.
type measured struct {
	known     []nodescontrol.Node
	resources []nodescontrol.Resources
	// reserved is what the containers on each node that take memory may still take, limits their
	// whole limits; held this service's workspace containers there that take memory.
	reserved map[string]int64
	limits   map[string]int64
	held     map[string]int
	// mirrors is each node's mirror state as nodes-control reports it; mirrorsErr why it could not be read.
	mirrors    []nodescontrol.Mirror
	mirrorsErr error
	// shares is what this service may use of the nodes whose percentages apply, by name (allotments.go).
	shares map[string]share
	// claims is what is kept on a node for those that come before the start this was measured for, by name (precedence.go).
	claims map[string]claim
	// ownUsed is what the container of the row uses that this was measured for, and ownNode where it is.
	ownNode string
	ownUsed int64
}

// measure reads the nodes, their resources, their mirrors and every container for the start of row,
// without the row's own container, which nodes-control does not count against itself either; nil is
// for a new workspace. An error is nodes-control's; mirror reads that fail are kept as mirrorsErr.
func (s *Service) measure(ctx context.Context, row *store.Workspace) (measured, error) {
	without := ""
	if row != nil && row.ContainerID != nil {
		without = row.ContainerID.String()
	}
	m := measured{reserved: map[string]int64{}, limits: map[string]int64{}, held: map[string]int{}, shares: map[string]share{},
		claims: map[string]claim{}}
	var err error
	if m.known, err = s.Containers.ListNodes(ctx); err != nil {
		return m, err
	}
	if m.resources, err = s.Containers.ListResources(ctx); err != nil {
		return m, err
	}
	if err := m.readShares(ctx, s); err != nil {
		return m, err
	}
	// After the rooms: one that ends in between is no room yet, and what is kept does not count on its memory any more (precedence.go).
	containers, err := s.Containers.ListContainers(ctx, "")
	if err != nil {
		return m, err
	}
	for _, c := range containers {
		if mine, on := m.shares[c.Node.Target]; on && c.ID == without && takesMemory(c) {
			mine.ownMb = int64(c.MemoryMb)
			m.shares[c.Node.Target] = mine
		}
		if c.ID == without && takesMemory(c) && c.MemoryUsedBytes != nil {
			m.ownNode, m.ownUsed = c.Node.Target, *c.MemoryUsedBytes
		}
		if !takesMemory(c) || c.ID == without {
			continue
		}
		m.reserved[c.Node.Target] += restOf(c)
		m.limits[c.Node.Target] += int64(c.MemoryMb) * mib
		if c.Consumer == Consumer && !isPreparation(c) {
			m.held[c.Node.Target]++
		}
	}
	m.mirrors, m.mirrorsErr = s.Containers.ListMirrors(ctx)
	return m, m.readClaims(ctx, s, row, containers)
}

// nodeRoom is one node's memory as a placement sees it.
type nodeRoom struct {
	// unfit says why the node can take no container now; "" when it can.
	unfit string
	// closed is the refusal of a node in maintenance, which is unfit too; nil else.
	closed *nodescontrol.Problem
	// free is its available memory less what the containers there may still take (nodes-control's rule).
	free int64
	// room is what a workspace may take: free or the allotment room. keeps says how it was found.
	room  *int64
	keeps string
	// left is what the percentage of the workspaces leaves them, on a node whose percentages apply; nil elsewhere.
	left *int64
	// claim is what room is without already.
	claim claim
}

// room is node name's memory, less what is kept for starts with precedence.
func (m measured) room(s *Service, name string) nodeRoom {
	return m.whole(s, name).beside(m.claims[name])
}

func (m measured) whole(_ *Service, name string) nodeRoom {
	i := slices.IndexFunc(m.known, func(n nodescontrol.Node) bool { return n.Target == name })
	j := slices.IndexFunc(m.resources, func(r nodescontrol.Resources) bool { return r.Target == name })
	switch {
	case i < 0:
		return nodeRoom{unfit: "nodes-control has no node " + name}
	case m.known[i].Maintenance != nil: // before the rest: its machine may be off for that
		return nodeRoom{unfit: inMaintenance(name, m.known[i].Maintenance), closed: closedNode(name, m.known[i].Maintenance)}
	case !m.known[i].Capabilities.Docker:
		return nodeRoom{unfit: "node " + name + " has no Docker that answers"}
	case j < 0 || m.resources[j].Memory == nil:
		return nodeRoom{unfit: "node " + name + " has not told its memory"}
	case m.resources[j].State != "current":
		return nodeRoom{unfit: "node " + name + " is away: its resources are " + m.resources[j].State}
	}
	if mine, on := m.shares[name]; on {
		return mine.room(name, m.resources[j])
	}
	free := m.resources[j].Memory.AvailableBytes - m.reserved[name]
	return nodeRoom{free: free, room: &free}
}

// noRoomOn is the refusal of a start on node when the node, as this service counts it, has no room
// for a container of size bytes; nil when it has, or when only nodes-control can tell (a node away
// or without memory: its own answer says so).
func noRoomOn(m measured, s *Service, node string, size int64) *nodescontrol.Problem {
	r := m.room(s, node)
	switch {
	case r.closed != nil:
		return r.closed
	case r.unfit != "":
		return nil
	case r.room == nil:
		return &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace,
			Message: fmt.Sprintf("no space available: node %s: %s", node, r.keeps)}
	case *r.room < size && r.left != nil:
		return r.noRoomByShare(node, size)
	case *r.room < size:
		msg := fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB",
			size/mib, max(*r.room, 0)/mib)
		if r.keeps != "" {
			msg += fmt.Sprintf(" (node %s: %s)", node, r.keeps)
		}
		p := &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace, OthersFirst: r.claim.who != "", Message: msg}
		if reason := r.forOthers(size); reason != "" {
			p.Message += ". " + reason
		}
		return p
	}
	return nil
}

// takesMemory tells whether a container takes memory on its node, as far as its answer shows:
// nodes-control's busy states, and one wanted running its node has not taken over yet (waiting). An
// ending one counts while it may still run. One of this service with an exit code has ended: the node's
// agent sends the code only for a container that does not run, and this service's have the restart
// policy no. Another consumer's may carry one while it waits to be restarted, so it counts.
//
// One that a maintenance has stopped keeps its memory reserved.
func takesMemory(c nodescontrol.Container) bool {
	if c.StoppedByMaintenance {
		return true
	}
	switch c.State {
	case nodescontrol.StatePulling, nodescontrol.StateStarting, nodescontrol.StateRunning, nodescontrol.StateRestarting,
		nodescontrol.StateStopping:
		return true
	case nodescontrol.StateEnding:
		return c.Consumer != Consumer || c.ExitCode == nil
	case nodescontrol.StateWaiting:
		return c.Wanted == "running"
	}
	return false
}

// restOf is what a container that takes memory may still take: up to its limit, never below 0. What one used that a maintenance has
// stopped is available now, so its whole limit counts.
func restOf(c nodescontrol.Container) int64 {
	rest := int64(c.MemoryMb) * mib
	if c.MemoryUsedBytes != nil && !c.StoppedByMaintenance {
		rest -= *c.MemoryUsedBytes
	}
	return max(rest, 0)
}

// isPreparation tells whether a container only works for a workspace and is none: a preparation or
// filling container of a start, or one that cleans up directories.
func isPreparation(c nodescontrol.Container) bool {
	ref := deref(c.Reference)
	return strings.HasSuffix(ref, " preparation") || strings.HasSuffix(ref, fillingSuffix) || ref == cleaningReference
}

// mirrored tells whether node serves a git mirror, which a workspace is filled from.
func (m measured) mirrored(node nodescontrol.Node) bool {
	id := node.ID
	if u := parseUUID(id); u != nil {
		id = u.String()
	}
	return slices.ContainsFunc(m.mirrors, func(mr nodescontrol.Mirror) bool {
		mid := mr.Node.ID
		if u := parseUUID(mid); u != nil {
			mid = u.String()
		}
		return (mid != "" && mid == id || mr.Node.Target == node.Target) && mr.ServesGit()
	})
}
