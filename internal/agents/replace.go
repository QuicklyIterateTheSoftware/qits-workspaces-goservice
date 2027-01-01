package agents

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The replace of an ad-hoc workspace's container (qits-4990). The workspace
// image is pinned when its lease is issued and a running container is never
// replaced, so a released daemon fix never reaches it by itself. The leader
// asks for it: the lease ends and a new one begins, on the current image, and
// every agent that ran keeps running and is started again by the new daemon
// on its own session, with what it still had to hear.

// The refusals of a replace.
const (
	// CodeAdhocDaemonCurrent: the daemon is the image's already, or none is connected to tell.
	CodeAdhocDaemonCurrent = "ADHOC_DAEMON_CURRENT"
	// CodeAdhocAgentBusy: an agent of the workspace is mid-turn, or it is not known that it is not.
	CodeAdhocAgentBusy = "ADHOC_AGENT_BUSY"
)

// replaceHold is how long the agents of a replaced container wait for the
// new one's daemon. After it the scheduler takes the workspace as stopped and
// writes them STOPPED, as for any other stop.
const replaceHold = 30 * time.Minute

// cutOffTurn is what an agent hears whose turn a forced replace cut off.
const cutOffTurn = "(your workspace was updated while you were working: go on; what ran in the background is gone)"

// ReplaceAdhoc replaces the container of the agent's workspace with one of
// the current image. It refuses while the daemon is current and, without
// force, while an agent is mid-turn; with force that turn is cut off and the
// agent is told to go on (qits-5151). One that finds the last lease still ending answers
// lifecycle.CodeStillStopping, and asked again, goes on where it stopped.
func (s *Service) ReplaceAdhoc(ctx context.Context, leader AdhocCaller, ref string, force bool, by string) (AdhocAgent, error) {
	s.adhocLock.Lock()
	defer s.adhocLock.Unlock()
	// No pass drives the workspace's agents halfway through.
	s.passLock.Lock()
	defer s.passLock.Unlock()
	a, w, err := s.ownAdhoc(ctx, leader, ref)
	if err != nil {
		return AdhocAgent{}, err
	}
	if !s.replaceBegun(w.ID) {
		version, outdated := s.adhocDaemon(w.ID)
		if !outdated {
			why := "No daemon is connected for workspace " + w.WorkspaceID + ", so there is nothing to replace."
			if version != nil {
				why = "The daemon of workspace " + w.WorkspaceID + " is " + *version + ", the image's own; there is nothing to replace."
			} else if s.daemonLive(w.ID) {
				why = "The daemon of workspace " + w.WorkspaceID + " says no version, so it cannot be told outdated."
			}
			return AdhocAgent{}, conflict(CodeAdhocDaemonCurrent, why)
		}
		why, err := s.busyForReplace(ctx, w.ID)
		if err != nil {
			return AdhocAgent{}, err
		}
		if why != "" && !force {
			return AdhocAgent{}, conflict(CodeAdhocAgentBusy, why+" No container is replaced in the middle of a turn; try again once it is idle.")
		}
		// Read before the lease ends: with the daemon goes what it said of its agents.
		cutOff, err := s.midTurn(ctx, w.ID)
		if err != nil {
			return AdhocAgent{}, err
		}
		// The lease ends first: one that does not end leaves the agents to the
		// daemon that still runs them. No pass runs between the stop and the
		// restart, passLock is held.
		s.markReplace(w.ID, *version, nil, nil, nil, cutOff)
		if err := s.Lifecycle.StopAdhoc(ctx, w.ID, by); err != nil {
			s.unmarkReplace(w.ID)
			s.Kick()
			return AdhocAgent{}, err
		}
		s.log().Info("an ad-hoc workspace's container is replaced: its daemon is not the image's", "workspace", w.ID,
			"daemon", deref(version), "image", s.ImageVersion, "force", force, "cutOff", len(cutOff))
	}
	// Again when asked again: the replace stays begun, so a restart that failed
	// after the stop is finished here, and while it is begun no new daemon has
	// connected to start them.
	if err := s.restartOnNewDaemon(ctx, w.ID, by); err != nil {
		return AdhocAgent{}, err
	}
	// The old lease may still be ending: that refusal is the caller's to ask again.
	if _, err := s.Lifecycle.StartAdhoc(ctx, w.ID); err != nil {
		return AdhocAgent{}, err
	}
	s.changed(w.Repository().Key(), &w.ID, TopicAgents)
	s.Kick()
	return s.adhocByID(ctx, a.ID)
}

// busyForReplace says which agent of the workspace may be mid-turn, "" when
// none. One whose harness runs must rest (IDLE, or a minute later WAITING without
// a dialog) with no message to it on its way; an unknown activity is busy.
func (s *Service) busyForReplace(ctx context.Context, rowID int64) (string, error) {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return "", err
	}
	for _, a := range live {
		if a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil {
			continue // no harness runs
		}
		name := "The agent " + deref(a.AgentName)
		if saidStands(a) && a.SaidAt != nil {
			return name + " is still being told a message.", nil
		}
		st, ok := s.activity.reportedOf(a)
		switch {
		case !ok:
			return name + " has not said that it is idle.", nil
		case s.activity.dialog(a):
			return name + " asks a person something.", nil
		case !s.rests(a):
			return name + " is " + st + ".", nil
		}
	}
	return "", nil
}

