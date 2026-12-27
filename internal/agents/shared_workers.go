package agents

import (
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Several workers in one workspace (qits-5553). Whoever creates a worker says how many may share one; 1 gives each its
// own. The worker's row names its workspace from its insert on, so the place is taken with it, under a lock of the
// workspace: two instances of this service never put more workers there than allowed. They share the base clones, the
// ports and the memory; each item has a folder of its own, and all else is the agent's.

// joinWorkspace inserts the worker with a place in the workspace of others, false when none has one. inserted is its
// id after insert.
func (s *Service) joinWorkspace(ctx context.Context, perWorkspace int, insert func(*store.Queries) error, inserted func() uuid.UUID) (bool, error) {
	if perWorkspace <= 1 {
		return false, nil
	}
	if err := s.houseWorkers(ctx); err != nil {
		return false, err
	}
	places, err := s.q.ListWorkerPlaces(ctx, store.ListWorkerPlacesParams{Allowed: int64(perWorkspace)})
	if err != nil {
		return false, err
	}
	for _, id := range places {
		row, err := s.activeWorkspace(ctx, id)
		if err != nil {
			return false, err
		}
		// One that runs without its daemon is on a node that is away, for all that is known.
		if row == nil || (row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() && !s.daemonLive(id)) {
			continue
		}
		joined := false
		err = s.tx(ctx, func(q *store.Queries) error {
			if _, err := q.LockWorkspace(ctx, id); err != nil {
				return err
			}
			// Counted again, by a statement that begins with the lock held.
			if free, err := q.ListWorkerPlaces(ctx, store.ListWorkerPlacesParams{Allowed: int64(perWorkspace), WorkspaceID: &id}); err != nil || len(free) == 0 {
				return err
			}
			if err := insert(q); err != nil {
				return err
			}
			joined = true
			_, err := q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &id, AgentID: inserted()})
			return err
		})
		if err != nil || joined {
			return joined && err == nil, err
		}
	}
	return false, nil
}

// houseWorkers makes the workspace of each worker that waits for its first one, so that another can join it: the
// scheduler may not have come to it yet.
func (s *Service) houseWorkers(ctx context.Context) error {
	s.placeLock.Lock() // placeQueued does the same
	defer s.placeLock.Unlock()
	workers, err := s.q.ListLiveWorkers(ctx)
	if err != nil {
		return err
	}
	for _, w := range workers {
		if w.WorkspaceID != nil || w.EndingAt != nil {
			continue
		}
		a, err := s.require(ctx, w.AgentID)
		if err != nil {
			return err
		}
		if a.State == apigen.AgentStateActive.String() && a.RunState == apigen.AgentRunStateQueued.String() {
			s.workerSlotFor(ctx, a)
		}
	}
	return nil
}

// sharesWorkspace tells whether other workers go on in the workspace without this one.
func (s *Service) sharesWorkspace(ctx context.Context, id uuid.UUID, rowID int64) (bool, error) {
	n, err := s.q.CountOtherWorkers(ctx, store.CountOtherWorkersParams{AgentID: id, WorkspaceID: rowID})
	return n > 0, err
}

// othersGoOn is sharesWorkspace for the removal of a worker that was checked for its own part alone. Of two that leave
// at once the second waits for the lock, and is not removed: it is the last one then, and answers for the whole workspace.
func (s *Service) othersGoOn(ctx context.Context, q *store.Queries, a store.AgentWorktree) (bool, error) {
	if a.WorkspaceID == nil {
		return false, nil
	}
	if _, err := q.LockWorkspace(ctx, *a.WorkspaceID); err != nil {
		return false, err
	}
	n, err := q.CountOtherWorkers(ctx, store.CountOtherWorkersParams{AgentID: a.ID, WorkspaceID: *a.WorkspaceID})
	return n > 0, err
}

// othersWorkedIn: another live agent may have work in the workspace. Also when that cannot be read.
func (s *Service) othersWorkedIn(ctx context.Context, id uuid.UUID, rowID int64) bool {
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	return err != nil || slices.ContainsFunc(live, func(o store.AgentWorktree) bool { return o.ID != id && mayHoldWorktree(o, rowID) })
}

// checkOwnPart is the check of the whole workspace, of which only what is the worker's own counts: the worktrees and the
// branches of its items. Nobody can tell whose the rest is, such as an edit in a base clone; the last worker answers
// for that, as for all of the workspace.
func (s *Service) checkOwnPart(ctx context.Context, a store.AgentWorktree) (cleanupAnswer, error) {
	claims, err := s.q.ListClaimsLeftToWorker(ctx, store.ListClaimsLeftToWorkerParams{AgentID: a.ID, WorkspaceID: *a.WorkspaceID})
	if err != nil {
		return cleanupAnswer{}, err
	}
	answer := s.checkCleanup(ctx, *a.WorkspaceID, a.ID, ptr(true))
	answer.shared = true
	c := &answer.check
	c.dirty = slices.DeleteFunc(c.dirty, func(entry string) bool { return !ofItems(claims, entry, nil) })
	c.unpushed = slices.DeleteFunc(c.unpushed, func(l leftover) bool { return !ofItems(claims, l.repository, l.branch) })
	if answer.found && c.whole {
		c.clean = len(c.dirty)+len(c.unpushed) == 0
	}
	return answer, nil
}

// ofItems tells whether what a check found at path, on branch, belongs to an item of the claims: `qits worktree` puts
// its worktrees below worktrees/<item>/, and its branches are those that the claim lets the agent push. A commit of a
// worktree's branch is named by the clone that the worktree is of.
func ofItems(claims []store.StandingAgentClaim, path string, branch *string) bool {
	return slices.ContainsFunc(claims, func(c store.StandingAgentClaim) bool {
		if strings.Contains(path, "/worktrees/"+c.QualifiedID+"/") {
			return true
		}
		space := claimBranchSpace(c.Archetype)
		if branch == nil || space == "" {
			return false
		}
		its := space + "/" + c.QualifiedID
		return *branch == its || strings.HasPrefix(*branch, its+"-")
	})
}

// closeRemoved is closeWorker for a pass. A daemon that has to stop the harness first is asked beside the pass, and
// asked again after a pause.
func (s *Service) closeRemoved(ctx context.Context, w store.Worker, a store.AgentWorktree) error {
	if a.WorkspaceID == nil {
		return s.closeWorker(ctx, w)
	}
	shares, err := s.sharesWorkspace(ctx, a.ID, *a.WorkspaceID)
	if err != nil {
		return err
	}
	if !shares {
		return s.closeWorker(ctx, w)
	}
	s.mu.Lock()
	pauses := s.leaving[a.ID].After(s.now())
	s.mu.Unlock()
	if !pauses {
		s.besideThePass(a.ID, func(ctx context.Context) error { return s.closeWorker(ctx, w) })
	}
	return nil
}

// stopLeaving stops the harness of a removed worker in a workspace that others go on in, and says why it may still run.
// Its files stay. Without a container nothing runs, and no later one starts it.
func (s *Service) stopLeaving(ctx context.Context, a store.AgentWorktree, w store.Workspace) string {
	if !mayHoldWorktree(a, w.ID) || (!s.daemonLive(w.ID) && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String()) {
		return ""
	}
	o := s.removeOn(ctx, w.ID, a.ID, true, nil)
	if o == outcomeOK || o == outcomeUnknownAgent {
		return ""
	}
	s.mu.Lock()
	s.leaving[a.ID] = s.now().Add(workerCheckPause)
	s.mu.Unlock()
	return "Its harness may still run in the workspace that it shares: the daemon's answer to its removal was " + string(o) + "."
}
