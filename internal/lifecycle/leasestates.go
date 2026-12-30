package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The reasons this service ends a lease with, as Java names them.
const (
	orphanReason   = "orphan: no workspace row names it"
	releasedReason = "released: workspace resolved"
	orphanAfter    = 2 * time.Minute
)

// oomTurn is the notice the agents of a slot get when the OOM killer took
// processes in it.
const (
	oomTurn        = "fyi: the OOM killer took %d process(es) in your workspace on %s (%s); a command that exited 137 was killed, not failed"
	oomTurnWithCap = "fyi: the OOM killer took %d process(es) in your workspace on %s (%s) at %s; a command that exited 137 was killed, not failed"
)

// outcome is what observing a lease did to its row.
type outcome int

const (
	noRow outcome = iota
	unchanged
	changed
)

type follow int

const (
	followNothing follow = iota
	followGranted
	followAwaitDaemon
	followStopped
	followFailed
)

// applied is the Java TargetLeaseStates.Applied: what a lease did to its row,
// and what has to happen once that is written.
type applied struct {
	row      store.Workspace
	was      string
	changed  bool
	token    string
	endLease bool
	purge    bool
	follow   follow
	oomRise  int64
	// left is what this process still keeps of a start that is over, nil when nothing.
	left *leftOver
}

// ended is a lease that is gone.
func ended(id string) leases.Lease { return leases.Lease{ID: id, State: leases.StateEnded} }

// observe applies a lease's state to the row that names it (Java
// TargetLeaseStates.observe). stopFollows is false when the caller writes
// the stop itself (a retired lease).
func (s *Service) observe(ctx context.Context, l leases.Lease, stopFollows bool) outcome {
	if l.ID == "" || l.State == "" {
		return noRow
	}
	leaseID, err := uuid.Parse(l.ID)
	if err != nil {
		return noRow
	}
	var a *applied
	err = s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockWorkspaceByLease(ctx, leaseID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.Status == apigen.WorkspaceStatusActive.String() {
			a = s.applyToActive(row, l)
		} else {
			a = applyToResolved(row, l)
		}
		if row.Adhoc && l.State != leases.StateEnded {
			kept, err := q.GetAdhocLease(ctx, leaseID)
			if err != nil {
				return err
			}
			if kept.Host != nil && *kept.Host != deref(row.Host) {
				if _, err := q.SetWorkspaceHost(ctx, store.SetWorkspaceHostParams{ID: row.ID, Host: *kept.Host}); err != nil {
					return err
				}
				a.changed = true
			}
		}
		_, err = q.UpdateWorkspace(ctx, updateOf(a.row))
		return err
	})
	if err != nil {
		if a != nil && a.follow == followAwaitDaemon {
			s.leaveWait(a.row.ID, homeOf(a.row)) // for the next pass to begin
		}
		s.log().Warn("could not apply a lease to its workspace; the reconcile will", "lease", l.ID, "state", l.State, "error", err)
		return noRow
	}
	if a == nil {
		return noRow
	}
	s.after(ctx, a, l, stopFollows)
	if a.changed {
		return changed
	}
	return unchanged
}

func live(status string) bool {
	return status == apigen.WorkspaceRuntimeStatusQueued.String() || status == apigen.WorkspaceRuntimeStatusProvisioning.String() || status == apigen.WorkspaceRuntimeStatusRunning.String()
}

// starting: a start of the row is under way, and its workspace did not run yet.
func starting(status string) bool {
	return live(status) && status != apigen.WorkspaceRuntimeStatusRunning.String()
}

// beforeItRan ends the runtime error of a row whose container exited by itself while it was starting. That
// is a failed start, not a stop (qits-5440): the row is FAILED, so its agents start it again as after any
// failure, with a pause and a limit. An ad-hoc workspace is STOPPED as before.
const beforeItRan = " before the workspace was up"

func exitedText(code *int) string {
	if code == nil {
		return "the container exited"
	}
	return fmt.Sprintf("the container exited with code %d", *code)
}

