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
	return w.Status == apigen.WorkspaceStatusActive.String() && !w.Adhoc &&
		w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() && strings.HasPrefix(deref(w.RuntimeError), noDaemonDialed) &&
		(w.LeaseID != nil || w.ContainerID != nil) && w.CommissionedTokenID != nil
}

// lateRow is a row FAILED for the connect limit: since when, and the token of its container. The
// token of a new start, which the row holds before it is PROVISIONING, is another one.
type lateRow struct {
	token string
	since time.Time
}

// noteLate keeps since when the row is FAILED for the connect limit.
func (s *Service) noteLate(w store.Workspace) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.late[w.ID] = lateRow{token: deref(w.CommissionedTokenID), since: now}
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
func (s *Service) endWait(rowID int64, slot *provisionSlot, late bool) bool {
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
	delete(s.awaiting, rowID)
	s.dropSlot(rowID, slot)
	return true
}

// takeOver puts a row that is FAILED for the connect limit back to PROVISIONING, since its daemon
// connected, and waits for the provision's result as its start did. slot holds what the daemon says
// meanwhile. waits is true when the caller holds the row's wait (s.awaiting) already.
func (s *Service) takeOver(ctx context.Context, rowID int64, slot *provisionSlot, waits bool) {
	var taken *store.Workspace
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, rowID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, late := s.lateSince(w); !late {
			return nil
		}
		if !waits {
			s.mu.Lock()
			other := s.awaiting[rowID]
			s.awaiting[rowID] = true
			s.mu.Unlock()
			if other {
				return nil
			}
			waits = true
		}
		w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusProvisioning.String(), nil
		taken = &w
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil && ctx.Err() == nil {
		s.log().Warn("could not take over a workspace whose daemon connected late", "workspace", rowID, "error", err)
	}
	if err != nil || taken == nil {
		if waits {
			s.endWait(rowID, slot, false)
		} else {
			s.forgetProvisionSlot(rowID, slot)
		}
		return
	}
	s.mu.Lock()
	delete(s.late, rowID)
	s.mu.Unlock()
	s.log().Info("a workspace's daemon connected after its start gave up waiting; the start goes on", "workspace", rowID)
	s.changedHint(taken.Repository().Key(), rowID)
	s.awaitDaemonOf(ctx, rowID, func(ctx context.Context, q *store.Queries) (store.Workspace, error) {
		if taken.LeaseID != nil {
			return q.LockWorkspaceByLease(ctx, *taken.LeaseID)
		}
		return q.LockWorkspaceByContainer(ctx, *taken.ContainerID)
	}, "")
}
