package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The image first (qits-5834). A container that runs is stopped for a new one only once the node has the image, so that the workspace
// is without a container for seconds and not for a pull. nodes-control has no call for a pull. So a job of the smallest size is
// requested with the image, whose program ends at once: when it has ended, the image is there. It is asked for only where it fits beside
// everything else, and where no desk waits for its memory. A pull runs in the background and is shared by all who need the image on that node.
//
//	the renewal of a desk    ImageReady answers the scheduler of the agents at once. What fails is tried again, and the row says why
//	a recreate               goes on in the background when the pull takes longer than its caller waits (recreateAfterPull). When it
//	                         ends without a new container, the row says why (noteNotRecreated)
//
// All of it is in memory: when the process ends during a pull, the old container runs on. The scheduler of the next process begins
// anew, a recreate has to be asked for again, and the watch gives up the job (containerOrphanAfter).

const (
	// pullMemoryMb is what the job may use: the least that nodes-control takes.
	pullMemoryMb = 16
	// pullSuffix ends the reference of the job. It counts as a preparation (isPreparation).
	pullSuffix = " image preparation"
	// pullAgain is the time between two pulls for a renewal when the first one failed.
	pullAgain = 5 * time.Minute
	// pulledFor is how long an image that was pulled is taken to be on its node still. The nodes keep an unused one for longer.
	pulledFor = time.Hour
	// pullRefusedFor is how long a renewal waits for the memory of the job. Then the old container is stopped first, as before.
	pullRefusedFor = time.Hour
	// notRenewed starts the runtime detail of a RUNNING row whose new image is not on its node.
	notRenewed = "not renewed yet"
	// notRenewedWhy is what comes before the reason in it.
	notRenewedWhy = "it is tried again ("
	// notRecreatedNote starts the runtime detail of a RUNNING row whose recreate ended without a new container.
	notRecreatedNote = "not recreated"
	// codeImageNotPulled: the container was not recreated, since its node could not get the image.
	codeImageNotPulled = "WORKSPACE_IMAGE_NOT_PULLED"
)

// noRoomToPull is why the job was not asked for: this service sees no memory for it.
type noRoomToPull struct{ why string }

func (e *noRoomToPull) Error() string { return e.why }

// imagePull is one pull of an image onto a node. err and ended are there once done is closed.
type imagePull struct {
	done  chan struct{}
	err   error
	ended time.Time
	// refusedSince is since when there has been no memory for it, over all tries; zero when there was.
	refusedSince time.Time
}

func (p *imagePull) isDone() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// imageOn is the pull of image onto node: the one that runs or was done lately, else a new one. One that failed is not tried again within again.
func (s *Service) imageOn(rowID int64, node, image string, again time.Duration) *imagePull {
	now, key := s.now(), node+" "+image
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.pulls[key]
	if last != nil {
		if !last.isDone() {
			return last
		}
		keep := again
		if last.err == nil {
			keep = pulledFor
		}
		if now.Before(last.ended.Add(keep)) {
			return last
		}
	}
	for k, p := range s.pulls { // of images from before
		if p.isDone() && !now.Before(p.ended.Add(2*pulledFor)) {
			delete(s.pulls, k)
		}
	}
	p := &imagePull{done: make(chan struct{})}
	s.pulls[key] = p
	base := s.base
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, cancel := context.WithTimeout(base, s.pullWithin)
		defer cancel()
		err := errors.New("the pull ended on a fault in qits-workspaces")
		defer func() {
			if r := recover(); r != nil {
				s.startBroke(rowID, r)
			}
			p.err, p.ended = err, s.now()
			var none *noRoomToPull
			if errors.As(err, &none) {
				p.refusedSince = p.ended
				if last != nil && !last.refusedSince.IsZero() {
					p.refusedSince = last.refusedSince
				}
			}
			close(p.done)
			s.Agents.Kick()
		}()
		err = s.pullImage(ctx, rowID, node, image)
	}()
	return p
}