func (s *Service) applyToActive(row store.Workspace, l leases.Lease) *applied {
	was, errBefore, targetBefore, oomBefore := row.RuntimeStatus, deref(row.RuntimeError), row.TargetID, row.OomKills
	isLive := live(was)
	a := &applied{was: was}
	if l.OOMKills != nil && (row.OomKills == nil || *l.OOMKills > *row.OomKills) {
		if isLive {
			before := int64(0)
			if row.OomKills != nil {
				before = *row.OomKills
			}
			a.oomRise = *l.OOMKills - before
		}
		kills := *l.OOMKills
		row.OomKills = &kills
		row.OomScope = nullable(l.OOMScope)
	}
	target := parseUUID(l.TargetID)
	switch l.State {
	case leases.StateQueued:
		if was == apigen.WorkspaceRuntimeStatusQueued.String() {
			row.RuntimeError = truncated(l.Detail)
		}
	case leases.StateGranted:
		if target != nil {
			row.TargetID = target
		}
		if was == apigen.WorkspaceRuntimeStatusQueued.String() {
			row.RuntimeStatus = apigen.WorkspaceRuntimeStatusProvisioning.String()
			row.RuntimeError = truncated(strings.TrimSpace(l.Detail))
			row.QueuedAt = nil
			a.follow = followGranted
		} else if was == apigen.WorkspaceRuntimeStatusProvisioning.String() && !s.awaits(row) {
			row.RuntimeError = truncated(strings.TrimSpace(l.Detail))
		}
	case leases.StateRunning:
		if target != nil {
			row.TargetID = target
		}
		// The container runs, which says nothing of the checkout: whichever process sees it waits for the daemon.
		if starting(was) && s.beginWait(row) {
			row.RuntimeStatus, row.RuntimeError, row.QueuedAt = apigen.WorkspaceRuntimeStatusProvisioning.String(), nil, nil
			a.follow = followAwaitDaemon
		}
	case leases.StateExited:
		a.token = clearToken(&row)
		clearRecreate(&row)
		a.endLease = true
		if isLive {
			row.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
			row.QueuedAt = nil
			a.follow = followStopped
			if !row.Adhoc && starting(was) {
				row.RuntimeStatus, row.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), truncated(exitedText(l.ExitCode)+beforeItRan)
				a.follow = followFailed
			}
		}
	case leases.StateFailed:
		a.token = clearToken(&row)
		clearRecreate(&row)
		a.endLease = true
		if isLive {
			detail := strings.TrimSpace(l.Detail)
			if detail == "" {
				detail = "the target could not start the workspace"
			}
			row.RuntimeStatus = apigen.WorkspaceRuntimeStatusFailed.String()
			row.RuntimeError = truncated(detail)
			row.QueuedAt = nil
			a.follow = followFailed
		}
	case leases.StateEnded:
		a.token = clearToken(&row)
		clearRecreate(&row)
		row.LeaseID = nil
		row.TargetID = nil
		if isLive {
			row.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
			row.QueuedAt = nil
			a.follow = followStopped
		}
	}
	if !isLive && !row.Adhoc && row.CommissionedTokenID == nil && l.State.Live() && l.State != leases.StateEnding {
		a.endLease = true
	}
	if isNotRecreated(row) && row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		row.RuntimeError = nil // it said that the old container runs on (imagefirst.go)
	}
	a.changed = row.RuntimeStatus != was || deref(row.RuntimeError) != errBefore ||
		!sameUUID(row.TargetID, targetBefore) || !sameInt(row.OomKills, oomBefore) ||
		row.LeaseID == nil || a.token != ""
	a.row = row
	if row.RuntimeStatus == was {
		a.left = s.leftOf(row)
	}
	return a
}

func applyToResolved(row store.Workspace, l leases.Lease) *applied {
	token := clearToken(&row)
	if l.State == leases.StateEnded {
		row.LeaseID = nil
		row.TargetID = nil
		return &applied{row: row, was: row.RuntimeStatus, changed: true, token: token, purge: !row.Adhoc}
	}
	return &applied{row: row, was: row.RuntimeStatus, changed: token != "", token: token,
		endLease: l.State != leases.StateEnding}
}

