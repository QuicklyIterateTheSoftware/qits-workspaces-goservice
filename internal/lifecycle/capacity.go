package lifecycle

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The desk's capacity (qits-5341): how many more workspaces can start now. qits-projects gates its
// dispatch on it, in the shape of qits-system's WORKSPACE capacity it read before. qits-system's
// capacity counts for the targets no placement node names; a target a placement node names counts as
// that node instead, so no machine is counted twice. A node holds as many containers of
// ContainerMemoryMb as its free memory, by nodes-control's own rule (its internal/nodes/placement.go):
// the available memory less, for each container on it that takes memory, what that container may
// still take up to its limit. On a node whose percentages apply (allotments.go) none of that counts, but this
// service's own row at nodes-control.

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
	// containers that take memory on any node (a listed node's row includes its replaced target's leases); Queued qits-system's queued leases.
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
	// ReleaseReserveMb is what a node that is a qits-system target keeps for it (release budget and node
	// reserve); PartitionMb what of its memoryMax is left for nodes-control's containers. Nil for a lease
	// target, a node that is no target, and one whose memory or reserve is not known.
	ReleaseReserveMb, PartitionMb *int64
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
	ownLeases := map[string]int{}
	if len(names) > 0 {
		var err error
		nodes, moved, ownLeases, err = s.nodeCapacity(ctx, names)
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
		// qits-system did not answer: a listed node's replaced target holds this service's own live lease rows.
		for i := range nodes {
			nodes[i].Held += ownLeases[nodes[i].Name]
		}
		out.Targets = append(out.Targets, TargetCapacity{Name: systemTarget, Home: CapacityLease,
			Detail: "qits-system's WORKSPACE capacity could not be read: " + err.Error()})
	default:
		out.Queued = max(0, leased.Queued)
		dropped := false
		held, grantable := 0, 0
		for _, t := range leased.Targets {
			if moved[t.Name] {
				dropped = true
				// The node row replaces the target, and its leases' workspaces run on the node: they are held there.
				for i := range nodes {
					if nodes[i].Name == t.Name {
						nodes[i].Held += max(0, t.Held)
					}
				}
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
// is a row too, granting none. A listed node's row is also given the leases of the target it replaces by
// the caller, so its held is every workspace of this service that runs there. The third result is this
// service's own live lease rows by target name, for when qits-system does not answer.
func (s *Service) nodeCapacity(ctx context.Context, names []string) ([]TargetCapacity, map[string]bool, map[string]int, error) {
	m, err := s.measure(ctx, nil)
	if err != nil {
		return nil, nil, nil, err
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
			t.FreeMb, t.ReleaseReserveMb, t.PartitionMb = &freeMb, mbOf(r.kept), mbOf(r.partition)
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
	// This service's own live lease rows by the name of their target: what qits-system's held says, when it is not asked.
	ownLeases := map[string]int{}
	for _, t := range m.targets {
		if n := m.leased[t.ID]; n > 0 {
			ownLeases[t.Name] += n
		}
	}
	return out, moved, ownLeases, nil
}

// measured is what nodes-control and qits-system tell of the nodes now.
type measured struct {
	known     []nodescontrol.Node
	resources []nodescontrol.Resources
	// reserved is what the containers on each node that take memory may still take, limits their
	// whole limits; held this service's workspace containers there that take memory.
	reserved map[string]int64
	limits   map[string]int64
	held     map[string]int
	// targets are qits-system's targets' reserves; targetsErr why they could not be read.
	targets    []TargetReserve
	targetsErr error
	// leased are this service's live workspace rows on leases, by their target's id.
	leased map[string]int
	// shares is what this service may use of the nodes whose percentages apply, by name (allotments.go).
	shares map[string]share
	// claims is what is kept on a node for those that come before the start this was measured for, by name (precedence.go).
	claims map[string]claim
	// ownUsed is what the container of the row uses that this was measured for, and ownNode where it is.
	ownNode string
	ownUsed int64
}

// measure reads the nodes, their resources and every container for the start of row, without the row's own container, which
// nodes-control does not count against itself either; nil is for a new workspace. An error is
// nodes-control's; qits-system's targets that cannot be read are kept as targetsErr.
func (s *Service) measure(ctx context.Context, row *store.Workspace) (measured, error) {
	without := ""
	if row != nil && row.ContainerID != nil {
		without = row.ContainerID.String()
	}
	m := measured{reserved: map[string]int64{}, limits: map[string]int64{}, held: map[string]int{}, leased: map[string]int{}, shares: map[string]share{},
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
	// kept is what a node that is a qits-system target keeps for it, its release budget and node
	// reserve; partition what of its memoryMaxBytes is left for nodes-control's containers once that,
	// their limits and the workspace leases there are taken off. Both nil on a node that is no target.
	kept, partition *int64
	// room is what a workspace may take: free, or the smaller of free and the partition; nil when
	// qits-system could not tell the node's reserve, which leaves no room. keeps says how it was found.
	room  *int64
	keeps string
	// left is what the percentage of the workspaces leaves them, on a node whose percentages apply; nil elsewhere.
	left *int64
	// claim is what room is without already.
	claim claim
}

// room is node name's memory. On a node that is also a qits-system target qits-system grants release
// leases within the target's release budget, and this service's workspace leases there finish under
// the runner; neither is a container of nodes-control. Every one of those containers has a hard memory
// limit, and releases stay inside their budget, so the node's memoryMaxBytes is split statically, as the
// runner sizes its slots: the release budget, the node reserve, each workspace lease at its limit, and
// each container of nodes-control there that takes memory at its memoryMb, all taken off, leave the
// partition. room is the smaller of the partition and the measured free memory, which still guards
// against what runs outside both. Without memoryMaxBytes the whole release budget, the node reserve
// and the leases' limits are taken off the measured free memory instead. Where the percentages apply there is no split:
// nodes-control says what is left.
func (m measured) room(s *Service, name string) nodeRoom {
	return m.whole(s, name).beside(m.claims[name])
}

func (m measured) whole(s *Service, name string) nodeRoom {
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
	r := nodeRoom{free: m.resources[j].Memory.AvailableBytes - m.reserved[name]}
	if m.targetsErr != nil {
		r.keeps = budgetUnread + name + " (" + m.targetsErr.Error() + ")"
		return r
	}
	id := m.known[i].ID
	if u := parseUUID(id); u != nil {
		id = u.String()
	}
	k := slices.IndexFunc(m.targets, func(t TargetReserve) bool { return t.ID == id || t.Name == name })
	if k < 0 {
		free := r.free
		r.room = &free
		return r
	}
	t := m.targets[k]
	leases := int64(m.leased[t.ID])
	limit := s.leaseLimit()
	kept := t.ReleaseMb*mib + t.NodeReserveBytes
	r.kept = &kept
	if t.MemoryMaxBytes > 0 {
		partition := t.MemoryMaxBytes - kept - leases*limit - m.limits[name]
		room := min(r.free, partition)
		r.partition, r.room = &partition, &room
		r.keeps = fmt.Sprintf("its partition is %d MiB: memoryMax %d MiB less the release budget of %d MiB, the node reserve of %d MiB, "+
			"%d workspace lease(s) at %d MiB each and %d MiB of containers' limits; it has %d MiB free",
			partition/mib, t.MemoryMaxBytes/mib, t.ReleaseMb, t.NodeReserveBytes/mib, leases, limit/mib, m.limits[name]/mib, max(r.free, 0)/mib)
		return r
	}
	room := r.free - kept - leases*limit
	r.room = &room
	r.keeps = fmt.Sprintf("qits-system tells no memoryMax, so the free %d MiB less the whole release budget of %d MiB, the node reserve "+
		"of %d MiB and %d workspace lease(s) at %d MiB each", max(r.free, 0)/mib, t.ReleaseMb, t.NodeReserveBytes/mib, leases, limit/mib)
	return r
}

// mbOf is n bytes in MiB, nil for nil.
func mbOf(n *int64) *int64 {
	if n == nil {
		return nil
	}
	v := *n / mib
	return &v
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

// budgetUnread starts what a node keeps while its release budget is not known.
const budgetUnread = "no room is counted: qits-system could not tell the release budget of node "

// noRoomOn is the refusal of a start on node when the node, as this service counts it, has no room
// for a container of size bytes beside what it keeps for qits-system; nil when it has, or when only
// nodes-control can tell (a node away or without memory: its own answer says so).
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
		p := &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace, OthersFirst: r.claim.who != "",
			Message: fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB (node %s: %s)",
				size/mib, max(*r.room, 0)/mib, node, r.keeps)}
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

// mirrored tells whether node's target has its git mirror on, which a workspace is filled from.
func (m measured) mirrored(node nodescontrol.Node) bool {
	id := node.ID
	if u := parseUUID(id); u != nil {
		id = u.String()
	}
	return slices.ContainsFunc(m.targets, func(t TargetReserve) bool { return (t.ID == id || t.Name == node.Target) && t.GitMirror })
}
