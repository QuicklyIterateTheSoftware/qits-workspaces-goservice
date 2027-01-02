package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The container watch (qits-5341): nodes-control sends no events of containers, so every
// ContainerReconcile the rows that name a container are compared with what nodes-control lists, as
// ReconcileLeases compares the rows with their leases. A state moves its row as a lease's would:
//
//	running    the row runs once its daemon dialed home and said its result, whichever process started it (qits-5492)
//	exited     STOPPED, as a lease's EXITED; stopped too. By itself before the row ran: FAILED (beforeItRan)
//	failed     FAILED, with nodes-control's problem; started anew when only its registry login had ended
//	gone       started again once, with the same volumes; gone again within 5 minutes: FAILED. The one generation that went is
//	           started again by one process, and by another one after 5 minutes when that ended meanwhile (qits-5836)
//	node-away  left alone, the row says "node away"
//
// Whatever its state, one that a maintenance of its node has stopped is left alone, and the row says until when (maintenance.go).
//
// An outOfMemory is told to the row's agents as a lease's OOM kill is.

// containerApplied is what a container's state did to its row, and what has to happen once that is
// written.
type containerApplied struct {
	row     store.Workspace
	changed bool
	token   string
	follow  follow
	oomRise int64
	// restart: the container is gone, and is started again.
	restart bool
	// release: the row is resolved, so its container is given up.
	release bool
	// stray: the row does not run, holds no token and so no start, and its container is wanted running.
	stray bool
	// left is what this process still keeps of a start that is over, nil when nothing.
	left *leftOver
	// held: a maintenance has stopped the container just now. goesOn: that is over, and it runs again.
	held, goesOn bool
	// pullFailedWhy is set when nodes-control reports pullFailed: true on a running/restarting container (qits-5983).
	pullFailedWhy string
	// clearedNotRenewed: a stale notRenewed runtimeError was cleared. clearRenewal: the container left running/restarting.
	clearedNotRenewed, clearRenewal bool
}

// leftOver is the slot and the narrated process of a start that another process ended (qits-5492).
type leftOver struct {
	slot    *provisionSlot
	process *Process
}

// leftOf is what this process still keeps of the start of a row that is up, or down again; nil when
// nothing. A row whose daemon may still connect late keeps it, and so does a row this process is placing,
// which has its old status during the new start. The row is locked, so no new start gets its token, and
// with it a slot, meanwhile.
func (s *Service) leftOf(row store.Workspace) *leftOver {
	if starting(row.RuntimeStatus) || failedToConnect(row) || s.placingNow(row) != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	l := leftOver{slot: s.provisions[row.ID], process: s.starts[row.ID]}
	if l == (leftOver{}) {
		return nil
	}
	return &l
}

// endLeftOver ends what is left of the start of a row that another process moved on, and announced. The
// wait of this process may have written the row itself just now: then it finds this done already.
func (s *Service) endLeftOver(row store.Workspace, l leftOver) {
	s.forgetProvisionSlot(row.ID, l.slot) // ends the wait on it
	if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		s.startFailed(row.ID, l.process, cmp.Or(deref(row.RuntimeError), "Stopped."))
		return
	}
	if l.process != nil {
		l.process.SettleSegment(segQueued, true)
		l.process.SettleSegment(segContainer, true)
	}
	s.startIsUp(row.ID, l.process)
}

