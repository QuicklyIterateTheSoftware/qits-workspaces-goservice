package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The starts that wait (qits-5432). nodes-control answers a giving-up before the node has ended the
// container, which counts for its whole memory until then (takesMemory). So on a full node a recreate, or
// a start right after a delete-container, would be refused for the memory of the workspace's own old
// container. Such a start waits: the request answers at once, and StartWaiting carries it out.
//
// A start waits on its row alone, so a restart of this service does not lose it: the row is STOPPED with
// no lease, queued_at says since when, and runtime_error for what. Whatever stops, deletes or resolves the
// workspace clears queued_at, and so does the start that got its container. The version before reads such a
// row as a STOPPED one with a reason.

const (
	// oldContainerWait is how long a start waits for the workspace's old container to end. Then it is
	// tried all the same, with that container's memory still counted.
	oldContainerWait = 2 * time.Minute
	// waitingPoll is the time between two passes while a start waits for an old container.
	waitingPoll = 2 * time.Second
	// waitingRetry is the time between two tries of one waiting start, and between two texts of why it waits.
	waitingRetry = time.Minute
	// startsByItself ends the reason of a waiting start that was refused.
	startsByItself = "; it starts by itself once a node has room"
	// startsByShare ends it when the percentage of the workspaces is the reason on every node (allotments.go).
	startsByShare = "; it starts by itself once the workspaces may use enough memory there again"
	// triedByItself ends it when a node with room could not fill the workspace (directories.go).
	triedByItself = "; it is tried again by itself"
	// serviceStopped is why a start ended that the end of this process cut short.
	serviceStopped = "qits-workspaces was stopped during the start"
)

// waitsToStart tells whether a start of the row waits.
func waitsToStart(w store.Workspace) bool {
	return w.Status == apigen.WorkspaceStatusActive.String() && !w.Standby && !isLocalAdhoc(w) && w.LeaseID == nil && w.QueuedAt != nil && !live(w.RuntimeStatus)
}

// waitingText begins what a row says whose start was not refused yet.
const waitingText = "waiting to start"

// WaitIsRefused tells whether the waiting start of the row was tried and refused: it goes on waiting, for as
// long as no node takes it.
func WaitIsRefused(w store.Workspace) bool {
	return waitsToStart(w) && w.CommissionedTokenID == nil && w.RuntimeError != nil && !strings.HasPrefix(*w.RuntimeError, waitingText)
}

// setWaiting makes a start of the row wait, from now unless it waits already.
func (s *Service) setWaiting(w *store.Workspace, since *time.Time, why string) {
	if since == nil {
		now := s.now().UTC()
		since = &now
	}
	w.RuntimeStatus, w.QueuedAt, w.RuntimeError = apigen.WorkspaceRuntimeStatusStopped.String(), since, truncated(why)
}

// waitingFor is what a row says that waits for its old container on node, "" when that is not known.
func waitingFor(node string) string {
	if node == "" {
		return waitingText
	}
	return waitingText + ": its old container on node " + node + " is still ending"
}

// oldContainer is a container of the row that was given up and may still run, nil when there is none.
func oldContainer(listed []nodescontrol.Container, row store.Workspace) *nodescontrol.Container {
	i := slices.IndexFunc(listed, func(c nodescontrol.Container) bool {
		return c.Consumer == Consumer && deref(c.Reference) == workKey(row.ID) && c.State == nodescontrol.StateEnding && takesMemory(c) &&
			(row.ContainerID == nil || c.ID != row.ContainerID.String())
	})
	if i < 0 {
		return nil
	}
	return &listed[i]
}

