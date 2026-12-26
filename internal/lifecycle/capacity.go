package lifecycle

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// The desk's capacity (qits-5341): how many more workspaces can start now. qits-projects gates its
// dispatch on it, in the shape of qits-system's WORKSPACE capacity it read before. qits-system's
// capacity counts for the targets no placement node names; a target a placement node names counts as
// that node instead, so no machine is counted twice. A node holds as many containers of
// ContainerMemoryMb as its free memory, by nodes-control's own rule (its internal/nodes/placement.go):
// the available memory less, for each container on it that takes memory, what that container may
// still take up to its limit.

// SlotCapacity is the part of qits-system's lease client that reads its capacity. *leases.Client is one.
type SlotCapacity interface {
	TargetCapacity(ctx context.Context, slot leases.SlotType) (leases.Capacity, error)
}

// The homes of a capacity's targets.
const (
	CapacityLease = "lease"
	CapacityNode  = "node"
)

// codeCapacityUnknown: the capacity could not be read now.
const codeCapacityUnknown = "CAPACITY_UNKNOWN"

// notForNew starts the detail of a lease target while placement nodes are listed.
const notForNew = "not used for new workspaces while placement nodes are listed"

// systemTarget is the name of the target row that says qits-system could not be asked.
const systemTarget = "qits-system"

// mib is a MiB in bytes.
const mib = 1 << 20

// Capacity is how many more workspaces can start now, in the shape of qits-system's capacity.
type Capacity struct {
	// MemoryMb is what one workspace container takes on a node.
	MemoryMb int
	// Grantable is the targets' sum; Held the lease targets' held leases and this service's workspace
	// containers that take memory on any node; Queued qits-system's queued leases.
	Grantable, Held, Queued int
	Targets                 []TargetCapacity
}

// TargetCapacity is one target's part: a lease target of qits-system, or a placement node.
type TargetCapacity struct {
	Name string
	// Home is CapacityLease or CapacityNode.
	Home            string
	Held, Grantable int
	// FreeMb is a node's free memory; nil for a lease target and a node whose memory is not known.
	FreeMb *int64
	// Detail says why it grants no more; "" when it does.
	Detail string
}

// Capacity reads how many more workspaces can start now. Without placement nodes it is qits-system's
// WORKSPACE capacity, and an error when that cannot be read. With them, a new workspace goes only to a
// node, so only the nodes grant: the lease targets stay rows with their own numbers and held, marked
// notForNew, and their grantable is no part of the sum. nodes-control then has to answer; a qits-system
// that cannot be read leaves a target row named qits-system that says why.
func (s *Service) Capacity(ctx context.Context) (Capacity, error) {
	out := Capacity{MemoryMb: s.Settings.ContainerMemoryMb, Targets: []TargetCapacity{}}
	var names []string
	if s.Containers != nil {
		listed, err := s.q.ListPlacementNodes(ctx)
		if err != nil {
			return out, err
		}
		for _, l := range listed {
			names = append(names, l.Name)
		}
	}
	var nodes []TargetCapacity
	moved := map[string]bool{}
	if len(names) > 0 {
		var err error
		nodes, moved, err = s.nodeCapacity(ctx, names)
		if err != nil {
			return out, &Refusal{Status: http.StatusServiceUnavailable, Code: codeCapacityUnknown,
				Message: "The workspace capacity is unknown: nodes-control could not be asked (" + err.Error() + ")"}
		}
	}
	leased, err := s.leaseCapacity(ctx)
	switch {
	case err != nil && len(names) == 0:
		return out, &Refusal{Status: http.StatusServiceUnavailable, Code: codeCapacityUnknown,
			Message: "The workspace capacity is unknown: qits-system could not be asked (" + err.Error() + ")"}
	case err != nil:
		out.Targets = append(out.Targets, TargetCapacity{Name: systemTarget, Home: CapacityLease,
			Detail: "qits-system's WORKSPACE capacity could not be read: " + err.Error()})
	default:
		out.Queued = max(0, leased.Queued)
		dropped := false
		held, grantable := 0, 0
		for _, t := range leased.Targets {
			if moved[t.Name] {
				dropped = true
				continue
			}
			held += max(0, t.Held)
			grantable += max(0, t.Grantable)
			detail := strings.TrimSpace(t.Detail)
			if len(names) > 0 {
				detail = strings.TrimSuffix(notForNew+"; "+detail, "; ")
			}
			out.Targets = append(out.Targets, TargetCapacity{Name: t.Name, Home: CapacityLease, Held: max(0, t.Held),
				Grantable: max(0, t.Grantable), Detail: detail})
		}
		if !dropped {
			// qits-system's own sums, as it answered them: its held counts a lease of no target too.
			held, grantable = max(0, leased.Held), max(0, leased.Grantable)
		}
		out.Held += held
		// While placement nodes are listed a new workspace goes only to a node: the leases' room is for
		// the rows that stay on leases, so it shows on their targets and is no part of the sum.
		if len(names) == 0 {
			out.Grantable += grantable
		}
	}
	for _, n := range nodes {
		out.Held += n.Held
		out.Grantable += n.Grantable
		out.Targets = append(out.Targets, n)
	}
	return out, nil
}