// applyContainer applies a container's state to the row that names it.
func (s *Service) applyContainer(ctx context.Context, c nodescontrol.Container) outcome {
	id := parseUUID(c.ID)
	if id == nil {
		return noRow
	}
	at, err := s.followNode(ctx, c.Node)
	if err != nil {
		s.log().Warn("could not have a workspace follow the name of its node; the watch will", "container", c.ID, "node", c.Node.Target, "error", err)
		return noRow
	}
	c.Node.Target = at // "" leaves the row's as it is
	var a *containerApplied
	held := ""
	if c.StoppedByMaintenance {
		held = s.stoppedText(ctx, c)
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockWorkspaceByContainer(ctx, *id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.Status != apigen.WorkspaceStatusActive.String() {
			a = &containerApplied{row: row, release: c.Wanted != "ended"}
			return nil
		}
		if row.Node == nil && !live(row.RuntimeStatus) {
			return s.giveBack(ctx, q, row, c)
		}
		a = s.containerToActive(row, c, held)
		if !a.changed {
			return nil
		}
		if why, down := failedBy(row, a.row, c); down {
			if err := s.noteDeskFailure(ctx, q, row, why); err != nil {
				return err
			}
		}
		if _, err = q.UpdateWorkspace(ctx, updateOf(a.row)); err != nil || deref(row.Node) == deref(a.row.Node) {
			return err
		}
		return s.moveLost(ctx, q)
	})
	if err != nil {
		if a != nil && a.follow == followAwaitDaemon {
			s.leaveWait(a.row.ID, homeOf(a.row)) // for the next pass to begin
		}
		s.log().Warn("could not apply a container to its workspace; the watch will", "container", c.ID, "state", c.State, "error", err)
		return noRow
	}
	if a == nil {
		return noRow
	}
	s.afterContainer(ctx, a, c)
	if a.changed {
		return changed
	}
	return unchanged
}

// saysNodeAway tells whether the row says that nothing is heard of its node.
func saysNodeAway(row store.Workspace) bool {
	return strings.HasPrefix(deref(row.RuntimeError), nodeAwayNote)
}

// giveBack gives up a container that was granted to a start of the row and never recorded as its placement (qits-5839): it was
// taken back, or an answer was lost. A place at nodes-control never moves, so with its id the workspace could go to no other node. The
// row's directories stay. A start that has the row may still record it. The row is locked, so none begins with the id meanwhile.
func (s *Service) giveBack(ctx context.Context, q *store.Queries, row store.Workspace, c nodescontrol.Container) error {
	if row.CommissionedTokenID != nil {
		return nil
	}
	if c.Wanted != "ended" {
		if _, err := s.Containers.GiveUpContainer(ctx, c.ID); err != nil {
			return err
		}
		s.log().Info("a container that no start of its workspace recorded was given up", "workspace", row.ID, "container", c.ID, "node", c.Node.Target)
	}
	clearContainer(&row)
	_, err := q.UpdateWorkspace(ctx, updateOf(row))
	return err
}