// waitForOld makes a start of the row wait while its old container may still run, and answers the process
// that narrates it. waits is false when the start can be tried now.
func (s *Service) waitForOld(ctx context.Context, row store.Workspace) (process string, waits bool, err error) {
	if s.Containers == nil || isLocalAdhoc(row) || row.LeaseID != nil || live(row.RuntimeStatus) {
		return "", false, nil
	}
	if waitsToStart(row) && row.CommissionedTokenID != nil {
		return s.joinWaiting(row), true, nil // it is being tried
	}
	listed, err := s.Containers.ListContainers(ctx, Consumer)
	if err != nil {
		return "", false, nil // the start asks nodes-control again, and says why it cannot be
	}
	old := oldContainer(listed, row)
	if old == nil || waitsToStart(row) && s.waitedEnough(row) {
		return "", false, nil
	}
	if !waitsToStart(row) {
		written := false
		err := s.tx(ctx, func(q *store.Queries) error {
			w, err := q.LockWorkspace(ctx, row.ID)
			if err != nil {
				return err
			}
			// Another start has it, or it was closed: the start finds out itself.
			if w.Status != apigen.WorkspaceStatusActive.String() || live(w.RuntimeStatus) || startHolds(w) {
				return nil
			}
			s.setWaiting(&w, w.QueuedAt, waitingFor(old.Node.Target))
			row, written = w, true
			_, err = q.UpdateWorkspace(ctx, updateOf(w))
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		if err != nil || !written {
			return "", false, err
		}
		s.log().Info("a workspace's start waits for its old container to end", "workspace", row.ID, "container", old.ID, "node", old.Node.Target)
		s.changedHint(row.Repository().Key(), row.ID)
	}
	return s.joinWaiting(row), true, nil
}

func (s *Service) waitedEnough(row store.Workspace) bool {
	return !s.now().Before(row.QueuedAt.Add(oldContainerWait))
}

// joinWaiting answers the process that narrates the row's waiting start, a new one when none is open, and
// has the pass look at it now. One that is being tried has its own.
func (s *Service) joinWaiting(row store.Workspace) string {
	if p := s.placingNow(row); p != nil {
		return s.joinPlacing(row, p, true)
	}
	s.mu.Lock()
	delete(s.retryWaiting, row.ID)
	s.mu.Unlock()
	defer s.wakeWaiting()
	if p := s.waitingProcess(row.ID); p != nil {
		return p.ID
	}
	p := s.Processes.Begin(row.ID)
	p.OpenSegment(segQueued)
	p.AppendLine(segQueued, upperFirst(cmp.Or(deref(row.RuntimeError), waitingFor("")))+".")
	s.mu.Lock()
	s.waiting[row.ID] = p
	s.mu.Unlock()
	return p.ID
}

// waitingProcess is the open process of the row's waiting start, nil when there is none.
func (s *Service) waitingProcess(rowID int64) *Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.waiting[rowID]
	if p != nil {
		if done, _ := p.Done(); done {
			delete(s.waiting, rowID)
			return nil
		}
	}
	return p
}

// beginProcess is the process that narrates a start of the row: that of its waiting start, else a new one.
func (s *Service) beginProcess(rowID int64) *Process {
	p := s.waitingProcess(rowID)
	if p == nil {
		return s.Processes.Begin(rowID)
	}
	s.mu.Lock()
	delete(s.waiting, rowID)
	s.mu.Unlock()
	return p
}

func (s *Service) wakeWaiting() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// runWaiting runs StartWaiting until ctx ends: every ContainerReconcile, sooner while a start waits for an
// old container, and at once when one begins to wait.
func (s *Service) runWaiting(ctx context.Context) {
	for ctx.Err() == nil {
		next := s.Settings.ContainerReconcile
		if s.StartWaiting(ctx) {
			next = min(next, waitingPoll)
		}
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-t.C:
		}
		t.Stop()
	}
}

// StartWaiting is one pass over the starts that wait, those of the project workspaces first and then the longest: each is tried once the row's old
// container has ended, or after oldContainerWait, and a node has room. One that is refused goes on waiting,
// and its row says why; one that fails is FAILED, as any start. It answers whether one still waits for an
// old container.
func (s *Service) StartWaiting(ctx context.Context) bool {
	if s.Containers == nil || ctx.Err() != nil {
		return false
	}
	rows, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.log().Warn("could not read the workspaces whose start waits", "error", err)
		return false
	}
	rows = slices.DeleteFunc(rows, func(w store.Workspace) bool { return !waitsToStart(w) })
	s.forgetWaited(rows)
	if len(rows) == 0 {
		return false
	}
	slices.SortStableFunc(rows, longestWaiting)
	forOld := false
	for _, row := range rows {
		// Each on its own list: a start before it takes minutes.
		listed, err := s.Containers.ListContainers(ctx, Consumer)
		if err != nil {
			s.log().Debug("could not list this service's containers; the waiting starts are tried on the next pass", "error", err)
			return forOld
		}
		forOld = s.tryWaiting(ctx, row.ID, listed) || forOld
	}
	return forOld
}

