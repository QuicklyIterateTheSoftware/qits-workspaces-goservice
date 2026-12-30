package agents

import (
	"context"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// renewQuiet is how long every agent of a project workspace has sat idle
// before its container is renewed.
const renewQuiet = 10 * time.Minute

// renewProjects replaces the container of a project workspace whose daemon is
// not the image's, once all its agents are quiet. Unlike a ticket's workspace
// it never ends by itself, so without this a desk would keep the image it was
// first started on. It is the replace of an ad-hoc workspace (qits-4990), and
// nobody has to ask for it: the lease ends, drive starts the workspace again
// on the same volume, and each agent goes on with its session. Each image is
// tried once, so a daemon that says another version than its image's tag is
// not replaced for ever.
//
// An agent of the workspace may also ask for it (qits-5215,
// lifecycle.Service.Recreate). Then neither the daemon's version nor the last
// renewal nor a quiet time matters, only that no agent there is busy. The
// texts that wait are no reason to wait: they stay on the rows and are said
// after the restart.
func (s *Service) renewProjects(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("renew", err)
		return
	}
	seen := map[int64]bool{}
	for _, a := range placed {
		if !isProject(a) || a.WorkspaceID == nil || seen[*a.WorkspaceID] {
			continue
		}
		id := *a.WorkspaceID
		seen[id] = true
		w, err := s.workspace(ctx, id)
		if err != nil || w == nil {
			s.warn("renew", err)
			continue
		}
		if s.replaceBegun(id) {
			continue
		}
		version, outdated := s.adhocDaemon(id)
		by, why := renewedBy, "its daemon is not the image's"
		var lease *uuid.UUID // of a requested recreate
		if w.RecreateRequestedAt != nil {
			waits, err := s.recreateWaitsFor(ctx, *w)
			if err != nil {
				s.warn("renew", err)
				continue
			}
			if s.noteRecreateWait(id, waits); waits != "" {
				continue
			}
			if lease = w.LeaseID; lease == nil {
				lease = &uuid.UUID{} // any lease is another one
			}
			by, why = "the recreate that "+deref(w.RecreateRequestedBy)+" asked for", "one of them asked for it"
		} else {
			s.noteRecreateWait(id, "")
			if !outdated || s.renewedOnto(id) == s.ImageVersion {
				continue
			}
			if quiet, err := s.quietForRenewal(ctx, id); err != nil || !quiet {
				s.warn("renew", err)
				continue
			}
		}
		// On nodes-control, renew in place with keepOnPullFailure: the old container and its agents
		// stay running untouched while the new image pulls and if the pull fails (qits-5983).
		if handled, err := s.Lifecycle.RenewOnNodes(ctx, id, by); err != nil {
			s.warn("renew", err)
			continue
		} else if handled {
			continue
		}
		s.markReplace(id, deref(version), lease, w.ContainerID, w.ContainerGeneration, nil)
		// The stop clears a request with the row it writes; one that fails leaves it for the next pass.
		if err := s.Lifecycle.Stop(ctx, id, by); err != nil {
			s.unmarkReplace(id)
			s.warn("renew", err)
			continue
		}
		s.markRenewed(id)
		s.log().Info("a project workspace's container is replaced while its agents are quiet: "+why,
			"workspace", id, "daemon", deref(version), "image", s.ImageVersion, "by", by)
		// Should it fail, the end of the container has them started again too.
		s.warn("renew", s.restartOnNewDaemon(ctx, id, by))
	}
}

// recreateWaitsFor says why a requested recreate has to wait, "" when it need
// not. Without its daemon nobody knows what the agents do, so nothing is
// stopped: either the daemon comes back, or the lease ends, which clears the
// request, as the next container is a new one.
func (s *Service) recreateWaitsFor(ctx context.Context, w store.Workspace) (string, error) {
	switch {
	case w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String():
		return "The container is ending already.", nil
	case !s.daemonLive(w.ID):
		return "Its daemon is not connected.", nil
	}
	return s.busyForReplace(ctx, w.ID)
}

// noteRecreateWait logs why a requested recreate waits, once for each new
// reason and not in every pass; "" is that it waits no more.
func (s *Service) noteRecreateWait(rowID int64, why string) {
	s.mu.Lock()
	last := s.recreateWaits[rowID]
	if why == "" {
		delete(s.recreateWaits, rowID)
	} else {
		s.recreateWaits[rowID] = why
	}
	s.mu.Unlock()
	if why != "" && why != last {
		s.log().Info("a requested recreate of a project workspace's container waits", "workspace", rowID, "why", why)
	}
}

const renewedBy = "the renewal of a project workspace"

// quietForRenewal: every agent that runs there has been idle for renewQuiet,
// with nothing to hear; one that is still to start is not quiet.
func (s *Service) quietForRenewal(ctx context.Context, rowID int64) (bool, error) {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return false, err
	}
	for _, a := range live {
		if a.RunState == apigen.AgentRunStateStopped.String() {
			continue
		}
		// One that was only resumed and has had no turn since rests without a row that says since when.
		since := a.WaitingSince
		if since == nil {
			since = a.LastActivityAt
		}
		if a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil || a.PendingText != nil || since == nil ||
			s.now().Sub(*since) < renewQuiet || !s.rests(a) {
			return false, nil
		}
	}
	return true, nil
}

// rests: the agent's turn is over and its prompt is open. The harness calls
// that IDLE at first and WAITING a minute later; WAITING is also what it says
// of a dialog, and an agent that asks a person something does not rest.
func (s *Service) rests(a store.AgentWorktree) bool {
	state, ok := s.activity.reportedOf(a)
	return ok && (state == apigen.AgentActivityStateIdle.String() || state == apigen.AgentActivityStateWaiting.String()) && !s.activity.dialog(a)
}

func (s *Service) renewedOnto(rowID int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewed[rowID]
}

func (s *Service) markRenewed(rowID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewed[rowID] = s.ImageVersion
}