// containerToActive is what a container's state makes of its ACTIVE row. held is what the row says when a maintenance has stopped the
// container, "" when that could not be told.
func (s *Service) containerToActive(row store.Workspace, c nodescontrol.Container, held string) *containerApplied {
	before := row
	was := row.RuntimeStatus
	isLive := live(was)
	a := &containerApplied{}
	if row.ContainerGeneration == nil || c.Generation > *row.ContainerGeneration {
		g := c.Generation
		row.ContainerGeneration = &g
	}
	if c.Node.Target != "" && deref(row.Node) != c.Node.Target {
		node := c.Node.Target
		row.Node = &node
	}
	// An outOfMemory is told once per generation, which the row keeps, so a restart of this service
	// does not tell it again.
	if c.OutOfMemory && (row.ContainerOomGeneration == nil || c.Generation > *row.ContainerOomGeneration) {
		g := c.Generation
		row.ContainerOomGeneration = &g
		kills := int64(1)
		if row.OomKills != nil {
			kills += *row.OomKills
		}
		// outOfMemory is its own memoryMb, what a lease calls LEASE.
		row.OomKills, row.OomScope = &kills, nullable("LEASE")
		now := s.now().UTC()
		row.LastOomAt = &now
		if effectiveMb := c.EffectiveMemoryMb(); effectiveMb > 0 {
			mb := int32(effectiveMb)
			row.LastOomMemoryMb = &mb
		}
		if isLive || c.State == nodescontrol.StateExited {
			a.oomRise = 1
		}
	}
	away := saysNodeAway(row)
	if away && c.State != nodescontrol.StateNodeAway {
		row.RuntimeError = nil
	}
	if c.State != nodescontrol.StateRunning && c.State != nodescontrol.StateRestarting {
		a.clearRenewal = true
	}
	if ((c.State != nodescontrol.StateRunning && c.State != nodescontrol.StateRestarting) || (!c.PullFailed && c.State == nodescontrol.StateRunning && s.hasItsImage(row))) && isNotRenewed(row) {
		row.RuntimeError = nil // it said that the old container runs on (imagefirst.go)
		a.clearedNotRenewed = true
	}
	wasHeld, state := isStoppedByMaintenance(row), c.State
	switch {
	case c.StoppedByMaintenance:
		// Its state says nothing of the workspace now. One that does not run is stopped by this service too, so that it stays stopped.
		state = ""
		a.stray = !isLive && row.CommissionedTokenID == nil
		if isLive && (held != "" || !wasHeld) {
			row.RuntimeError = truncated(cmp.Or(held, stoppedByMaintenance+"node "+c.Node.Target+"; it goes on by itself after that"))
			a.held = !wasHeld
		}
	case wasHeld:
		row.RuntimeError, a.goesOn = nil, state == nodescontrol.StateRunning
	}
	wantedRunning := c.Wanted == "running" && !isLive && row.CommissionedTokenID == nil
	// No daemon of a container that ended connects late (qits-5438) or keeps cloning (qits-5974): without its token nothing waits for it.
	_, late := s.lateSince(row)
	keepsToken := late || MayStillClone(row)
	switch state {
	case nodescontrol.StateRunning:
		if starting(was) && s.beginWait(row) {
			row.RuntimeStatus, row.QueuedAt, row.RuntimeError = apigen.WorkspaceRuntimeStatusProvisioning.String(), nil, nil
			s.mu.Lock()
			delete(s.late, row.ID) // of a start before this one
			s.mu.Unlock()
			a.follow = followAwaitDaemon
		}
		if c.PullFailed && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			why := cmp.Or(deref(c.Problem), "image pull failed")
			a.pullFailedWhy = why
			if row.RuntimeError == nil || isNotRenewed(row) {
				row.RuntimeError = truncated(notRenewed + ": its new image is not on the node, and the old container runs on; " + notRenewedWhy + why + ")")
			}
		}
		a.stray = wantedRunning
	case nodescontrol.StateRestarting:
		if c.PullFailed && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
			why := cmp.Or(deref(c.Problem), "image pull failed")
			a.pullFailedWhy = why
			if row.RuntimeError == nil || isNotRenewed(row) {
				row.RuntimeError = truncated(notRenewed + ": its new image is not on the node, and the old container runs on; " + notRenewedWhy + why + ")")
			}
		}
		a.stray = wantedRunning
	case nodescontrol.StateWaiting, nodescontrol.StatePulling, nodescontrol.StateStarting:
		a.stray = wantedRunning
	case nodescontrol.StateExited, nodescontrol.StateStopped:
		if isLive {
			a.token = clearToken(&row)
			clearRecreate(&row)
			row.RuntimeStatus, row.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil
			a.follow = followStopped
			if c.State == nodescontrol.StateExited && c.Wanted == "running" && !isLocalAdhoc(row) && starting(was) {
				row.RuntimeStatus, row.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), truncated(exitedText(c.ExitCode)+beforeItRan)
				a.follow = followFailed
			}
		} else if keepsToken {
			a.token = clearToken(&row)
		}
	case nodescontrol.StateFailed:
		if isLive {
			a.token = clearToken(&row)
			clearRecreate(&row)
			if s.pulledTooLate(c) {
				s.setWaiting(&row, nil, waitingText+": node "+c.Node.Target+" does not have the image any more, and the registry login of the container had ended")
				a.follow = followStopped
				break
			}
			row.RuntimeStatus, row.QueuedAt = apigen.WorkspaceRuntimeStatusFailed.String(), nil
			row.RuntimeError = truncated(cmp.Or(deref(c.Problem), "nodes-control could not start the container"))
			a.follow = followFailed
		} else if keepsToken {
			a.token = clearToken(&row)
		}
	case nodescontrol.StateGone:
		if !isLive {
			if keepsToken {
				a.token = clearToken(&row)
			}
			break
		}
		recent := row.ContainerGoneAt != nil && s.now().Sub(*row.ContainerGoneAt) < goneAgainWithin
		switch {
		case recent && (before.ContainerGeneration == nil || c.Generation >= *before.ContainerGeneration):
			a.token = clearToken(&row)
			clearRecreate(&row)
			row.RuntimeStatus, row.QueuedAt = apigen.WorkspaceRuntimeStatusFailed.String(), nil
			row.RuntimeError = truncated(fmt.Sprintf("the container on node %s is gone again: it was started again %s ago, and somebody removed it with Docker since",
				deref(row.Node), javaDuration(s.now().Sub(*row.ContainerGoneAt).Truncate(time.Second))))
			a.follow = followFailed
		case !recent:
			// The row names the generation that is asked for now: whoever still sees the one that went, another process say, leaves it alone.
			now, next := s.now().UTC(), max(*row.ContainerGeneration, c.Generation+1)
			row.ContainerGoneAt, row.ContainerGeneration = &now, &next
			a.restart = true
		}
	case nodescontrol.StateNodeAway:
		if isLive && !away {
			row.RuntimeError = truncated(fmt.Sprintf("%s: nodes-control has heard nothing of node %s since %s; the container most probably runs on",
				nodeAwayNote, deref(row.Node), c.StateSince.UTC().Format(time.RFC3339)))
		}
	}
	a.changed = row.RuntimeStatus != before.RuntimeStatus || deref(row.RuntimeError) != deref(before.RuntimeError) ||
		!sameInt(row.ContainerGeneration, before.ContainerGeneration) || !sameInt(row.OomKills, before.OomKills) ||
		!sameInt(row.ContainerOomGeneration, before.ContainerOomGeneration) ||
		deref(row.Node) != deref(before.Node) || a.token != "" || !sameTime(row.ContainerGoneAt, before.ContainerGoneAt)
	a.row = row
	if row.RuntimeStatus == was {
		a.left = s.leftOf(row)
	}
	return a
}