// after does what a written lease state asks for: the token goes, the lease
// ends, the volume is purged, the start is narrated, the events go out.
func (s *Service) after(ctx context.Context, a *applied, l leases.Lease, stopFollows bool) {
	row := a.row
	if a.changed {
		s.changedHint(row.Repository().Key(), row.ID)
	}
	if a.token != "" {
		s.Tokens.Delete(ctx, a.token)
		if row.Adhoc {
			// The container may still run on the person's machine: it has no say any more.
			s.Registry.Drop(row.ID)
		}
	}
	if a.endLease {
		if err := s.endLease(ctx, row, l.ID, endReason(row, l)); err != nil {
			s.log().Warn("could not end a lease; the reconcile asks again", "lease", l.ID, "workspace", row.ID, "error", err)
		}
	}
	if a.purge {
		s.purgeQuietly(ctx, row)
	}
	if a.oomRise > 0 {
		s.tellOOMRise(ctx, row, l, a.oomRise)
	}
	s.mu.Lock()
	process := s.starts[row.ID]
	s.mu.Unlock()
	switch a.follow {
	case followGranted:
		if process != nil {
			process.SettleSegment(segQueued, true)
			process.OpenSegment(segContainer)
			process.AppendLine(segContainer, "Granted a workspace slot on target "+l.TargetID+".")
		}
	case followAwaitDaemon:
		containerRuns(process, "The target reports the container running.")
		h := homeOf(row)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.awaitDaemon(s.background(), row.ID, h)
		}()
	case followStopped:
		msg := "The lease ended."
		if l.State == leases.StateExited {
			msg = "The container exited."
			if l.ExitCode != nil {
				msg = fmt.Sprintf("The container exited with code %d.", *l.ExitCode)
			}
		}
		s.abandonStart(row.ID, msg, true)
		if stopFollows {
			s.containerStopped(ctx, row.ID, row.Repository().Key(), "", stopReason(l))
		}
	case followFailed:
		s.announceFailed(ctx, row)
		s.abandonStart(row.ID, deref(row.RuntimeError), true)
	}
	if a.left != nil {
		s.endLeftOver(row, *a.left)
	}
}

func (s *Service) tellOOMRise(ctx context.Context, row store.Workspace, l leases.Lease, rise int64) {
	target := l.TargetID
	if row.TargetID != nil {
		target = row.TargetID.String()
	}
	if target == "" {
		target = "an unknown target"
	}
	s.tellOOM(ctx, row, target, rise)
}

// tellOOM tells the agents of the row that the OOM killer took rise processes in it, on where.
func (s *Service) tellOOM(ctx context.Context, row store.Workspace, where string, rise int64) {
	placed, err := s.q.ListLiveAgentsByWorkspace(ctx, row.ID)
	if err != nil || len(placed) == 0 {
		return
	}
	scope := "UNKNOWN"
	if row.OomScope != nil {
		scope = *row.OomScope
	}
	text := fmt.Sprintf(oomTurn, rise, where, scope)
	if row.LastOomMemoryMb != nil && *row.LastOomMemoryMb > 0 {
		text = fmt.Sprintf(oomTurnWithCap, rise, where, scope, formatMemoryLimit(int(*row.LastOomMemoryMb)))
	}
	for _, agent := range placed {
		s.Agents.Deliver(ctx, agent.ID.String(), text)
	}
}

func formatMemoryLimit(mb int) string {
	if mb%1024 == 0 {
		return fmt.Sprintf("%d MiB (%d GB)", mb, mb/1024)
	}
	return fmt.Sprintf("%d MiB (%.1f GB)", mb, float64(mb)/1024)
}

// home is what a row's container runs under: a lease, or a container of nodes-control. A new start of a
// lease has another one.
type home struct {
	id    uuid.UUID
	lease bool
}

// homeOf is the row's home, the zero one when it has none.
func homeOf(w store.Workspace) home {
	switch {
	case w.LeaseID != nil:
		return home{id: *w.LeaseID, lease: true}
	case w.ContainerID != nil:
		return home{id: *w.ContainerID}
	}
	return home{}
}