// pullImage has node get the image, and answers nil once it is there.
func (s *Service) pullImage(ctx context.Context, rowID int64, node, image string) error {
	req := nodescontrol.Request{Consumer: Consumer, Reference: workKey(rowID) + pullSuffix, MemoryMb: pullMemoryMb, Node: node,
		Image: image, Entrypoint: []string{"true"}, User: "1000", Restart: &nodescontrol.Restart{Policy: "no"}, Job: true}
	login, forget := s.imageLogin(ctx, req.Reference, node, image)
	defer forget()
	req.RegistryLogin = login
	id, began := s.jobID(req), s.now()
	err := s.lockedNode(ctx, node, func(*store.Queries) error {
		room, err := s.measure(ctx, nil)
		if err != nil {
			return err
		}
		if why := room.noRoomToPull(s, node); why != "" {
			return &noRoomToPull{why}
		}
		_, _, err = s.Containers.PutContainer(ctx, id, req)
		s.jobRefused(req, id, err)
		return err
	})
	var none *noRoomToPull
	if _, no := nodescontrol.AsProblem(err); no || errors.As(err, &none) {
		return err // there is no job
	}
	defer func() {
		bg, done := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
		defer done()
		if _, err := s.Containers.GiveUpContainer(bg, id); err != nil {
			s.log().Warn("could not give up the container that an image was pulled with; the container watch will", "container", id, "workspace", rowID, "error", err)
		}
	}()
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("node %s did not get the image %s within %s", node, image, javaDuration(s.pullWithin))
		case <-time.After(s.pause):
		}
		c, found, err := s.Containers.GetContainer(ctx, id)
		switch {
		case err != nil:
			continue
		case !found:
			return fmt.Errorf("nodes-control does not know the container any more that node %s got the image with", node)
		}
		switch c.State {
		case nodescontrol.StateExited:
		case nodescontrol.StateFailed:
			// One that was made and could not be started has its image.
			if !strings.Contains(deref(c.Problem), notStarted) {
				return fmt.Errorf("node %s: %s", node, deref(c.Problem))
			}
		case nodescontrol.StateGone, nodescontrol.StateStopped, nodescontrol.StateEnding:
			return fmt.Errorf("the container that node %s got the image with is %s", node, c.State)
		default:
			continue
		}
		s.log().Info("a node has the image for a new container", "node", node, "image", image, "workspace", rowID, "took", s.now().Sub(began).Round(time.Millisecond).String())
		return nil
	}
}

// notStarted is how nodes-control says that a container was made and did not start; its contract has no code for it.
const notStarted = "the container could not be started"

// noRoomToPull says why no job may be asked for on node, "" when it may. What nodes-control has to tell, as of a node that is away, its
// own answer says.
func (m measured) noRoomToPull(s *Service, node string) string {
	if c := m.claims[node]; c.desks > 0 {
		return "what node " + node + " has free is kept for " + c.who
	}
	r := m.whole(s, node)
	if r.unfit != "" {
		return ""
	}
	free := r.free
	for _, res := range m.resources {
		if res.Target == node && res.ContainerMemory != nil {
			free = min(free, res.ContainerMemory.FreeBytes) // what nodes-control itself goes by
		}
	}
	if free < pullMemoryMb*mib {
		return fmt.Sprintf("node %s has less than the %d MiB free that a pull takes", node, pullMemoryMb) // no figure that moves: a new text is told anew
	}
	return ""
}

func (s *Service) newImage() string {
	return workspaceImage(s.Settings.Domain, s.Settings.ImageVersion)
}

// ImageReady tells the scheduler of the agents whether the row's container may be stopped for a new one: its node has the image, or there
// is nothing to pull. It does not wait: the first question begins the pull, and the agents are looked at again when that has ended.
func (s *Service) ImageReady(ctx context.Context, rowID int64) (bool, error) {
	row, err := s.q.GetWorkspace(ctx, rowID)
	if err != nil {
		return false, err
	}
	if s.Containers == nil || row.LeaseID != nil || !placedOnNodes(row) || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return true, nil
	}
	// The image may be there, but the node starts no container now.
	if m, err := s.maintenanceOf(ctx, *row.Node); err != nil {
		return false, s.noteNotRenewed(ctx, row, "nodes-control could not be asked ("+err.Error()+")")
	} else if m != nil {
		if isStoppedByMaintenance(row) {
			return false, nil
		}
		return false, s.noteNotRenewed(ctx, row, inMaintenance(*row.Node, m))
	}
	p := s.imageOn(rowID, *row.Node, s.newImage(), pullAgain)
	if !p.isDone() {
		return false, nil
	}
	if p.err == nil {
		return true, s.noteNotRenewed(ctx, row, "")
	}
	var none *noRoomToPull
	if errors.As(p.err, &none) && !s.now().Before(p.refusedSince.Add(pullRefusedFor)) {
		if fits, err := s.fitsAgain(ctx, row); err != nil || fits {
			if fits {
				s.log().Warn("a workspace is renewed without its new image on the node: there was no memory to pull it first", "workspace", rowID,
					"node", *row.Node, "since", p.refusedSince, "why", none.why)
			}
			return fits, err
		}
	}
	return false, s.noteNotRenewed(ctx, row, p.err.Error())
}

