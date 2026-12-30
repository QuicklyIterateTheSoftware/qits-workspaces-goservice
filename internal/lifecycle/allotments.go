package lifecycle

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The memory percentages of nodes-control (qits-5808; nodes-control-goservice docs/contract.md section 14.11). On a node
// where an admin has switched them on, nodes-control decides what this service may use, and its own row there says how much
// that is. The split of capacity.go is for the other nodes, and for a nodes-control from before the percentages.
//
//	a workspace       never goes past the percentage
//	a job             may, while memory is free: the containers that prepare, fill and clean
//	a refused start   waits by itself, also that of a new workspace, and asks again with the same container id
//
// Refused for the memory of the node, this service has its turn there for as long as it asks again within 3 minutes: other
// services that have used up their percentage get no new container meanwhile. So the start is asked for again although the node is still
// too full. Refused for the percentage, no asking helps: the start waits until the row leaves enough.

const (
	// keepTurn is the time between two tries of a start that waits for the memory of a node. With the time between two passes
	// and that of the try it stays below the 3 minutes of nodes-control.
	keepTurn = 2 * time.Minute
	// turnFor is how long nodes-control keeps a turn: afterwards the id of a refused job is no use any more.
	turnFor = 3 * time.Minute
	// readyFor is how long a workspace that was made ready on a node, and then refused there, is not made ready again. Then it is,
	// but only after its container was asked for: making it ready may take longer than the turn is kept.
	readyFor = time.Hour
	// codeTooLarge starts a runtime error: the requests on the node are together too large, which asking again does not change.
	codeTooLarge = "WORKSPACE_REQUEST_TOO_LARGE"
)

// By these the issue of a desk finds in a reason what helps (memoryAdvice).
const noPercentage = "the workspaces have no percentage of the memory of node "

var (
	// nodeIsWhy finds the node in reasonOn.
	nodeIsWhy = regexp.MustCompile(`node (\S+) is the reason`)
	// countedByShare finds what was asked for, what the percentage is (share.room), and what the node has without the other
	// workspaces, which is empty when nodes-control does not tell enough.
	countedByShare = regexp.MustCompile(`(\d+) MiB were asked for.* which is (\d+) MiB,(?:.* and (\d+) MiB without them)?`)
)

// share is what this service has of a node whose percentages apply.
type share struct {
	// row is nil when it has neither a percentage nor a container there: then it gets nothing.
	row *nodescontrol.ServiceMemory
	// ownMb is what the container that a start replaces takes of the row's UsedMb.
	ownMb int64
}