// lock is the row that names the home, locked.
func (h home) lock(ctx context.Context, q *store.Queries) (store.Workspace, error) {
	if h.lease {
		return q.LockWorkspaceByLease(ctx, h.id)
	}
	return q.LockWorkspaceByContainer(ctx, h.id)
}

// awaitDaemon waits for the daemon of the container under h, whose wait the caller began (beginWait), to
// dial home and provision itself, then writes the row RUNNING or FAILED, only if it is still PROVISIONING
// under h. A daemon that said that its checkout failed never tries it again, so its container is over: the
// token goes with the same write, and the daemon with it. One that said nothing may still be cloning, and stays.
func (s *Service) awaitDaemon(ctx context.Context, rowID int64, h home) {
	s.mu.Lock()
	process := s.starts[rowID] // of this start: a newer one of the row has its own
	s.mu.Unlock()
	slot, errText := s.awaitProvision(ctx, rowID)
	then := func() { s.endWait(rowID, h, slot, false) }
	defer func() { then() }()
	if ctx.Err() != nil {
		return
	}
	forgotten := errText == slotForgotten
	if errText != "" && !forgotten && !slot.failed && s.heldByMaintenance(ctx, h) {
		return // the watch begins a new wait once the container runs again
	}
	to := apigen.WorkspaceRuntimeStatusRunning.String()
	if errText != "" && !forgotten {
		to = apigen.WorkspaceRuntimeStatusFailed.String()
	}
	var written *store.Workspace
	token := ""
	upAlready := false
	failedAlready := ""
	goOnLate := func() {
		if !s.endWait(rowID, h, slot, true) {
			s.takeOver(ctx, rowID, slot, connection{waits: true})
		}
	}
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := h.lock(ctx, q)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.ID != rowID || row.Status != apigen.WorkspaceStatusActive.String() {
			return nil
		}
		if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusProvisioning.String() {
			// During a deploy the other process may have written it, and announced it (qits-5490).
			upAlready = !forgotten && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()
			if forgotten || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
				return nil
			}
			_, late := s.lateSince(row)
			if said := errText == "" || slot.failed; !late || !said {
				failedAlready = cmp.Or(deref(row.RuntimeError), "The workspace failed.")
				if late {
					s.noteLate(row, slot)
					then = goOnLate
				}
				return nil
			}
			// The other process missed the daemon, which connected here just then and has said its result:
			// it counts, as that of a daemon that connects late.
		}
		if forgotten {
			// Another start took the slot and ended, or has the row now: wait on as before.
			then = func() { s.awaitDaemon(ctx, rowID, h) }
			return nil
		}
		before := row
		row.RuntimeStatus = to
		row.RuntimeError = truncated(errText)
		if strings.HasPrefix(errText, noDaemonDialed) && row.DaemonConnectedAt != nil {
			// It is connected to the other process (qits-5492): wait on, now for its result.
			then = func() {
				s.mu.Lock()
				slot.once.Do(func() { close(slot.connected) })
				s.mu.Unlock()
				s.awaitDaemon(ctx, rowID, h)
			}
			return nil
		}
		if failedToConnect(row) {
			s.noteLate(row, slot)
			then = goOnLate
		}
		if slot.failed && !row.Adhoc {
			token = clearToken(&row)
		}
		if to == apigen.WorkspaceRuntimeStatusRunning.String() && row.ProjectAgents {
			// Here, as it may fail again before the next look (deskwaits.go).
			if err := q.EndDeskFailure(ctx, store.EndDeskFailureParams{WorkspaceID: rowID, OverAt: s.now().UTC()}); err != nil {
				return err
			}
			if err := q.EndNotedDeskFailure(ctx, store.EndNotedDeskFailureParams{WorkspaceID: rowID, OverAt: s.now().UTC()}); err != nil {
				return err
			}
		}
		if to == apigen.WorkspaceRuntimeStatusFailed.String() {
			if err := s.noteDeskFailure(ctx, q, before, deref(row.RuntimeError)); err != nil {
				return err
			}
		}
		written = &row
		_, err = q.UpdateWorkspace(ctx, updateOf(row))
		return err
	})
	if err != nil {
		s.log().Warn("waiting for the daemon of a target workspace failed", "workspace", rowID, "error", err)
		return
	}
	if upAlready && slot.failed {
		// The row stays the other process's, but this start is no success.
		s.log().Warn("the checkout of a workspace that is RUNNING already failed", "workspace", rowID, "error", errText)
		s.startFailed(rowID, process, errText)
		return
	}
	if failedAlready != "" {
		s.startFailed(rowID, process, failedAlready)
		return
	}
	if upAlready {
		s.startIsUp(rowID, process)
		return
	}
	if written == nil {
		return
	}
	if token != "" {
		// Its container is replaced by the next start, or stopped by the watch, whichever is first (qits-5949).
		s.Registry.Drop(rowID)
		s.Tokens.Delete(ctx, token)
	}
	s.changedHint(written.Repository().Key(), written.ID)
	if errText == "" {
		s.announceStarted(ctx, *written)
		s.startIsUp(rowID, process)
		return
	}
	s.log().Warn("target workspace did not come up", "workspace", rowID, "error", errText)
	s.announceFailed(ctx, *written)
	s.abandonStart(rowID, errText, false)
	if MayStillClone(*written) {
		prev := then
		then = func() {
			prev()
			select {
			case r := <-slot.result:
				s.provisionedLate(ctx, rowID, r)
			default:
			}
		}
	}
	if h.lease && (written.Adhoc || slot.failed) {
		// Nothing else tells the leader's machine, or the target, to stop the container.
		if err := s.endLease(ctx, *written, h.id.String(), "The workspace did not come up."); err != nil {
			s.log().Warn("could not end the lease of a workspace that did not come up", "workspace", rowID, "error", err)
		}
	}
}