// onceEnded is m as it will be once the container has ended that it was measured without: what that uses now is available then. nodes-control's
// percentages count it already (share.ownMb).
func (m measured) onceEnded() measured {
	m.resources = slices.Clone(m.resources)
	for i, r := range m.resources {
		if r.Target == m.ownNode && r.Memory != nil {
			memory := *r.Memory
			memory.AvailableBytes += m.ownUsed
			m.resources[i].Memory = &memory
		}
	}
	return m
}

// fitsAgain tells whether the row's node has the memory for its next container once the present one has ended.
func (s *Service) fitsAgain(ctx context.Context, row store.Workspace) (bool, error) {
	mb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return false, err
	}
	room, err := s.measure(ctx, &row)
	return err == nil && room.onceEnded().takes(s, *row.Node, int64(mb)*mib), err
}

// takes tells whether node can take a container of size bytes now.
func (m measured) takes(s *Service, node string, size int64) bool {
	return m.room(s, node).unfit == "" && noRoomOn(m, s, node, size) == nil
}

// noteNotRenewed has the RUNNING row say why it still has its old container, "" for nothing any more. It is logged when it is new, also
// when the row says something else, which stays.
func (s *Service) noteNotRenewed(ctx context.Context, row store.Workspace, why string) error {
	var note *string
	if why != "" {
		what := "its new image is not on the node"
		if strings.HasPrefix(why, "node "+deref(row.Node)+" is in maintenance ") {
			what = "its node takes no new container now"
		}
		note = truncated(notRenewed + ": " + what + ", and the old container runs on; " + notRenewedWhy + why + ")")
	}
	written, other := false, false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || deref(w.RuntimeError) == deref(note) {
			return err
		}
		if other = w.RuntimeError != nil && !isNotRenewed(w) && !isNotRecreated(w); other {
			return nil
		}
		w.RuntimeError, written = note, true
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	isNew := s.notRenewedFor[row.ID] != why
	if s.notRenewedFor[row.ID] = why; why == "" {
		delete(s.notRenewedFor, row.ID)
	}
	s.mu.Unlock()
	if why != "" && (written || other && isNew) {
		s.log().Warn("a workspace is not renewed, and its old container runs on", "workspace", row.ID, "node", deref(row.Node), "why", why)
	}
	if written {
		s.changedHint(row.Repository().Key(), row.ID)
		s.agentsOfRowChanged(ctx, row.ID)
	}
	return nil
}

// isNotRenewed tells whether the row says that it still has its old container.
func isNotRenewed(row store.Workspace) bool {
	return strings.HasPrefix(deref(row.RuntimeError), notRenewed)
}

// hasItsImage tells whether the RUNNING row's daemon is the one of the present image, and nobody asked for another container: then nothing
// asks for its renewal any more, as after the image went back to the one before. What this process does not know counts as no.
func (s *Service) hasItsImage(row store.Workspace) bool {
	info, ok := s.Registry.Info(row.ID)
	return ok && row.RecreateRequestedAt == nil && info.Version != "" && info.Version == strings.TrimSpace(s.Settings.ImageVersion)
}

// --- a recreate ------------------------------------------------------------------------------------

// recreating is a recreate that waits for its image. out and err are there once done is closed.
type recreating struct {
	row     store.Workspace
	asked   time.Time
	process *Process
	done    chan struct{}
	out     Recreation
	err     error
	// why is the reason for the row where err does not say it.
	why string
}

// isNotRecreated tells whether the row says that its last recreate ended without a new container.
func isNotRecreated(row store.Workspace) bool {
	return strings.HasPrefix(deref(row.RuntimeError), notRecreatedNote)
}