// readShares reads this service's row on each node whose percentages apply. A nodes-control from before them has no such node.
func (m *measured) readShares(ctx context.Context, s *Service) error {
	for _, n := range m.known {
		if !n.AllotmentsApply {
			continue
		}
		rows, err := s.Containers.ListAllotments(ctx, n.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(rows, func(r nodescontrol.ServiceMemory) bool { return !r.Applies }) {
			continue // switched off since: the numbers are the free memory now, and the split keeps the releases' part
		}
		mine := share{}
		if i := slices.IndexFunc(rows, func(r nodescontrol.ServiceMemory) bool { return r.Service == s.Subject }); i >= 0 {
			mine.row = &rows[i]
		}
		m.shares[n.Target] = mine
	}
	return nil
}

// applies tells whether the percentages of node decide what this service gets there.
func (m measured) applies(node string) bool { _, on := m.shares[node]; return on }

// room is what a workspace may take of node name, which can take containers, by this service's row there.
func (h share) room(name string, res nodescontrol.Resources) nodeRoom {
	r := nodeRoom{}
	if res.ContainerMemory != nil {
		r.free = res.ContainerMemory.FreeBytes
	}
	room, left := int64(0), int64(0)
	r.room, r.left = &room, &left
	switch {
	case h.row == nil || h.row.AllottedMb == nil:
		r.keeps = noPercentage + name + ", so they get nothing there"
		return r
	case h.row.NewPermanentMb == nil:
		return nodeRoom{unfit: "node " + name + " takes no container now"}
	}
	left = (*h.row.AllottedMb - h.row.UsedMb + h.ownMb) * mib
	room = max(min(left, (*h.row.NewPermanentMb+h.ownMb)*mib), 0)
	if res.ContainerMemory == nil {
		r.free = room
	}
	percent := 0
	if h.row.Percent != nil {
		percent = *h.row.Percent
	}
	others := h.row.UsedMb - h.ownMb
	r.keeps = fmt.Sprintf("the percentage of the workspaces there is %d %%, which is %d MiB, and their other containers have %d MiB of it; "+
		"the node has %d MiB free", percent, *h.row.AllottedMb, others, max(r.free, 0)/mib)
	// Only for people: of a node that gave away more than it has, stopping the others first makes up for what is missing.
	if balance, ok := res.ContainerMemory.Balance(); ok {
		onNode := balance>>20 + h.ownMb // rounded down, also below 0
		if room < left {
			onNode = min(onNode, room/mib)
		}
		r.keeps += fmt.Sprintf(", and %d MiB without them", max(onNode+others, 0))
	}
	return r
}

// reasonOn says for people why a node whose percentages apply has no room.
func reasonOn(name string, byAllotment bool) string {
	if byAllotment {
		return "The percentage of the workspaces on node " + name + " is the reason, not its memory"
	}
	return "The memory of node " + name + " is the reason, not the percentage of the workspaces"
}

// noRoomByShare is noRoomOn of a node whose percentages apply. FreeMemoryNeededMb is there when the memory of the node is the
// reason, as in a refusal of nodes-control.
func (r nodeRoom) noRoomByShare(name string, size int64) *nodescontrol.Problem {
	reason := r.forOthers(size)
	p := &nodescontrol.Problem{Status: http.StatusConflict, Code: nodescontrol.CodeNoSpace, OthersFirst: r.claim.who != ""}
	// With all that the others need on top, nodes-control grants it only when all of them fit (precedence.go).
	if all := size + r.claim.whole(); *r.left >= all {
		p.TurnMb = all / mib
	}
	if reason == "" {
		p.ByAllotment = *r.left < size
		reason = reasonOn(name, p.ByAllotment)
		if !p.ByAllotment {
			needed := size / mib
			p.FreeMemoryNeededMb = &needed
		}
	}
	p.Message = fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB for the workspaces. %s: %s",
		size/mib, max(*r.room, 0)/mib, reason, r.keeps)
	return p
}

// toldByShare is a refusal for memory as people read it on a node whose percentages apply: it says what the reason is. counted is
// that of this service before it asked, nil when it had none: for the same reason it is told instead, as it has the numbers.
func toldByShare(p *nodescontrol.Problem, node string, counted *nodescontrol.Problem) *nodescontrol.Problem {
	if p.OthersFirst {
		return p // it says so
	}
	t := *p
	t.ByAllotment = t.FreeMemoryNeededMb == nil
	if counted != nil && !counted.OthersFirst && counted.ByAllotment == t.ByAllotment {
		t.Message = counted.Message
		return &t
	}
	t.Message = strings.TrimSuffix(t.Message, ".") + ". " + reasonOn(node, t.ByAllotment)
	return &t
}

// roomFirst puts the nodes whose percentages apply and that leave no room for size bytes behind the others: they are asked all
// the same, for the turn there, but only when no other one takes the workspace. The one with the most room is the first of them: only
// one is asked, and there its memory is kept (readFirst).
func (m measured) roomFirst(s *Service, cands []candidate, size int64) []candidate {
	var first, last []candidate
	for _, c := range cands {
		if m.applies(c.node.Target) && noRoomOn(m, s, c.node.Target, size) != nil {
			last = append(last, c)
		} else {
			first = append(first, c)
		}
	}
	slices.SortStableFunc(last, func(a, b candidate) int {
		return cmp.Compare(m.besideDesks(s, b.node.Target), m.besideDesks(s, a.node.Target))
	})
	return append(first, last...)
}

