package lifecycle

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
	// ReleaseReserveMb is what a node keeps free of FreeMb for qits-system; nil for a lease target, and
	// for a node whose memory or reserve is not known.
	ReleaseReserveMb *int64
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
	m, err := s.measure(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	moved := map[string]bool{}
	every := len(names) == 1 && names[0] == AllNodes
	if every {
		names = nil
		for _, n := range m.known {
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
			if r.kept != nil {
				keptMb := *r.kept / mib
				t.ReleaseReserveMb = &keptMb
				t.Grantable = int(max(r.free-*r.kept, 0) / size)
			}
			t.Detail = r.keeps
			switch {
			case t.Grantable > 0 || r.kept == nil:
			case *r.kept == 0:
				t.Detail = fmt.Sprintf("node %s has %d MiB free, and a workspace takes %d MiB", name, freeMb, size/mib)
			default:
				t.Detail = fmt.Sprintf("node %s has %d MiB free, %d MiB of it kept, and a workspace takes %d MiB; %s",
					name, freeMb, *r.kept/mib, size/mib, r.keeps)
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
	return out, moved, nil
}

// measured is what nodes-control and qits-system tell of the nodes now.
type measured struct {
	known     []nodescontrol.Node
	resources []nodescontrol.Resources
	// reserved is what the containers on each node that take memory may still take; held this
	// service's workspace containers there that take memory.
	reserved map[string]int64
	held     map[string]int
	// targets are qits-system's targets' reserves; targetsErr why they could not be read.
	targets    []TargetReserve
	targetsErr error
	// leased are this service's live workspace rows on leases, by their target's id.
	leased map[string]int
}

// measure reads the nodes, their resources and every container, without the container without
// (a start's own, which nodes-control does not count against itself either). An error is
// nodes-control's; qits-system's targets that cannot be read are kept as targetsErr.
func (s *Service) measure(ctx context.Context, without string) (measured, error) {
	m := measured{reserved: map[string]int64{}, held: map[string]int{}, leased: map[string]int{}}
	var err error
	if m.known, err = s.Containers.ListNodes(ctx); err != nil {
		return m, err
	}
	if m.resources, err = s.Containers.ListResources(ctx); err != nil {
		return m, err
	}
	containers, err := s.Containers.ListContainers(ctx, "")
	if err != nil {
		return m, err
	}
	for _, c := range containers {
		if !takesMemory(c) || c.ID == without {
			continue
		}
		m.reserved[c.Node.Target] += restOf(c)
		if c.Consumer == Consumer && !isPreparation(c) {
			m.held[c.Node.Target]++
		}
	}
	if s.TargetReserves == nil {
		m.targetsErr = fmt.Errorf("this service has no client of qits-system's targets")
	} else {
		m.targets, m.targetsErr = s.TargetReserves.TargetReserves(ctx)
	}
	rows, err := s.q.ListWorkspacesWithLease(ctx)
	if err != nil {
		return m, err
	}
	for _, r := range rows {
		if !r.Adhoc && r.Status == apigen.WorkspaceStatusActive.String() && r.TargetID != nil && live(r.RuntimeStatus) {
			m.leased[r.TargetID.String()]++
		}
	}
	return m, nil
}

// nodeRoom is one node's memory as a placement sees it.
type nodeRoom struct {
	// unfit says why the node can take no container now; "" when it can.
	unfit string
	// free is its available memory less what the containers there may still take (nodes-control's rule).
	free int64
	// kept is what stays free for qits-system on a node that is also its target; nil when qits-system
	// could not tell it, which leaves no room. keeps says what it is made of.
	kept  *int64
	keeps string
}

// room is node name's memory. A node that is also a qits-system target keeps free, beside what
// nodes-control counts: the target's whole release budget (qits-system tells no release lease's
// current use, so a granted release may grow to the budget unseen), its node reserve (nodes-control
// keeps none), and each live workspace lease of this service there at its whole limit (its current use
// is not told either).
func (m measured) room(s *Service, name string) nodeRoom {
	i := slices.IndexFunc(m.known, func(n nodescontrol.Node) bool { return n.Target == name })
	j := slices.IndexFunc(m.resources, func(r nodescontrol.Resources) bool { return r.Target == name })
	switch {
	case i < 0:
		return nodeRoom{unfit: "nodes-control has no node " + name}
	case !m.known[i].Capabilities.Docker:
		return nodeRoom{unfit: "node " + name + " has no Docker that answers"}
	case j < 0 || m.resources[j].Memory == nil:
		return nodeRoom{unfit: "node " + name + " has not told its memory"}
	case m.resources[j].State != "current":
		return nodeRoom{unfit: "node " + name + " is away: its resources are " + m.resources[j].State}
	}
	r := nodeRoom{free: m.resources[j].Memory.AvailableBytes - m.reserved[name]}
	if m.targetsErr != nil {
		r.keeps = "no room is counted: qits-system could not tell the release budget of node " + name + " (" + m.targetsErr.Error() + ")"
		return r
	}
	id := m.known[i].ID
	if u := parseUUID(id); u != nil {
		id = u.String()
	}
	k := slices.IndexFunc(m.targets, func(t TargetReserve) bool { return t.ID == id || t.Name == name })
	kept := int64(0)
	if k < 0 {
		r.kept = &kept
		return r
	}
	t := m.targets[k]
	leases := int64(m.leased[t.ID])
	limit := s.leaseLimit()
	kept = t.ReleaseMb*mib + t.NodeReserveBytes + leases*limit
	r.kept = &kept
	r.keeps = fmt.Sprintf("kept for qits-system: the release budget of %d MiB whole (no release lease's current use is told), "+
		"the node reserve of %d MiB, and %d workspace lease(s) at their limit of %d MiB (their current use is not told)",
		t.ReleaseMb, t.NodeReserveBytes/mib, leases, limit/mib)
	return r
}

// leaseLimit is a workspace lease's memory limit in bytes (QITS_WORKSPACES_MEMORY_LIMIT, Docker's
// form); 6 GiB when it cannot be read.
func (s *Service) leaseLimit() int64 {
	if n, ok := dockerBytes(s.Settings.MemoryLimit); ok {
		return n
	}
	return 6 << 30
}

// dockerBytes reads a memory size in Docker's form: a number and b, k, m or g.
func dockerBytes(v string) (int64, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	unit := int64(1)
	switch {
	case strings.HasSuffix(v, "g"):
		unit, v = 1<<30, strings.TrimSuffix(v, "g")
	case strings.HasSuffix(v, "m"):
		unit, v = 1<<20, strings.TrimSuffix(v, "m")
	case strings.HasSuffix(v, "k"):
		unit, v = 1<<10, strings.TrimSuffix(v, "k")
	case strings.HasSuffix(v, "b"):
		v = strings.TrimSuffix(v, "b")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n * unit, true
}

// noRoomOn is the refusal of a start on node when the node, as this service counts it, has no room
// for a container of size bytes beside what it keeps for qits-system; nil when it has, or when only
// nodes-control can tell (a node away or without memory: its own answer says so).
func noRoomOn(m measured, s *Service, node string, size int64) *nodescontrol.Problem {
	r := m.room(s, node)
	if r.unfit != "" {
		return nil
	}
	if r.kept == nil {
		return &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace,
			Message: fmt.Sprintf("no space available: node %s: %s", node, r.keeps)}
	}
	if left := r.free - *r.kept; left < size {
		return &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace,
			Message: fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB "+
				"(node %s: %d MiB free, %d MiB %s)", size/mib, max(left, 0)/mib, node, max(r.free, 0)/mib, *r.kept/mib, r.keeps)}
	}
	return nil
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