// afterContainer does what a written container state asks for, as after does for a lease.
func (s *Service) afterContainer(ctx context.Context, a *containerApplied, c nodescontrol.Container) {
	row := a.row
	if a.release {
		s.releaseContainer(ctx, row)
		return
	}
	if a.changed {
		s.changedHint(row.Repository().Key(), row.ID)
	}
	if a.clearRenewal {
		s.mu.Lock()
		delete(s.renewals, row.ID)
		delete(s.notRenewedFor, row.ID)
		s.mu.Unlock()
	}
	if a.clearedNotRenewed {
		s.mu.Lock()
		delete(s.notRenewedFor, row.ID)
		s.mu.Unlock()
		s.agentsOfRowChanged(ctx, row.ID)
	}
	if a.pullFailedWhy != "" {
		s.noteRenewalFailed(row.ID, s.newImage(), c.Generation)
		s.mu.Lock()
		isNew := s.notRenewedFor[row.ID] != a.pullFailedWhy
		s.notRenewedFor[row.ID] = a.pullFailedWhy
		s.mu.Unlock()
		if isNew {
			s.log().Warn("a workspace is not renewed, and its old container runs on", "workspace", row.ID, "node", deref(row.Node), "why", a.pullFailedWhy)
		}
		if a.changed {
			s.agentsOfRowChanged(ctx, row.ID)
		}
	}
	if a.token != "" {
		s.Tokens.Delete(ctx, a.token)
	}
	if a.oomRise > 0 {
		var oomKills int64
		if row.OomKills != nil {
			oomKills = *row.OomKills
		}
		s.log().Warn("workspace container hit OOM kill",
			"workspace", row.ID,
			"container", c.ID,
			"node", cmp.Or(deref(row.Node), c.Node.Target),
			"memoryMb", c.EffectiveMemoryMb(),
			"requestedMemoryMb", c.MemoryMb,
			"oomKills", oomKills,
		)
		s.tellOOM(ctx, row, "node "+cmp.Or(deref(row.Node), c.Node.Target), a.oomRise)
	}
	if a.held {
		s.log().Info("the maintenance of its node stops a workspace", "workspace", row.ID, "node", deref(row.Node), "why", deref(row.RuntimeError))
	}
	if a.goesOn {
		s.log().Info("a workspace goes on after the maintenance of its node", "workspace", row.ID, "node", deref(row.Node), "generation", c.Generation)
		if starting(row.RuntimeStatus) && a.follow == followNothing && !s.Registry.Connected(row.ID) {
			s.forgetProvision(row.ID) // a wait from before begins anew, with all its time (awaitDaemon)
		}
	}
	s.mu.Lock()
	process := s.starts[row.ID]
	s.mu.Unlock()
	switch a.follow {
	case followAwaitDaemon:
		s.tellWithout(row.ID, c.Node.Target)
		containerRuns(process, "nodes-control reports the container running on node "+c.Node.Target+".")
		h := homeOf(row)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.awaitDaemon(s.background(), row.ID, h)
		}()
	case followStopped:
		why := "the container stopped"
		if c.State == nodescontrol.StateExited {
			why = exitedText(c.ExitCode)
		} else if c.State == nodescontrol.StateFailed {
			why = "the node does not have its image any more; it is started again"
		}
		s.abandonStart(row.ID, upperFirst(why)+".", true)
		s.containerStopped(ctx, row.ID, row.Repository().Key(), "", why)
		if waitsToStart(row) {
			s.wakeWaiting()
		}
	case followFailed:
		s.announceFailed(ctx, row)
		s.abandonStart(row.ID, deref(row.RuntimeError), true)
	}
	if a.left != nil {
		s.endLeftOver(row, *a.left)
	}
	if a.restart {
		s.restartGone(ctx, row, c)
	}
	if a.stray {
		s.log().Info("stopping a container whose workspace does not run", "workspace", row.ID, "container", c.ID, "state", c.State)
		if _, err := s.Containers.StopContainer(ctx, c.ID); err != nil {
			s.log().Warn("could not stop a container whose workspace does not run; the watch asks again", "container", c.ID, "error", err)
		}
	}
}