// noteNotRecreated has the row say why r ended without a new container, since its caller may have had the answer long before. It does so
// only while the row still has the container of then: what a start or a stop wrote stays. So does what says the same or more: a renewal that
// is put off, a node that is away, a maintenance. ctx may be over, as at the end of the service.
func (s *Service) noteNotRecreated(ctx context.Context, r *recreating) {
	why := r.why
	if refused, ok := AsRefusal(r.err); ok && why == "" {
		why = refused.why
	}
	if why == "" && r.err != nil {
		why = strings.TrimSuffix(strings.TrimPrefix(r.err.Error(), "Cannot recreate workspace '"+r.row.WorkspaceID+"': "), ".")
	}
	if why == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
	defer cancel()
	written := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, r.row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || w.Status != apigen.WorkspaceStatusActive.String() || !sameRun(r.row, w) ||
			w.RuntimeError != nil && !isNotRecreated(w) && !IsAgentKill(w.RuntimeError) {
			return err
		}
		w.RuntimeError, written = truncated(fmt.Sprintf("%s (asked for %s): %s; the old container runs on. Recreate it again", notRecreatedNote,
			r.asked.UTC().Format("2006-01-02 15:04 UTC"), why)), true
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		s.log().Warn("a workspace could not say why it was not recreated", "workspace", r.row.ID, "why", why, "error", err)
		return
	}
	if written {
		s.changedHint(r.row.Repository().Key(), r.row.ID)
		s.agentsOfRowChanged(ctx, r.row.ID)
	}
}

// nextNode is the node that the container of the row would go to after a recreate, as far as that can be told while the old one runs. ""
// is when that cannot be told, or is no node, and why is then the reason, "" when there is no container that a pull would keep running. A
// refusal is for a row whose own node cannot be asked: its old container stays, since nobody could tell what becomes of the next one.
// With a wrong guess the image is pulled after the stop, as before.
func (s *Service) nextNode(ctx context.Context, row store.Workspace) (node, why string, refused error) {
	if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return "", "", nil
	}
	if row.Adhoc {
		return "", "it goes to a lease", nil
	}
	unknown := func(why string) (string, string, error) {
		if !placedOnNodes(row) {
			return "", why, nil
		}
		return "", "", notRecreated(row.ID, why)
	}
	if nodes, err := s.placesOnNodes(ctx); err != nil {
		return unknown("the placement nodes could not be read (" + err.Error() + ")")
	} else if !nodes {
		return "", "it goes to a lease", nil
	}
	room, err := s.measure(ctx, &row)
	if err != nil {
		return unknown("nodes-control could not be asked (" + err.Error() + ")")
	}
	room = room.onceEnded()
	if placedOnNodes(row) {
		if own := room.whole(s, *row.Node); own.unfit != "" {
			return unknown(own.unfit)
		} else if own.room == nil {
			return unknown(own.keeps)
		}
	}
	anew := row
	anew.Node = nil // the placement is given up
	cands, _, err := s.candidates(ctx, anew)
	if err != nil {
		return unknown("the nodes could not be read (" + err.Error() + ")")
	}
	mb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return unknown("its memory could not be told (" + err.Error() + ")")
	}
	if to := s.firstWithRoom(ctx, row, room, cands, int64(mb)*mib); to != "" {
		return to, "", nil
	}
	return "", "no node can take the next container now", nil
}

// recreateAfterPull recreates the row's container once node has the image. The caller gets the outcome when it is there within
// answerWithin, else the process that goes on telling. A second recreate meanwhile joins the first when that is for the same container.
func (s *Service) recreateAfterPull(ctx context.Context, row store.Workspace, node, by string) (Recreation, error) {
	waits := func() *recreating { // s.mu is held
		if r := s.recreates[row.ID]; r != nil && sameRun(r.row, row) {
			return r
		}
		return nil // one for a container from before finds that out itself
	}
	s.mu.Lock()
	r := waits()
	s.mu.Unlock()
	if r == nil {
		mine := &recreating{row: row, asked: s.now(), process: s.Processes.Begin(row.ID), done: make(chan struct{})}
		s.mu.Lock()
		if r = waits(); r == nil {
			r, s.recreates[row.ID] = mine, mine
		}
		s.mu.Unlock()
		if r != mine {
			mine.process.CompleteNoOp(segQueued, "The workspace is being recreated already.")
		} else {
			own, cancel := context.WithCancel(context.WithoutCancel(ctx))
			stop := context.AfterFunc(s.background(), cancel) // the service ends
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer cancel()
				defer stop()
				defer func() {
					if f := recover(); f != nil {
						r.err = errors.New(s.startBroke(row.ID, f))
						r.why = fmt.Sprintf("a fault in qits-workspaces (%v)", f)
						r.process.FailProvision(r.err.Error())
					}
					s.noteNotRecreated(own, r) // before done, so that whoever gets the refusal finds it on the row
					s.mu.Lock()
					if s.recreates[row.ID] == mine {
						delete(s.recreates, row.ID)
					}
					s.mu.Unlock()
					close(r.done)
				}()
				r.out, r.err = s.recreateOncePulled(own, r, node, by)
			}()
		}
	}
	t := time.NewTimer(s.answerWithin)
	defer t.Stop()
	select {
	case <-r.done:
		return r.out, r.err
	case <-ctx.Done():
	case <-t.C:
	}
	return Recreation{ProcessID: r.process.ID}, nil
}

