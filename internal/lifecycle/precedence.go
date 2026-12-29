package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Who comes first for the memory of a node (qits-5823). It is read from the rows and the containers, so it holds for every
// process of this service, and every start asks for it again under the lock of the node (placeOn).
//
//	a project workspace    the desk's, on every node: while it is wanted and has no container that runs, however that came,
//	                       its memory is kept for it on the nodes that it may go to. One that failed keeps it for failedKeeps
//	the longest waiting    where the percentages apply: of the waiting starts that can fit there at all, the first one has its
//	                       memory kept on one node, the one with the most room for it, until it has waited for firstKeeps
//
// Any other start gets what is beside that. Memory becomes free at any moment, also between the measurement and the request, so without
// such room it asks for so much that a grant leaves the whole of what the others need: not only what they miss now, but also what their
// old containers still have (whole). Where the percentage does not allow that, it does not ask. With such room it asks for its own size:
// that was free beside the others already. The containers are read after the rooms for that (measure), so an old container that ends in
// between makes the room too small and never too large. What no measurement shows, a desk that
// goes just then, is looked for after the grant (takenBack).

const (
	// failedKeeps is how long a project workspace that failed keeps its memory. Then somebody is told (deskwaits.go).
	failedKeeps = 15 * time.Minute
	// firstKeeps is how long a waiting start holds back others, from its queued_at on. Then it only waits.
	firstKeeps = time.Hour
)

// claim is what is kept on a node for those that come before a start.
type claim struct {
	// desks is what the project workspaces without a container that may go there still need, desksOld what their old containers have of it.
	desks, desksOld int64
	// running is the memory of the project workspaces that have their container there.
	running int64
	// first and firstOld are the same of the longest waiting start.
	first, firstOld int64
	// who is it for, "" when nothing is claimed.
	who string
}

func (c claim) kept() int64 { return c.desks + c.first }

// whole is what they need in all.
func (c claim) whole() int64 { return c.kept() + c.desksOld + c.firstOld }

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
		if over, err := s.failedTooLong(ctx, d); err != nil {
			return err
		} else if over {
			continue
		}
		nodes, err := s.mayGoTo(ctx, d)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			c := m.claims[n.Target]
			old := min(heldBy(containers, d, n.Target), size)
			c.who = "the project workspace " + d.WorkspaceID
			c.desks += size - old
			c.desksOld += old
			m.claims[n.Target] = c
		}
	}
	return m.readFirst(ctx, s, row, containers)
}

// failedTooLong tells whether the project workspace d is FAILED and does not keep its memory any more. When it is started again and
// then waits for memory, it comes first again; when it fails again, the time goes on from the first failure.
func (s *Service) failedTooLong(ctx context.Context, d store.Workspace) (bool, error) {
	if d.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
		return false, nil
	}
	since, err := s.q.FindDeskFailure(ctx, d.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // it failed just now
	}
	return err == nil && !s.now().Before(since.Add(failedKeeps)), err
}

// readFirst finds what the starts that have waited longer than row keep: each on one node whose percentages apply, and a node keeps
// for one. One that can never fit there is passed over, so that it blocks nobody.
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
		if row != nil && w.ID == row.ID || len(taken) == len(m.shares) {
			return nil
		}
		if !s.now().Before(w.QueuedAt.Add(firstKeeps)) {
			continue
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
		on, most := "", int64(-1)
		for _, n := range nodes {
			if taken[n.Target] || !m.canEverFit(n.Target, size) || s.whyNotFilled(*m, n) != nil && s.isFilled(ctx, w) {
				continue
			}
			if room := m.besideDesks(s, n.Target); room > most {
				on, most = n.Target, room
			}
		}
		if on == "" {
			continue
		}
		taken[on] = true
		c := m.claims[on]
		c.firstOld = min(heldBy(containers, w, on), size)
		c.first = size - c.firstOld
		c.who = cmp.Or(c.who, "the workspace "+w.WorkspaceID+", which has waited longest")
		m.claims[on] = c
	}
	return nil
}

// besideDesks is the room on node that the project workspaces leave, -1 when it takes nothing now.
func (m measured) besideDesks(s *Service, node string) int64 {
	r := m.whole(s, node)
	if r.room == nil {
		return -1
	}
	return max(*r.room-m.claims[node].desks, 0)
}