// provisionedLate applies a daemon's self-provision result that arrived after awaitDaemon gave up waiting
// (or on a reconnect to another process during the 5-minute grace while the daemon was still cloning, qits-5974).
func (s *Service) provisionedLate(ctx context.Context, rowID int64, r provisionResult) {
	if ctx.Err() != nil {
		return
	}
	var written *store.Workspace
	var h home
	var token string
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockWorkspace(ctx, rowID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		h = homeOf(row)
		if !MayStillClone(row) || h == (home{}) {
			return nil
		}
		before := row
		if r.ok {
			row.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
			row.RuntimeError = nil
			if row.ProjectAgents {
				if err := q.EndDeskFailure(ctx, store.EndDeskFailureParams{WorkspaceID: rowID, OverAt: s.now().UTC()}); err != nil {
					return err
				}
				if err := q.EndNotedDeskFailure(ctx, store.EndNotedDeskFailureParams{WorkspaceID: rowID, OverAt: s.now().UTC()}); err != nil {
					return err
				}
			}
		} else {
			row.RuntimeError = truncated(provisionError(r))
			token = clearToken(&row)
			if err := s.noteDeskFailure(ctx, q, before, deref(row.RuntimeError)); err != nil {
				return err
			}
		}
		written = &row
		_, err = q.UpdateWorkspace(ctx, updateOf(row))
		return err
	})
	if err != nil {
		if ctx.Err() == nil {
			s.log().Warn("applying a late provision result failed", "workspace", rowID, "error", err)
		}
		return
	}
	if written == nil {
		return
	}
	if r.ok {
		s.log().Info("a silent workspace daemon finished provisioning within its grace; workspace is running", "workspace", rowID)
		s.changedHint(written.Repository().Key(), written.ID)
		s.announceStarted(ctx, *written)
		s.Agents.Kick()
		return
	}
	s.log().Warn("a silent workspace daemon reported a failed checkout within its grace", "workspace", rowID, "error", deref(written.RuntimeError))
	s.Registry.Drop(rowID)
	s.Tokens.Delete(ctx, token)
	s.changedHint(written.Repository().Key(), written.ID)
	s.announceFailed(ctx, *written)
	if h.lease {
		if err := s.endLease(ctx, *written, h.id.String(), "The workspace did not come up."); err != nil {
			s.log().Warn("could not end the lease of a workspace whose late provision failed", "workspace", rowID, "error", err)
		}
	}
	s.Agents.Kick()
}

