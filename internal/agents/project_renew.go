package agents

import (
	"context"
	"time"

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
		version, outdated := s.adhocDaemon(id)
		if !outdated || s.replaceBegun(id) || s.renewedOnto(id) == s.ImageVersion {
			continue
		}
		if quiet, err := s.quietForRenewal(ctx, id); err != nil || !quiet {
			s.warn("renew", err)
			continue
		}
		s.markReplace(id, *version, nil)
		if err := s.Lifecycle.Stop(ctx, id, renewedBy); err != nil {
			s.unmarkReplace(id)
			s.warn("renew", err)
			continue
		}
		s.markRenewed(id)
		s.log().Info("a project workspace's container is replaced while its agents are quiet: its daemon is not the image's",
			"workspace", id, "daemon", *version, "image", s.ImageVersion)
		// Should it fail, the end of the container has them started again too.
		s.warn("renew", s.restartOnNewDaemon(ctx, id, renewedBy))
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