// containerRuns narrates, in the start's process if there is one, that its container runs: the checkout is next.
func containerRuns(process *Process, line string) {
	if process == nil {
		return
	}
	process.SettleSegment(segQueued, true)
	process.AppendLine(segContainer, line)
	process.SettleSegment(segContainer, true)
	process.OpenSegment(segClone)
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}

// restartGone starts a gone container again, once: a new generation with the same volumes. When no node
// has the memory now, the row is STOPPED with "no space available", as a start would leave it, and its start
// waits where that of a start would; any other
// failure is asked again on the watch's next pass. A row that has another start or generation by then is left alone.
func (s *Service) restartGone(ctx context.Context, row store.Workspace, c nodescontrol.Container) {
	got, err := s.startAgain(ctx, row, c)
	ctx = context.WithoutCancel(ctx) // else the end of this process loses what became of it
	noSpace := nodescontrol.Is(err, nodescontrol.CodeNoSpace) || nodescontrol.Is(err, nodescontrol.CodeNodeUnfit)
	p, _ := nodescontrol.AsProblem(err)
	p = closedBy(p)
	forDesk := noSpace && p.OthersFirst
	closed := noSpace && len(p.Maintenance) > 0 // it waits for the end of that, on every node
	// Refused for memory where the percentages apply, it waits for it as a start does (allotments.go). Refused for the desk it waits on
	// every node: without the desk it would run. A warm standby never queues.
	waits := !row.Standby && (forDesk || closed || nodescontrol.Is(err, nodescontrol.CodeNoSpace) && s.mayApply(ctx, deref(row.Node)))
	if !row.Standby && nodescontrol.Is(err, nodescontrol.CodeNoSpace) && !closed && row.Node != nil {
		s.preemptStandbyOnNode(ctx, *row.Node, "memory pressure restarting workspace "+row.WorkspaceID)
	}
	if waits && !forDesk && !closed {
		s.noteAsked(row.ID)
	}
	var was, token string
	written := false
	txErr := s.tx(ctx, func(q *store.Queries) error {
		w, err2 := q.LockWorkspace(ctx, row.ID)
		if err2 != nil || w.ContainerID == nil || w.ContainerID.String() != c.ID || w.Status != apigen.WorkspaceStatusActive.String() ||
			!sameInt(w.ContainerGeneration, row.ContainerGeneration) || deref(w.CommissionedTokenID) != deref(row.CommissionedTokenID) {
			return err2
		}
		written = true
		switch {
		case err == nil:
			g := got.Generation
			w.ContainerGeneration = &g
		case noSpace:
			was, token = w.RuntimeStatus, clearToken(&w)
			clearRecreate(&w)
			w.RuntimeStatus, w.QueuedAt, w.ContainerGoneAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
			w.RuntimeError = truncated(noSpaceText([]*nodescontrol.Problem{p}, nil))
			if waits {
				refusals := []*nodescontrol.Problem{p}
				if !closed {
					refusals[0] = toldByShare(p, deref(w.Node), nil)
				}
				s.setWaiting(&w, nil, noSpaceText(refusals, nil)+waitsOn(refusals))
			}
		default:
			w.ContainerGeneration, w.ContainerGoneAt = &c.Generation, nil
		}
		_, err2 = q.UpdateWorkspace(ctx, updateOf(w))
		return err2
	})
	if txErr != nil && !errors.Is(txErr, pgx.ErrNoRows) {
		s.log().Warn("could not write the restart of a gone container", "workspace", row.ID, "error", txErr)
	}
	if !written || txErr != nil {
		return
	}
	switch {
	case err == nil:
		s.log().Info("a workspace's container was gone; it was started again with the same volumes", "workspace", row.ID,
			"container", c.ID, "generation", got.Generation)
	case noSpace:
		s.log().Info("a workspace's container was gone, and no node has the memory to start it again", "workspace", row.ID, "error", err)
		s.Tokens.Delete(ctx, token)
		s.changedHint(row.Repository().Key(), row.ID)
		if live(was) {
			s.abandonStart(row.ID, "The container is gone.", true)
			s.containerStopped(ctx, row.ID, row.Repository().Key(), "", "the container is gone, and no node has the memory to start it again")
		}
	default:
		s.log().Warn("could not start a gone container again; the watch asks again", "workspace", row.ID, "container", c.ID, "error", err)
	}
}