func (s *Service) recreateOncePulled(ctx context.Context, r *recreating, node, by string) (Recreation, error) {
	row, process := r.row, r.process
	same := Recreation{ProcessID: process.ID}
	process.AppendLine(segQueued, "Node "+node+" gets the image of the new container. The old container runs on until it is there.")
	p := s.imageOn(row.ID, node, s.newImage(), 0)
	select {
	case <-p.done:
	case <-ctx.Done():
	}
	ends := func() bool {
		if ctx.Err() == nil && s.background().Err() == nil {
			return false
		}
		r.why = "qits-workspaces was stopped meanwhile"
		process.FailProvision(serviceStopped + "; the old container runs on. Recreate it again.")
		return true
	}
	if ends() {
		return same, nil
	}
	var none *noRoomToPull
	switch {
	case errors.As(p.err, &none):
		process.AppendLine(segQueued, "The old container is stopped first: "+none.why+".")
		s.log().Info("a workspace is recreated without its image on the node: there is no memory to pull it first", "workspace", row.ID, "node", node, "why", none.why)
	case p.err != nil:
		why := fmt.Sprintf("Workspace %d is not recreated, and its old container runs on: its image could not be pulled (%s)", row.ID, p.err.Error())
		s.log().Warn("a workspace is not recreated: its image could not be pulled, and its old container runs on", "workspace", row.ID, "node", node, "why", p.err.Error())
		process.FailProvision(why)
		return Recreation{}, &Refusal{Status: http.StatusConflict, Code: codeImageNotPulled, Message: why, why: "its image could not be pulled (" + p.err.Error() + ")"}
	}
	// The pull may have taken minutes.
	now, err := s.requireActive(ctx, row.ID)
	if err == nil && !sameRun(row, now) {
		process.CompleteNoOp(segQueued, "The workspace was started or stopped meanwhile — nothing to recreate.")
		return same, nil
	}
	if err == nil {
		if refused := s.refusal(ctx, row.ID, "'"+row.WorkspaceID+"'", "recreate", false); refused != nil {
			err = refused
		}
	}
	if err == nil {
		err = s.staysFor(ctx, now) // one may have begun since
	}
	if ends() {
		return same, nil
	}
	ctx = context.WithoutCancel(ctx) // no end of the service comes between the end of the old container and the note of the next start
	if err == nil {
		err = s.deleteOnTarget(ctx, now, reason("recreate", by), true)
	}
	if err != nil {
		process.FailProvision(err.Error())
		return Recreation{}, err
	}
	s.mu.Lock()
	if s.waiting[row.ID] == nil {
		s.waiting[row.ID] = process // it narrates the start too
	}
	s.mu.Unlock()
	out, err := s.startRecreated(ctx, row.ID)
	if out.ProcessID != process.ID {
		if err != nil {
			process.FailProvision(err.Error())
		} else {
			process.CompleteNoOp(segQueued, "The workspace is starting already.")
		}
	}
	return out, err
}

// sameRun tells whether the row still has the running container that it had.
func sameRun(was, now store.Workspace) bool {
	return now.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() && deref(idText(was.LeaseID)) == deref(idText(now.LeaseID)) &&
		deref(idText(was.ContainerID)) == deref(idText(now.ContainerID)) && sameInt(was.ContainerGeneration, now.ContainerGeneration)
}

// --- the time without a container --------------------------------------------------------------------

// noteWithout notes that the row's running container on nodes-control was ended now.
func (s *Service) noteWithout(rowID int64) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.without[rowID] = now
}

// tellWithout logs how long the row was without a container, now that the next one runs.
func (s *Service) tellWithout(rowID int64, node string) {
	s.mu.Lock()
	since, ok := s.without[rowID]
	delete(s.without, rowID)
	s.mu.Unlock()
	if ok {
		s.log().Info("a workspace has a container again", "workspace", rowID, "node", node, "without", s.now().Sub(since).Round(time.Millisecond).String())
	}
}