// leaseCapacity is qits-system's WORKSPACE capacity.
func (s *Service) leaseCapacity(ctx context.Context) (leases.Capacity, error) {
	if s.SlotCapacity == nil {
		return leases.Capacity{}, fmt.Errorf("this service has no client of qits-system's capacity")
	}
	return s.SlotCapacity.TargetCapacity(ctx, leases.SlotWorkspace)
}

// nodeCapacity is each placement node's part, in the order of names, and the names of the targets
// they stand for: the listed names, or with AllNodes every node nodes-control has. With AllNodes only
// the nodes with Docker are rows; a listed node is a row whatever it is, and says why it can take none.
// Held counts this service's workspace containers that take memory on every node, listed or not: a
// row placed on a node stays there when the list changes, so a node that holds one and is not listed
// is a row too, granting none.
func (s *Service) nodeCapacity(ctx context.Context, names []string) ([]TargetCapacity, map[string]bool, error) {
	known, err := s.Containers.ListNodes(ctx)
	if err != nil {
		return nil, nil, err
	}
	resources, err := s.Containers.ListResources(ctx)
	if err != nil {
		return nil, nil, err
	}
	containers, err := s.Containers.ListContainers(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	moved := map[string]bool{}
	every := len(names) == 1 && names[0] == AllNodes
	if every {
		names = nil
		for _, n := range known {
			moved[n.Target] = true
			if n.Capabilities.Docker {
				names = append(names, n.Target)
			}
		}
	} else {
		for _, n := range names {
			moved[n] = true
		}
	}
	held := map[string]int{}
	reserved := map[string]int64{}
	for _, c := range containers {
		if !takesMemory(c) {
			continue
		}
		reserved[c.Node.Target] += restOf(c)
		if c.Consumer == Consumer && !isPreparation(c) {
			held[c.Node.Target]++
		}
	}
	size := int64(max(s.Settings.ContainerMemoryMb, 1)) * mib
	out := make([]TargetCapacity, 0, len(names))
	for _, name := range names {
		t := TargetCapacity{Name: name, Home: CapacityNode, Held: held[name]}
		i := slices.IndexFunc(known, func(n nodescontrol.Node) bool { return n.Target == name })
		j := slices.IndexFunc(resources, func(r nodescontrol.Resources) bool { return r.Target == name })
		switch {
		case i < 0:
			t.Detail = "nodes-control has no node " + name
		case !known[i].Capabilities.Docker:
			t.Detail = "node " + name + " has no Docker that answers"
		case j < 0 || resources[j].Memory == nil:
			t.Detail = "node " + name + " has not told its memory"
		case resources[j].State != "current":
			t.Detail = "node " + name + " is away: its resources are " + resources[j].State
		default:
			free := resources[j].Memory.AvailableBytes - reserved[name]
			freeMb := max(free, 0) / mib
			t.FreeMb = &freeMb
			t.Grantable = int(max(free, 0) / size)
			if t.Grantable == 0 {
				t.Detail = fmt.Sprintf("node %s has %d MiB free, and a workspace takes %d MiB", name, freeMb, size/mib)
			}
		}
		out = append(out, t)
	}
	// A row placed on a node that is no placement node now stays there: its container is held all the same.
	var elsewhere []string
	for name := range held {
		if !slices.Contains(names, name) {
			elsewhere = append(elsewhere, name)
		}
	}
	slices.Sort(elsewhere)
	for _, name := range elsewhere {
		out = append(out, TargetCapacity{Name: name, Home: CapacityNode, Held: held[name],
			Detail: "node " + name + " is no placement node: new workspaces go elsewhere"})
	}
	return out, moved, nil
}

// takesMemory tells whether a container takes memory on its node, as far as its answer shows:
// nodes-control's busy states, and one wanted running its node has not taken over yet (waiting). An
// ending one counts while it ends, since its node may still run it; the answer does not tell.
func takesMemory(c nodescontrol.Container) bool {
	switch c.State {
	case nodescontrol.StatePulling, nodescontrol.StateStarting, nodescontrol.StateRunning, nodescontrol.StateRestarting,
		nodescontrol.StateStopping, nodescontrol.StateEnding:
		return true
	case nodescontrol.StateWaiting:
		return c.Wanted == "running"
	}
	return false
}

// restOf is what a container that takes memory may still take: up to its limit, never below 0.
func restOf(c nodescontrol.Container) int64 {
	rest := int64(c.MemoryMb) * mib
	if c.MemoryUsedBytes != nil {
		rest -= *c.MemoryUsedBytes
	}
	return max(rest, 0)
}

// isPreparation tells whether a container is a preparation container of a start.
func isPreparation(c nodescontrol.Container) bool {
	return c.Reference != nil && strings.HasSuffix(*c.Reference, " preparation")
}