// startFailed ends the narrated start process, nil when none is told, of a row that did not come up.
func (s *Service) startFailed(rowID int64, process *Process, why string) {
	s.forgetStart(rowID, process)
	if process != nil {
		process.FailProvision(why)
	}
}

// startIsUp finishes the narrated start process, nil when none is told, of a row that is RUNNING.
func (s *Service) startIsUp(rowID int64, process *Process) {
	s.forgetStart(rowID, process)
	if process != nil {
		process.SettleSegment(segClone, true)
		process.FinishProvision(true)
	}
	s.Agents.Kick() // its agents wait for this (qits-5438)
}

// reconcile compares every row that names a lease with that lease, applies
// what moved, and ends the leases no row names once they are older than
// orphanAfter (Java TargetLeaseStates.reconcile). The ad-hoc leases, which are
// kept here, come first: they do not wait for qits-system.
func (s *Service) reconcile(ctx context.Context, now time.Time) []int64 {
	rows, err := s.q.ListWorkspacesWithLease(ctx)
	if err != nil {
		s.log().Warn("could not read the workspaces with a lease", "error", err)
		return nil
	}
	keptRows, err := s.q.ListAdhocLeases(ctx)
	if err != nil {
		s.log().Warn("could not read the ad-hoc leases kept here", "error", err)
		return nil
	}
	kept := map[string]leases.Lease{}
	for _, l := range keptRows {
		kept[l.ID.String()] = asLease(l)
	}
	var moved []int64
	var others []store.Workspace
	for _, row := range rows {
		if !row.Adhoc {
			others = append(others, row)
			continue
		}
		l, ok := kept[row.LeaseID.String()]
		if !ok {
			l = ended(row.LeaseID.String())
		}
		if s.observe(ctx, l, true) == changed {
			moved = append(moved, row.ID)
		}
	}
	s.endOrphans(ctx, keptLeases{s}, kept, now)
	listed, err := s.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		s.log().Debug("could not list this service's leases; the next pass asks again", "error", err)
		return moved
	}
	byID := map[string]leases.Lease{}
	for _, l := range listed {
		if l.ID != "" {
			byID[l.ID] = l
		}
	}
	for _, row := range others {
		id := row.LeaseID.String()
		l, ok := byID[id]
		if !ok {
			got, found, err := s.Leases.GetLease(ctx, id)
			if err != nil {
				s.log().Debug("could not read a lease; the next pass asks again", "lease", id, "workspace", row.ID, "error", err)
				continue
			}
			l = got
			if !found {
				l = ended(id)
			}
		}
		if s.observe(ctx, l, true) == changed {
			moved = append(moved, row.ID)
		}
	}
	s.endOrphans(ctx, s.Leases, byID, now)
	return moved
}

// endOrphans ends the leases of byID, which keeper keeps, that no row names.
func (s *Service) endOrphans(ctx context.Context, keeper leaseKeeper, byID map[string]leases.Lease, now time.Time) {
	rows, err := s.q.ListWorkspacesWithLease(ctx)
	if err != nil {
		return
	}
	named := map[string]bool{}
	for _, row := range rows {
		named[row.LeaseID.String()] = true
	}
	for _, l := range byID {
		if named[l.ID] || !l.State.Live() || l.State == leases.StateEnding ||
			l.RequestedAt.IsZero() || l.RequestedAt.After(now.Add(-orphanAfter)) {
			continue
		}
		s.log().Info("ending a lease no workspace row names", "lease", l.ID, "ownerRef", l.OwnerRef)
		if _, _, err := keeper.EndLease(ctx, l.ID, orphanReason); err != nil {
			s.log().Warn("could not end an orphaned lease", "lease", l.ID, "error", err)
		}
	}
}