// canEverFit tells whether size bytes fit on node into the percentage of the workspaces beside the project workspaces, which are
// always there.
func (m measured) canEverFit(node string, size int64) bool {
	mine, on := m.shares[node]
	c := m.claims[node]
	return on && mine.row != nil && mine.row.AllottedMb != nil && *mine.row.AllottedMb*mib-c.running-c.desks-c.desksOld >= size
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

// forOthers says for people who gets what is free, when size bytes would fit but for them; "" else.
func (r nodeRoom) forOthers(size int64) string {
	if r.claim.who == "" || r.room == nil || *r.room+r.claim.kept() < size {
		return ""
	}
	return "What is free there goes first to " + r.claim.who
}

// forTheDesk tells whether size bytes would fit but for a project workspace, now or once its old container has ended.
func (r nodeRoom) forTheDesk(size int64) bool {
	return r.room != nil && *r.room+r.claim.kept()+r.claim.desksOld >= size && *r.room+r.claim.first < size
}

func (r nodeRoom) fits(size int64) bool { return r.room != nil && *r.room >= size }

// takenBack stops the row's container on node again, under the node's lock, when it was granted size bytes that a project workspace needs:
// that one went, or the node came back, between the measurement and the request. nil when it may stay.
func (s *Service) takenBack(ctx context.Context, row store.Workspace, node string, size int64) (*nodescontrol.Problem, error) {
	room, err := s.measure(ctx, &row)
	if err != nil || !room.room(s, node).forTheDesk(size) {
		return nil, err
	}
	s.log().Info("a workspace's container was granted the memory of a project workspace; it is stopped", "workspace", row.ID, "node", node)
	_, err = s.Containers.StopContainer(ctx, row.ContainerID.String())
	return noRoomOn(room, s, node, size), err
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

// startAgain has nodes-control start the gone container c of the row again. Only what is kept for a project workspace is a reason not
// to ask: the row had its memory before, so nothing else is counted against it here. When it got the memory, or its answer was lost,
// and nobody can tell whether a project workspace needs it, that is a refusal too: the row then waits, and the watch stops the container.
func (s *Service) startAgain(ctx context.Context, row store.Workspace, c nodescontrol.Container) (got nodescontrol.Container, err error) {
	var refused *nodescontrol.Problem
	err = s.lockedNode(ctx, c.Node.Target, func(*store.Queries) error {
		now, found, err := s.Containers.GetContainer(ctx, c.ID)
		if err != nil {
			return err
		}
		if !found {
			return errors.New("nodes-control does not know the container any more")
		}
		if now.Generation > c.Generation {
			got = now // it was started again already: by another process, or by a call whose answer was lost
			return nil
		}
		if now.State != nodescontrol.StateGone {
			return fmt.Errorf("the container is %s now", now.State)
		}
		targetMb := now.MemoryMb
		if mb, isWorker, err := s.workerWorkspaceTargetMb(ctx, row.ID); err != nil {
			return err
		} else if isWorker && mb > 0 {
			targetMb = mb
		}
		room, err := s.measure(ctx, &row)
		if err != nil {
			return err
		}
		size, free := int64(targetMb)*mib, room.room(s, c.Node.Target)
		if free.closed != nil {
			refused = free.closed // nor is its memory changed, as it would not start
			return nil
		}
		if free.forTheDesk(size) {
			refused = noRoomOn(room, s, c.Node.Target, size)
			return nil
		}
		if targetMb != now.MemoryMb {
			if _, err := s.Containers.PutContainerMemory(ctx, c.ID, targetMb); err != nil {
				return err
			}
		}
		got, err = s.Containers.StartContainer(ctx, c.ID)
		if _, no := nodescontrol.AsProblem(err); no || free.fits(size) {
			return err
		}
		// It was granted, or its answer was lost.
		p, unknown := s.takenBack(ctx, row, c.Node.Target, size)
		if p == nil && unknown != nil {
			p = &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace, OthersFirst: true,
				Message: "no space available: it could not be told whether a project workspace needs the memory (" + unknown.Error() + ")"}
		}
		refused = p
		return err
	})
	if refused != nil {
		return got, refused
	}
	return got, err
}

// mayApply tells whether the percentages of node apply now. When that cannot be read it says yes: a start that waits though it
// need not goes on by itself, one that does not wait is lost.
func (s *Service) mayApply(ctx context.Context, node string) bool {
	known, err := s.Containers.ListNodes(ctx)
	return err != nil || slices.ContainsFunc(known, func(n nodescontrol.Node) bool { return n.Target == node && n.AllotmentsApply })
}
