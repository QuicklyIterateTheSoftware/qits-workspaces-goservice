package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The daemon that connects after its start gave up waiting (qits-5438): the row is FAILED for the
// connect limit, but it keeps its container and its token, so the row goes back to PROVISIONING and
// the start ends as any other.

// noDaemonDialed begins the runtime error of a row whose daemon did not connect in time. The row's
// reason is recognised by it, so also after a restart of this service.
const noDaemonDialed = "no workspace-daemon dialed home within "

func noDaemonWithin(limit time.Duration) string {
	return fmt.Sprintf(noDaemonDialed+"%dms", limit.Milliseconds())
}

// failedToConnect: the row is FAILED for the connect limit alone, and its container may still come
// up. Without its token no daemon of it can connect any more.
func failedToConnect(w store.Workspace) bool {
	return w.Status == apigen.WorkspaceStatusActive.String() && !isLocalAdhoc(w) &&
		w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() && strings.HasPrefix(deref(w.RuntimeError), noDaemonDialed) &&
		(w.LeaseID != nil || w.ContainerID != nil) && w.CommissionedTokenID != nil
}

// lateRow is a row FAILED for the connect limit: since when, and the token of its container. The
// token of a new start, which the row holds before it is PROVISIONING, is another one.
type lateRow struct {
	token string
	since time.Time
	// started: a start of this process waited for the daemon.
	started bool
}

// noteLate keeps since when the row is FAILED for the connect limit, and whether slot, on which its
// daemon was waited for, was of a start of this process.
func (s *Service) noteLate(w store.Workspace, slot *provisionSlot) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.late[w.ID] = lateRow{token: deref(w.CommissionedTokenID), since: now, started: slot.started}
}

// lateSince is since when a daemon of the row is late; false when none is to come, or when a new start
// has the row. For a row this process did not write it begins now.
func (s *Service) lateSince(w store.Workspace) (time.Time, bool) {
	if !failedToConnect(w) {
		return time.Time{}, false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.late[w.ID]
	if !ok {
		l = lateRow{token: *w.CommissionedTokenID, since: now}
		s.late[w.ID] = l
	}
	return l.since, l.token == *w.CommissionedTokenID
}

// AwaitsLateDaemon tells whether the row's container may still be coming up, though its daemon did not
// connect in time: for LateDaemonGrace nothing automatic starts it again or moves its agents away.
func (s *Service) AwaitsLateDaemon(w store.Workspace) bool {
	if s.Settings.LateDaemonGrace <= 0 {
		return false
	}
	since, late := s.lateSince(w)
	return late && s.now().Before(since.Add(s.Settings.LateDaemonGrace))
}

// forgetLate drops what is kept of rows that are not FAILED for the connect limit any more.
func (s *Service) forgetLate(active []store.Workspace) {
	still := map[int64]bool{}
	for _, w := range active {
		still[w.ID] = failedToConnect(w)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.late {
		if !still[id] {
			delete(s.late, id)
		}
	}
}

// endWait ends the wait for row rowID's daemon. With late the row was just written FAILED for the
// connect limit: false, and the wait goes on, when the daemon connected meanwhile.
func (s *Service) endWait(rowID int64, h home, slot *provisionSlot, late bool) bool {
	connected := late && s.Registry.Connected(rowID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if late {
		select {
		case <-slot.connected:
			connected = true
		default:
		}
	}
	if connected {
		return false
	}
	if s.awaiting[rowID] == h {
		delete(s.awaiting, rowID)
	}
	s.dropSlot(rowID, slot)
	return true
}

// awaits tells whether this process waits for the daemon of the row's container.
func (s *Service) awaits(w store.Workspace) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.awaiting[w.ID]
	return ok && h == homeOf(w)
}

// beginWait takes the wait for the daemon of the row's container; false when this process has it already.
// The row is locked, so a row has one wait. One for a lease the row had before is ended: another process
// has started the workspace anew since.
func (s *Service) beginWait(w store.Workspace) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.awaiting[w.ID]
	if ok && h == homeOf(w) {
		return false
	}
	if slot := s.provisions[w.ID]; ok && slot != nil && slot.waited {
		s.dropSlot(w.ID, slot)
	}
	s.awaiting[w.ID] = homeOf(w)
	return true
}

// leaveWait gives the row's wait up before it began. The slot stays, for the wait that the watch begins.
func (s *Service) leaveWait(rowID int64, h home) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.awaiting[rowID] == h {
		delete(s.awaiting, rowID)
	}
}

// connection is what takeOver knows of a daemon that connected.
type connection struct {
	// waits: the caller holds the row's wait (s.awaiting) already.
	waits bool
	// expected: the slot was there before the daemon connected, so it is not takeOver's to drop.
	expected bool
	// tooOld: the daemon does not say its result again to a process it connects to later.
	tooOld bool
}

// takeOver sees to a row whose daemon connected. A row that is FAILED for the connect limit goes back to
// PROVISIONING, and so does one whose lease is QUEUED as far as this process heard: its container runs. The
// row keeps when that was, for the other process (daemon_connected_at). Then takeOver waits for the
// provision's result as a start does, unless this process waits already (beginWait). slot holds what the daemon says meanwhile. When the wait is another goroutine's the
// slot stays, since that one waits on it, or is about to.
func (s *Service) takeOver(ctx context.Context, rowID int64, slot *provisionSlot, by connection) {
	var row *store.Workspace
	var h home
	var late, moved, mayClone bool
	waits, keep := by.waits, by.expected
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, rowID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		h = homeOf(w)
		_, late = s.lateSince(w)
		queued := h.lease && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String()
		if !late && !(h != home{} && w.Status == apigen.WorkspaceStatusActive.String() &&
			(queued || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String())) {
			mayClone = MayStillClone(w)
			return nil
		}
		if !waits {
			waits = s.beginWait(w)
			keep = keep || !waits
		}
		if late || queued {
			w.RuntimeStatus, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusProvisioning.String(), nil, nil
			moved = true
			if _, err := q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
				return err
			}
		}
		if _, err := q.RecordDaemonConnected(ctx, rowID); err != nil {
			return err
		}
		row = &w
		return nil
	})
	if err != nil && ctx.Err() == nil {
		s.log().Warn("could not take over a workspace whose daemon connected", "workspace", rowID, "error", err)
	}
	if err != nil || row == nil {
		keep = keep || err != nil // with what the daemon says, for the wait that the reconcile begins
		switch {
		case waits && keep:
			s.leaveWait(rowID, h)
		case waits:
			s.endWait(rowID, h, slot, false)
		case !keep:
			s.forgetProvisionSlot(rowID, slot)
			if mayClone {
				select {
				case r := <-slot.result:
					s.provisionedLate(ctx, rowID, r)
				default:
				}
			}
		}
		return
	}
	s.mu.Lock()
	slot.started = slot.started || late && s.late[rowID].started
	delete(s.late, rowID)
	started, process := slot.started, s.starts[rowID]
	s.mu.Unlock()
	if late {
		s.log().Info("a workspace's daemon connected after its start gave up waiting; the start goes on", "workspace", rowID)
	}
	if moved {
		s.changedHint(row.Repository().Key(), rowID)
	}
	if by.tooOld && !started {
		// It may have said its result to the process that started it, and does not say it again.
		s.log().Info("a workspace's daemon is too old to repeat its result, so its connection counts as one", "workspace", rowID)
		slot.say(provisionResult{ok: true})
	}
	if !waits {
		return
	}
	containerRuns(process, "The workspace's daemon connected.")
	s.awaitDaemon(ctx, rowID, h)
}