// midTurn are the workspace's agents that work now, also when only their own
// background work runs. One that rests, asks a person something or has said
// nothing is not among them.
func (s *Service) midTurn(ctx context.Context, rowID int64) (map[uuid.UUID]bool, error) {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]bool{}
	for _, a := range live {
		if a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil {
			continue // no harness runs
		}
		if st, ok := s.activity.reportedOf(a); ok && st == apigen.AgentActivityStateBusy.String() {
			out[a.ID] = true
		}
	}
	return out, nil
}

// restartOnNewDaemon keeps the running agents of the workspace RUNNING with
// no harness: the next daemon there starts each again on its session, as a
// start does (StartAdhoc), and an end the old one reports stops none. One whose
// turn was cut off hears so there, once, after what it still had to hear.
func (s *Service) restartOnNewDaemon(ctx context.Context, rowID int64, by string) error {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return err
	}
	for _, a := range live {
		if a.RunState != apigen.AgentRunStateRunning.String() {
			continue
		}
		restarted := false
		if err := s.tx(ctx, func(q *store.Queries) error {
			row, err := lockedLive(ctx, q, a.ID)
			if err != nil || row.RunState != apigen.AgentRunStateRunning.String() {
				return err
			}
			row.PlacedAt, row.StartedAt = ptr(s.now()), nil
			row.WaitingSince, row.StartRefusal, row.StartRefusedAt = nil, nil, nil
			if s.wasCutOff(rowID, a.ID) {
				s.appendTurn(&row, notify.WrapNotification(cutOffTurn), false)
			}
			a, restarted = row, true
			return update(ctx, q, row)
		}); err != nil {
			return err
		}
		if restarted {
			s.toldOfCutOff(rowID, a.ID)
			s.forget(a.ID)
			s.audit(a, "its container is replaced", by, apigen.AgentRunStateRunning.String(), a.RunState)
		}
	}
	return nil
}

// replacement is a replace begun: when it ended the lease, the version of the
// daemon it replaced, and the agents whose turn it cut off that have no word of
// it in their pending text yet. lease is the lease it ended, set only for a
// requested recreate, which may bring the same version again: every other
// replace is made for another version, and by that its new daemon is known.
type replacement struct {
	since time.Time
	lease *uuid.UUID
	// container and generation are those of the container it ended on nodes-control, nil without one.
	container  *uuid.UUID
	generation *int64
	old        string
	cutOff     map[uuid.UUID]bool
}

func (s *Service) wasCutOff(rowID int64, id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replacing[rowID].cutOff[id]
}

func (s *Service) toldOfCutOff(rowID int64, id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.replacing[rowID].cutOff, id)
}

func (s *Service) markReplace(rowID int64, oldVersion string, lease, container *uuid.UUID, generation *int64, cutOff map[uuid.UUID]bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replacing[rowID] = replacement{since: now, lease: lease, container: container, generation: generation, old: strings.TrimSpace(oldVersion), cutOff: cutOff}
}

func (s *Service) unmarkReplace(rowID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.replacing, rowID)
}

// replaceBegun: a replace ended the workspace's lease, and no new daemon is there yet.
func (s *Service) replaceBegun(rowID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.replacing[rowID]
	return ok && r.since.Add(replaceHold).After(s.now())
}

// heldForReplace: drive leaves the agents of a replaced container alone, neither
// stopped nor started, until the new container's daemon connected.
func (s *Service) heldForReplace(w *store.Workspace) bool {
	if w == nil {
		return false
	}
	live := s.daemonLive(w.ID)
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.replacing[w.ID]
	if !ok {
		return false
	}
	d := s.daemons[w.ID]
	switch {
	case !r.since.Add(replaceHold).After(now), w.Status != apigen.WorkspaceStatusActive.String():
	case liveRuntime(*w) && live && d.connectedAt.After(r.since) && (d.version != "" && d.version != r.old || runsAnew(*w, r)):
		// The new container's daemon: it starts them. The old one, back for a
		// moment before its lease ended, still says the version it replaced.
		// The new one need not be the image's now: a release may have moved
		// the image on while its container was pulled.
	default:
		return true
	}
	delete(s.replacing, w.ID)
	return false
}

// runsAnew: after a requested recreate (qits-5215) the workspace runs
// on another lease than the one it ended, so its daemon is the new container's,
// whatever version it says. A new lease is asked for only
// once the old one ended, and the row is RUNNING only once the new container's
// daemon was there; before that, a daemon may be the old one.
// On nodes-control the container keeps its id, and each start is a new generation of it (qits-5416). One
// that nodes-control no longer has is replaced by another container, which counts from 1 again.
func runsAnew(w store.Workspace, r replacement) bool {
	if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() || r.lease == nil {
		return false
	}
	if w.LeaseID != nil {
		return *w.LeaseID != *r.lease
	}
	if w.ContainerID == nil || w.ContainerGeneration == nil {
		return false
	}
	return r.container == nil || *w.ContainerID != *r.container || r.generation == nil || *w.ContainerGeneration != *r.generation
}