// containerMissing is a row whose container nodes-control does not list: when nodes-control does not
// know it either, the row is STOPPED without it, and its next start gets a new placement. It answers
// whether the row moved.
func (s *Service) containerMissing(ctx context.Context, row store.Workspace) bool {
	id := *row.ContainerID
	c, found, err := s.Containers.GetContainer(ctx, id.String())
	if err != nil {
		return false
	}
	if found {
		return s.applyContainer(ctx, c) == changed
	}
	var was, token string
	moved := false
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if err != nil || w.ContainerID == nil || *w.ContainerID != id {
			return err
		}
		// A directory has not ended with that, since nobody asked for it: the next container gets it again.
		with := "an empty /workspace"
		if _, err := q.FindUsedWorkspaceDirectory(ctx, w.ID); err == nil {
			with = "the same /workspace"
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		was, token = w.RuntimeStatus, clearToken(&w)
		clearContainer(&w)
		if w.Status == apigen.WorkspaceStatusActive.String() {
			if live(was) {
				w.RuntimeStatus, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil
				w.RuntimeError = truncated(containerUnknown + "; the next start places a new one, with " + with)
			}
			clearRecreate(&w)
		}
		moved = true
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil || !moved {
		return false
	}
	s.log().Info("nodes-control does not know a workspace's container any more", "workspace", row.ID, "container", id, "was", was)
	s.Tokens.Delete(ctx, token)
	s.changedHint(row.Repository().Key(), row.ID)
	if row.Status == apigen.WorkspaceStatusActive.String() && live(was) {
		s.abandonStart(row.ID, "The container is gone.", true)
		s.containerStopped(ctx, row.ID, row.Repository().Key(), "", "nodes-control does not know the container any more")
	}
	return true
}

// ReconcileContainers is the container watch's pass: every row that names a container is compared with
// what nodes-control lists of this service, a resolved row's container is given up, and a container of
// this service that no row names is given up once it is older than containerOrphanAfter.
func (s *Service) ReconcileContainers(ctx context.Context) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	rows, err := s.q.ListWorkspacesWithContainer(ctx)
	if err != nil {
		s.log().Warn("could not read the workspaces with a container", "error", err)
		return
	}
	if len(rows) == 0 {
		if listed, err := s.q.ListPlacementNodes(ctx); err != nil || len(listed) == 0 {
			return
		}
	}
	if _, err := s.followNodes(ctx); err != nil {
		s.log().Debug("could not compare the names of the nodes; the next pass does", "error", err)
	}
	listed, err := s.Containers.ListContainers(ctx, Consumer)
	if err != nil {
		s.log().Debug("could not list this service's containers; the next pass asks again", "error", err)
		return
	}
	byID := map[string]nodescontrol.Container{}
	for _, c := range listed {
		if id := parseUUID(c.ID); id != nil {
			byID[id.String()] = c
		}
	}
	named := map[string]bool{}
	moved := false
	for _, row := range rows {
		id := row.ContainerID.String()
		named[id] = true
		c, ok := byID[id]
		switch {
		case ok:
			moved = s.applyContainer(ctx, c) == changed || moved
			s.reconcileWorkerContainerMemory(ctx, row, c)
		case row.Status != apigen.WorkspaceStatusActive.String():
			s.releaseContainer(ctx, row)
		case row.Node != nil:
			moved = s.containerMissing(ctx, row) || moved
		}
	}
	cutoff := s.now().Add(-containerOrphanAfter)
	for id, c := range byID {
		if named[id] || c.Wanted == "ended" || c.Consumer != Consumer || c.RequestedAt.IsZero() || c.RequestedAt.After(cutoff) {
			continue
		}
		if s.KeepContainer != nil && s.KeepContainer(id) {
			continue
		}
		s.log().Info("giving up a container no workspace names", "container", id, "reference", deref(c.Reference), "node", c.Node.Target)
		if _, err := s.Containers.GiveUpContainer(ctx, id); err != nil {
			s.log().Warn("could not give up a container no workspace names", "container", id, "error", err)
		}
	}
	if s.CleanupSignIns != nil {
		s.CleanupSignIns(ctx)
	}
	for _, row := range rows {
		if !row.ProjectAgents || row.Status != apigen.WorkspaceStatusActive.String() {
			continue
		}
		went, err := s.deskElsewhere(ctx, row.ID)
		if err != nil {
			s.log().Warn("could not have a desk leave its node in maintenance; the next pass tries it again", "workspace", row.ID, "error", err)
		}
		moved = moved || went
	}
	if moved {
		s.Agents.Kick()
	}
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}