// tryWaiting tries the row's waiting start, and answers whether it waits for its old container.
func (s *Service) tryWaiting(ctx context.Context, rowID int64, listed []nodescontrol.Container) bool {
	row, err := s.q.GetWorkspace(ctx, rowID)
	// With a token it is being tried, by this process or another; endDeadStarts takes a dead try's away.
	if err != nil || !waitsToStart(row) || row.CommissionedTokenID != nil {
		return false
	}
	old := oldContainer(listed, row)
	if old != nil && !s.waitedEnough(row) {
		s.sayWaiting(ctx, row, waitingFor(old.Node.Target))
		return true
	}
	now := s.now()
	s.mu.Lock()
	early := now.Before(s.retryWaiting[row.ID])
	s.mu.Unlock()
	if early || s.askedSince(row.ID, waitingRetry) {
		return false
	}
	why, suffix, turn, err := s.noRoomFor(ctx, row)
	if err != nil {
		s.log().Debug("could not tell whether a node has room for a waiting start; the next pass asks again", "workspace", row.ID, "error", err)
		return false
	}
	if turn && !s.askedSince(row.ID, keepTurn) {
		why = "" // asked again although there is no room, which keeps the turn
	}
	if why != "" {
		if cands, _, candErr := s.candidates(ctx, row); candErr == nil && !strings.Contains(why, "is in maintenance") {
			for _, c := range cands {
				s.preemptStandbyOnNode(ctx, c.node.Target, "waiting start for workspace "+row.WorkspaceID)
			}
		}
		if old != nil {
			why += "; its old container on node " + old.Node.Target + " has not ended yet"
		}
		s.sayRefused(ctx, row, why+suffix, now)
		return false
	}
	s.mu.Lock()
	s.retryWaiting[row.ID] = now.Add(waitingRetry)
	s.mu.Unlock()
	if _, err := s.beginStart(ctx, row, s.waitingProcess(row.ID) != nil); err != nil {
		s.log().Info("a workspace's waiting start did not succeed", "workspace", row.ID, "error", err)
	}
	return false
}

// noRoomFor says why no node can take the row's container now and what the start waits on, "" when one
// may take it. turn tells whether the start waits for the memory of a node whose
// percentages apply: asking there keeps the turn.
func (s *Service) noRoomFor(ctx context.Context, row store.Workspace) (why, suffix string, turn bool, err error) {
	if isLocalAdhoc(row) || s.Containers == nil {
		return "", "", false, nil
	}
	cands, unknown, err := s.candidates(ctx, row)
	if err != nil {
		return "", "", false, err
	}
	room, err := s.measure(ctx, &row)
	if err != nil {
		return "", "", false, err
	}
	memoryMb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return "", "", false, err
	}
	var refusals []*nodescontrol.Problem
	for _, c := range cands {
		p := noRoomOn(room, s, c.node.Target, int64(memoryMb)*mib)
		waits := p != nil && p.TurnMb > 0
		if p == nil || waits {
			if q := s.whyNotFilled(room, c.node); q != nil && s.isFilled(ctx, row) {
				p, waits = q, false
			}
		}
		if p == nil {
			return "", "", false, nil
		}
		turn = turn || waits
		refusals = append(refusals, p)
	}
	return whyNoNode(refusals, unknown), waitsOn(refusals), turn, nil
}

// sayRefused writes why a waiting start finds no room, at most once per waitingRetry since the figures in it
// move all the time, and ends the process that narrates it.
func (s *Service) sayRefused(ctx context.Context, row store.Workspace, why string, now time.Time) {
	s.mu.Lock()
	early := now.Before(s.saidWaiting[row.ID])
	s.mu.Unlock()
	if said := deref(row.RuntimeError); !early || !strings.HasSuffix(said, startsByItself) && !strings.HasSuffix(said, triedByItself) &&
		!strings.HasSuffix(said, startsByShare) {
		if !s.sayWaiting(ctx, row, why) {
			return
		}
		s.mu.Lock()
		s.saidWaiting[row.ID] = now.Add(waitingRetry)
		s.mu.Unlock()
	}
	if s.waitingProcess(row.ID) != nil {
		s.beginProcess(row.ID).FailProvision(why)
	}
}

// sayWaiting writes why the row's start waits, and answers whether the row says so now: a row whose start
// does not wait any more, or is being tried, is left alone.
func (s *Service) sayWaiting(ctx context.Context, row store.Workspace, why string) bool {
	if deref(row.RuntimeError) == truncate(why) {
		return true
	}
	written := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if err != nil || !waitsToStart(w) || w.CommissionedTokenID != nil {
			return err
		}
		w.RuntimeError, written = truncated(why), true
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		s.log().Warn("could not write why a workspace's start waits; the next pass does", "workspace", row.ID, "error", err)
		return false
	}
	if written {
		s.log().Info("a workspace's start waits", "workspace", row.ID, "why", why)
		s.changedHint(row.Repository().Key(), row.ID)
	}
	return written
}

// forgetWaited drops what is held in memory of the starts that do not wait any more.
func (s *Service) forgetWaited(rows []store.Workspace) {
	still := map[int64]bool{}
	for _, w := range rows {
		still[w.ID] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, held := range []map[int64]time.Time{s.retryWaiting, s.saidWaiting} {
		for id := range held {
			if !still[id] {
				delete(held, id)
			}
		}
	}
	for id := range s.turns {
		if !still[id] && s.placing[id] == nil {
			delete(s.turns, id)
		}
	}
}