// --- a start that was refused where the percentages apply ------------------------------------------

// turn is what this process keeps of such a start while it waits. A process that does not have it asks at once.
type turn struct {
	// asked is when nodes-control refused it last.
	asked time.Time
	// ready is where the workspace was made ready, and when: the next try asks for its container alone.
	ready map[readiness]time.Time
}

// readiness is what a workspace was made ready with: with anything else it is made ready again.
type readiness struct {
	node, image, directory string
	dirs                   nodeDirectories
}

func (s *Service) turnOf(rowID int64, change func(t *turn)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turns[rowID]
	if t == nil {
		t = &turn{ready: map[readiness]time.Time{}}
		s.turns[rowID] = t
	}
	change(t)
}

func (s *Service) forgetTurn(rowID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.turns, rowID)
}

func (s *Service) noteAsked(rowID int64) {
	now := s.now()
	s.turnOf(rowID, func(t *turn) { t.asked = now })
}

func (s *Service) noteReady(rowID int64, r readiness) {
	now := s.now()
	s.turnOf(rowID, func(t *turn) { t.ready[r] = now })
}

// askedSince tells whether nodes-control refused the row's start within the time d.
func (s *Service) askedSince(rowID int64, d time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turns[rowID]
	return t != nil && s.now().Before(t.asked.Add(d))
}

func (s *Service) forgetReady(rowID int64, r readiness) {
	s.turnOf(rowID, func(t *turn) { delete(t.ready, r) })
}

// isReady tells whether the workspace was made ready like r, and with again that this is so long ago that it has to be done again
// when its container is refused. A directory that was filled then has to be there still: the end of a placement ends it.
func (s *Service) isReady(ctx context.Context, rowID int64, r readiness, filled bool) (ready, again bool) {
	s.mu.Lock()
	if t := s.turns[rowID]; t != nil {
		var at time.Time
		if at, ready = t.ready[r]; ready {
			old := !s.now().Before(at.Add(readyFor))
			// Without a turn to keep, it is made ready before.
			ready, again = !old || s.now().Before(t.asked.Add(turnFor)), old
		}
	}
	s.mu.Unlock()
	if !ready || !filled {
		return ready, again
	}
	open, err := s.q.IsWorkspaceBeingFilled(ctx, rowID)
	return err == nil && open, again
}

// pausedStart is why a waiting start is not tried again yet, "" when it can be: whoever asks, there is a pause between two
// tries on a node whose percentages apply.
func (s *Service) pausedStart(row store.Workspace) string {
	if !WaitIsRefused(row) || !s.askedSince(row.ID, waitingRetry) {
		return ""
	}
	return *row.RuntimeError
}

// --- the ids of refused jobs -----------------------------------------------------------------------

// refusedJob is the id that a job was refused with.
type refusedJob struct {
	id string
	at time.Time
}

func jobKey(r nodescontrol.Request) string { return r.Node + " " + r.Reference }

// jobID is the id for a job: that of the same one when it was refused lately, as the turn goes by the id, else a new one.
func (s *Service) jobID(r nodescontrol.Request) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.refusedJobs[jobKey(r)]
	delete(s.refusedJobs, jobKey(r))
	if s.now().Before(last.at.Add(turnFor)) {
		return last.id
	}
	return uuid.NewString()
}

// jobRefused keeps the id when err is a refusal for memory: there is no container with it then.
func (s *Service) jobRefused(r nodescontrol.Request, id string, err error) {
	if !nodescontrol.Is(err, nodescontrol.CodeNoSpace) {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, j := range s.refusedJobs {
		if !now.Before(j.at.Add(turnFor)) {
			delete(s.refusedJobs, k)
		}
	}
	s.refusedJobs[jobKey(r)] = refusedJob{id: id, at: now}
}

// tooLarge is the runtime error of a start whose request nodes-control will not take as it is.
func tooLarge(node string, p *nodescontrol.Problem) string {
	return codeTooLarge + ": node " + node + " does not take the workspace, and asking again does not help: " + cmp.Or(p.Message, p.Code)
}