// stopLeaseless writes STOPPED the RUNNING or PROVISIONING rows that hold no
// lease once no daemon has connected for them for grace (Java
// TargetLeaseStates.stopLeaseless, qits-1592).
func (s *Service) stopLeaseless(ctx context.Context, grace time.Duration, now time.Time) []int64 {
	rows, err := s.q.ListLeaselessLive(ctx)
	if err != nil {
		s.log().Warn("could not read the lease-less workspaces", "error", err)
		return nil
	}
	seen := map[int64]bool{}
	var stopped []int64
	for _, row := range rows {
		seen[row.ID] = true
		if s.Registry.Connected(row.ID) {
			s.mu.Lock()
			delete(s.leaselessSince, row.ID)
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		since, ok := s.leaselessSince[row.ID]
		if !ok {
			since = now
			s.leaselessSince[row.ID] = now
		}
		s.mu.Unlock()
		if now.Before(since.Add(grace)) {
			continue
		}
		detail := truncate("the container is gone: the workspace holds no lease and no workspace-daemon has connected for " + javaDuration(grace))
		n, err := s.q.StopLeaseless(ctx, store.StopLeaselessParams{ID: row.ID, Detail: &detail})
		if err != nil {
			s.log().Warn("could not stop a lease-less workspace; the next pass tries again", "workspace", row.ID, "error", err)
			continue
		}
		s.mu.Lock()
		delete(s.leaselessSince, row.ID)
		s.mu.Unlock()
		if n == 1 {
			s.log().Info("a workspace with no lease and no daemon was stopped", "workspace", row.ID, "was", row.RuntimeStatus, "grace", grace)
			s.changedHint(row.Repository().Key(), row.ID)
			stopped = append(stopped, row.ID)
		}
	}
	s.mu.Lock()
	for id := range s.leaselessSince {
		if !seen[id] {
			delete(s.leaselessSince, id)
		}
	}
	s.mu.Unlock()
	return stopped
}

// heldToken is a token a row holds with no lease, and since when it was seen.
type heldToken struct {
	id    string
	since time.Time
}

// deadStartGrace is grace, or longer for a row whose workspace is being filled (qits-5400): that is what a
// start of another process needs on one node.
func (s *Service) deadStartGrace(ctx context.Context, rowID int64, grace time.Duration) time.Duration {
	if filling, err := s.q.IsWorkspaceBeingFilled(ctx, rowID); err != nil || filling {
		return max(grace, s.Settings.FillTimeout+s.Settings.PrepareTimeout)
	}
	return grace
}

// endDeadStarts ends the starts that died between their token and their lease,
// as a restart of this service leaves them (qits-5219): a row that holds the
// same token and no lease for grace, which is longer than a start needs, says
// so, and its token goes. A row that has a reason already keeps it. A start that this process is still
// making is alive, however long it takes.
func (s *Service) endDeadStarts(ctx context.Context, grace time.Duration, now time.Time) []int64 {
	rows, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		s.log().Warn("could not read the workspaces whose start may have died", "error", err)
		return nil
	}
	s.forgetLate(rows)
	seen := map[int64]heldToken{}
	var ended []int64
	for _, row := range rows {
		id := deref(row.CommissionedTokenID)
		if id == "" || live(row.RuntimeStatus) || s.placingNow(row) != nil {
			continue
		}
		if row.LeaseID != nil && (row.Adhoc || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String()) {
			continue
		}
		held, ok := s.tokenSince[row.ID]
		if !ok || held.id != id {
			held = heldToken{id: id, since: now}
		}
		seen[row.ID] = held
		if s.AwaitsLateDaemon(row) || now.Before(held.since.Add(grace)) || now.Before(held.since.Add(s.deadStartGrace(ctx, row.ID, grace))) {
			continue
		}
		if row.LeaseID != nil {
			leaseID := *row.LeaseID
			var cleared bool
			var written store.Workspace
			err := s.tx(ctx, func(q *store.Queries) error {
				w, err := q.LockWorkspace(ctx, row.ID)
				if errors.Is(err, pgx.ErrNoRows) {
					return nil
				}
				if err != nil {
					return err
				}
				if w.Status != apigen.WorkspaceStatusActive.String() || w.Adhoc ||
					w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() ||
					w.LeaseID == nil || *w.LeaseID != leaseID ||
					deref(w.CommissionedTokenID) != id {
					return nil
				}
				clearToken(&w)
				written = w
				cleared = true
				_, err = q.UpdateWorkspace(ctx, updateOf(w))
				return err
			})
			if err != nil {
				s.log().Warn("could not end a dead start on a lease; the next pass tries again", "workspace", row.ID, "lease", leaseID, "error", err)
				continue
			}
			delete(seen, row.ID)
			if cleared {
				s.log().Warn("a workspace's daemon did not finish provisioning; ending its lease", "workspace", row.ID, "lease", leaseID)
				s.Registry.Drop(row.ID)
				s.Tokens.Delete(ctx, id)
				s.changedHint(written.Repository().Key(), written.ID)
				ended = append(ended, row.ID)
				if err := s.endLease(ctx, written, leaseID.String(), "The workspace did not come up."); err != nil {
					s.log().Warn("could not end the lease of a dead start; the next pass tries again", "workspace", row.ID, "lease", leaseID, "error", err)
				}
			}
			continue
		}
		why := deref(row.RuntimeError)
		if strings.TrimSpace(why) == "" {
			why = codeStartLost + ": the last start ended before it had a lease, as a restart of qits-workspaces does to it; start the workspace again"
		}
		found, err := s.endStart(ctx, row, id, why, false)
		if err != nil {
			s.log().Warn("could not end a dead start; the next pass tries again", "workspace", row.ID, "error", err)
			continue
		}
		delete(seen, row.ID)
		if found == startOurs {
			if row.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
				s.Registry.Drop(row.ID)
			}
			s.log().Warn("a workspace's start died before it had a lease", "workspace", row.ID, "runtime", row.RuntimeStatus)
			ended = append(ended, row.ID)
		}
	}
	s.tokenSince = seen
	return ended
}

