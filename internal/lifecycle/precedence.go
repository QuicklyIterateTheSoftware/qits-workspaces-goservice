package lifecycle

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Who comes first for the memory of a node (qits-5823). It is read from the rows and the containers, so it holds for every
// process of this service, and every start asks for it again under the lock of the node (placeOn).
//
//	a project workspace    the desk's, on every node: while it is wanted and has no container that runs, however that came,
//	                       its memory is kept for it on the nodes that it may go to
//	the longest waiting    where the percentages apply: of the waiting starts that can fit there at all, the first one has its
//	                       memory kept
//
// Any other start gets what is beside that. Without such room it does not ask nodes-control either, not even for the turn:
// it could be granted what becomes free in that moment.

// claim is what is kept on a node for those that come before a start.
type claim struct {
	// desk: a project workspace without a container may go there. desks is what it still needs, 0 while its old container has it.
	desk  bool
	desks int64
	// running is the memory of the project workspaces that have their container there.
	running int64
	// first is what the longest waiting start still needs.
	first int64
	// who is it for, "" when nothing is claimed.
	who string
}

func (c claim) kept() int64 { return c.desks + c.first }

// readClaims reads what others may claim before the start of row, nil for a new workspace. A project workspace waits for nobody.
func (m *measured) readClaims(ctx context.Context, s *Service, row *store.Workspace, containers []nodescontrol.Container) error {
	if row != nil && row.ProjectAgents {
		return nil
	}
	// After the containers: a row that lost its container since is still read as wanted.
	desks, err := s.q.ListWantedProjectWorkspaces(ctx)
	if err != nil {
		return err
	}
	size := int64(s.Settings.ProjectContainerMemoryMb) * mib
	for _, d := range desks {
		if node, runs := runsOn(containers, d); runs {
			c := m.claims[node]
			c.running += size
			m.claims[node] = c
			continue
		}
		nodes, err := s.mayGoTo(ctx, d)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			c := m.claims[n.Target]
			c.desk, c.who = true, "the project workspace "+d.WorkspaceID
			c.desks += max(size-heldBy(containers, d, n.Target), 0)
			m.claims[n.Target] = c
		}
	}
	return m.readFirst(ctx, s, row, containers)
}

// readFirst finds the longest waiting start on each node whose percentages apply. One that can never fit there is passed over, so
// that it blocks nobody.
func (m *measured) readFirst(ctx context.Context, s *Service, row *store.Workspace, containers []nodescontrol.Container) error {
	if len(m.shares) == 0 {
		return nil
	}
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		return err
	}
	slots = slices.DeleteFunc(slots, func(w store.Workspace) bool { return !waitsToStart(w) || w.ProjectAgents })
	slices.SortStableFunc(slots, longestWaiting)
	taken := map[string]bool{}
	for _, w := range slots {
		if len(taken) == len(m.shares) {
			return nil
		}
		nodes, err := s.mayGoTo(ctx, w)
		if err != nil {
			return err
		}
		mb, err := s.containerMemoryMb(ctx, w)
		if err != nil {
			return err
		}
		size := int64(mb) * mib
		for _, n := range nodes {
			if taken[n.Target] || !m.canEverFit(n.Target, size) || s.whyNotFilled(*m, n) != nil && s.isFilled(ctx, w) {
				continue
			}
			taken[n.Target] = true
			if row != nil && w.ID == row.ID {
				continue
			}
			c := m.claims[n.Target]
			c.first = max(size-heldBy(containers, w, n.Target), 0)
			c.who = cmp.Or(c.who, "the workspace "+w.WorkspaceID+", which has waited longest")
			m.claims[n.Target] = c
		}
	}
	return nil
}

// canEverFit tells whether size bytes fit on node into the percentage of the workspaces beside the project workspaces, which are
// always there.
func (m measured) canEverFit(node string, size int64) bool {
	mine, on := m.shares[node]
	c := m.claims[node]
	return on && mine.row != nil && mine.row.AllottedMb != nil && *mine.row.AllottedMb*mib-c.running-c.desks >= size
}

// longestWaiting orders waiting starts, the project workspaces before all others.
func longestWaiting(a, b store.Workspace) int {
	if a.ProjectAgents != b.ProjectAgents {
		if a.ProjectAgents {
			return -1
		}
		return 1
	}
	return cmp.Or(a.QueuedAt.Compare(*b.QueuedAt), cmp.Compare(a.ID, b.ID))
}

// mayGoTo are the nodes that the row's next container may be requested on, none for one that goes to a lease.
func (s *Service) mayGoTo(ctx context.Context, row store.Workspace) ([]nodescontrol.Node, error) {
	if nodes, err := s.onNodes(ctx, row); err != nil || !nodes {
		return nil, err
	}
	cands, _, err := s.candidates(ctx, row)
	nodes := make([]nodescontrol.Node, 0, len(cands))
	for _, c := range cands {
		nodes = append(nodes, c.node)
	}
	return nodes, err
}

// runsOn is the node where the row has a container that runs, or will, and keeps its memory.
func runsOn(containers []nodescontrol.Container, row store.Workspace) (string, bool) {
	i := slices.IndexFunc(containers, func(c nodescontrol.Container) bool {
		return c.Consumer == Consumer && deref(c.Reference) == workKey(row.ID) && c.Wanted == "running" && takesMemory(c)
	})
	if i < 0 {
		return "", false
	}
	return containers[i].Node.Target, true
}

// heldBy is the memory that containers of the row still take on node.
func heldBy(containers []nodescontrol.Container, row store.Workspace, node string) (held int64) {
	for _, c := range containers {
		if c.Consumer == Consumer && deref(c.Reference) == workKey(row.ID) && c.Node.Target == node && takesMemory(c) {
			held += int64(c.MemoryMb) * mib
		}
	}
	return held
}

// beside is the room r on a node without what is kept there for others.
func (r nodeRoom) beside(c claim) nodeRoom {
	r.claim = c
	if r.room == nil || c.who == "" {
		return r
	}
	room := *r.room - c.kept()
	r.room = &room
	if c.kept() > 0 {
		r.keeps = joined(r.keeps, fmt.Sprintf("%d MiB of it are kept for %s", c.kept()/mib, c.who))
	}
	return r
}

func joined(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// comesFirst marks the refusal p of a node on which another one comes first: nodes-control is not asked then. The message says so
// when that is the reason, and not the node.
func (r nodeRoom) comesFirst(p *nodescontrol.Problem, size int64) *nodescontrol.Problem {
	if r.claim.who == "" {
		return p
	}
	p.OthersFirst = true
	if r.room != nil && *r.room+r.claim.kept() >= size {
		p.ByAllotment, p.FreeMemoryNeededMb = false, nil
		p.Message += ". What is free there goes to " + r.claim.who + " first"
	}
	return p
}

// lockedNode runs fn under the lock of node, as placeOn does, so that it does not fall between the measurement and the request of
// another start.
func (s *Service) lockedNode(ctx context.Context, node string, fn func(q *store.Queries) error) error {
	s.placeLock.Lock()
	defer s.placeLock.Unlock()
	return s.tx(ctx, func(q *store.Queries) error {
		if err := q.LockNodePlacement(ctx, node); err != nil {
			return err
		}
		return fn(q)
	})
}

// ending makes a call that ends the row's container. That of a project workspace is made under the node's lock: from then on its
// memory is kept for the next one.
func (s *Service) ending(ctx context.Context, row store.Workspace, call func() error) error {
	if !row.ProjectAgents || row.Node == nil {
		return call()
	}
	return s.lockedNode(ctx, *row.Node, func(*store.Queries) error { return call() })
}

// startAgain has nodes-control start the gone container c of the row again, unless another one comes first for the memory.
func (s *Service) startAgain(ctx context.Context, row store.Workspace, c nodescontrol.Container) (got nodescontrol.Container, err error) {
	var refused *nodescontrol.Problem
	err = s.lockedNode(ctx, c.Node.Target, func(*store.Queries) error {
		room, err := s.measure(ctx, &row)
		if err != nil {
			return err
		}
		if p := noRoomOn(room, s, c.Node.Target, int64(c.MemoryMb)*mib); p != nil && p.OthersFirst {
			refused = p
			return nil
		}
		got, err = s.Containers.StartContainer(ctx, c.ID)
		return err
	})
	if err == nil && refused != nil {
		err = refused
	}
	return got, err
}

// mayApply tells whether the percentages of node apply now. When that cannot be read it says yes: a start that waits though it
// need not goes on by itself, one that does not wait is lost.
func (s *Service) mayApply(ctx context.Context, node string) bool {
	known, err := s.Containers.ListNodes(ctx)
	return err != nil || slices.ContainsFunc(known, func(n nodescontrol.Node) bool { return n.Target == node && n.AllotmentsApply })
}