// javaDuration spells d as Java's Duration.toString() without "PT", lower
// case: 5m, 1h30m, 45s.
func javaDuration(d time.Duration) string {
	h := int64(d / time.Hour)
	m := int64(d % time.Hour / time.Minute)
	sec := d % time.Minute
	out := ""
	if h > 0 {
		out += fmt.Sprintf("%dh", h)
	}
	if m > 0 {
		out += fmt.Sprintf("%dm", m)
	}
	if sec > 0 || out == "" {
		s := fmt.Sprintf("%g", sec.Seconds())
		out += s + "s"
	}
	return out
}

func (s *Service) purgeQuietly(ctx context.Context, row store.Workspace) {
	if err := s.purgeWorkVolume(ctx, row); err != nil {
		s.log().Warn("could not purge the work volume of a resolved workspace", "volume", workKey(row.ID), "workspace", row.ID, "error", err)
	}
}

func endReason(row store.Workspace, l leases.Lease) string {
	if row.Status != apigen.WorkspaceStatusActive.String() {
		return releasedReason
	}
	switch l.State {
	case leases.StateExited:
		return "the container exited, so its lease ends"
	case leases.StateFailed:
		return "the target failed the lease"
	default:
		return "The workspace did not come up."
	}
}

func stopReason(l leases.Lease) string {
	if l.State == leases.StateExited {
		return exitedText(l.ExitCode)
	}
	if d := strings.TrimSpace(l.Detail); d != "" {
		return truncate(d)
	}
	return "lease ended"
}

func clearToken(row *store.Workspace) string {
	id := deref(row.CommissionedTokenID)
	row.CommissionedTokenID, row.CommissionedTokenSubject, row.CommissionedToken = nil, nil, nil
	return id
}

// clearRecreate drops an open request to recreate the container (requestRecreate):
// that container ends, so the next start brings a new one anyway.
func clearRecreate(row *store.Workspace) {
	row.RecreateRequestedAt, row.RecreateRequestedBy = nil, nil
}

func updateOf(w store.Workspace) store.UpdateWorkspaceParams { return w.UpdateParams() }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func parseUUID(s string) *uuid.UUID {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	id, err := uuid.Parse(strings.TrimSpace(s))
	if err != nil {
		return nil
	}
	return &id
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameInt(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
