package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// In-place renewal on nodes-control (qits-5983, nodes-111). A running project workspace's container is
// renewed by PUT /nodes/api/containers/{id} with keepOnPullFailure: true on its existing container ID.
// The node agent pulls the new image while the old generation keeps running (requiring no extra memory
// and no stop/start gap), switches over once the pull succeeds, or keeps the old container running and
// reports pullFailed: true with problem when the pull fails.
//
// All tracking is in memory: if qits-workspaces restarts during a pull, the old container keeps running
// and the next scheduler pass or container reconciliation picks up the state from nodes-control.

const (
	// pullAgain is the cooldown between renewal PUT retries after a failed pull or refusal.
	pullAgain = 5 * time.Minute
	// notRenewed starts the runtime detail of a RUNNING row whose new image is not on its node.
	notRenewed = "not renewed yet"
	// notRenewedWhy is what comes before the reason in it.
	notRenewedWhy = "it is tried again ("
)

// renewalAttempt tracks an in-place renewal PUT on nodes-control for a workspace.
type renewalAttempt struct {
	image      string
	generation int64
	startedAt  time.Time
	failedAt   time.Time
	done       bool
}

func (s *Service) newImage() string {
	return workspaceImage(s.Settings.Domain, s.Settings.ImageVersion)
}

// RenewOnNodes renews a RUNNING project workspace placed on nodes-control in place using
// keepOnPullFailure: true (qits-5983). It returns handled=false for non-nodes-control workspaces
// (e.g. lease-based workspaces), so the caller falls back to Stop + restartOnNewDaemon.
func (s *Service) RenewOnNodes(ctx context.Context, rowID int64, by string) (bool, error) {
	row, err := s.q.GetWorkspace(ctx, rowID)
	if err != nil {
		return false, err
	}
	if s.Containers == nil || row.LeaseID != nil || !placedOnNodes(row) {
		return false, nil
	}
	if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		return true, nil
	}
	nodeObj, found, err := s.nodeOf(ctx, *row.Node)
	if err != nil {
		return true, s.noteNotRenewed(ctx, row, "nodes-control could not be asked ("+err.Error()+")")
	}
	if found && nodeObj.Maintenance != nil {
		if isStoppedByMaintenance(row) {
			return true, nil
		}
		return true, s.noteNotRenewed(ctx, row, inMaintenance(*row.Node, nodeObj.Maintenance))
	}
	if !found {
		nodeObj = nodescontrol.Node{Target: *row.Node}
	}

	targetImage := s.newImage()
	now := s.now()
	s.mu.Lock()
	prev, hasPrev := s.renewals[row.ID]
	s.mu.Unlock()
	if hasPrev && prev.image == targetImage {
		newerRecreate := row.RecreateRequestedAt != nil && row.RecreateRequestedAt.After(prev.startedAt)
		if !newerRecreate {
			switch {
			case !prev.failedAt.IsZero():
				if now.Before(prev.failedAt.Add(pullAgain)) {
					return true, nil
				}
			case prev.done:
				return true, nil
			case now.Before(prev.startedAt.Add(pullLimit)):
				return true, nil
			}
		}
	}

	pl, err := newPlane(s.Settings.Domain)
	if err != nil {
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, err.Error())
	}
	repo, err := s.requireRepositoryWithProject(ctx, row.Repository().Key())
	if err != nil {
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, specUncomposed+err.Error())
	}
	if !row.Adhoc && parseUUID(repo.ProjectID) == nil {
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, codeProjectUnknown+": the githost names no project that qits-projects lists for the repository "+row.Repository().Key())
	}
	var agentConfigJSON string
	if s.AgentConfigurations != nil {
		res, err := s.AgentConfigurations.Fetch(ctx)
		if err != nil {
			if row.ProjectAgents {
				s.noteRenewalFailed(row.ID, targetImage, 0)
				return true, s.noteNotRenewed(ctx, row, codeNoAgentConfig+": "+err.Error())
			}
			s.log().Warn("a workspace renews without its agent configuration", "workspace", row.ID, "reason", err.Error())
		} else {
			agentConfigJSON = res.Raw
		}
	}
	memoryMb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, err.Error())
	}
	var dirPath string
	if dir, err := s.q.FindUsedWorkspaceDirectory(ctx, row.ID); err == nil {
		dirPath = dir.Directory
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return true, err
	}
	project, err := s.sessionsProject(ctx, row, repo, dirPath != "")
	if err != nil {
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, sessionsUntold+err.Error())
	}
	spec := composeSpec(s.Settings, pl, workspaceRow{
		ID:            row.ID,
		WorkspaceID:   row.WorkspaceID,
		RepositoryID:  cmp.Or(deref(row.RepositoryID), repo.ID),
		Token:         deref(row.CommissionedToken),
		TokenSubject:  deref(row.CommissionedTokenSubject),
		ProjectAgents: row.ProjectAgents,
	}, repo, s.trustAnchors(), agentConfigJSON)
	credentials := s.credentialVolumes(ctx)
	v := volumesOn(s.Settings, nodeObj, credentials, project)
	req := containerRequest(memoryMb, row.ID, spec, *row.Node, v)
	if dirPath != "" {
		mountDirectory(&req, dirPath)
	}
	req.KeepOnPullFailure = true
	login, forgetLogin := s.imageLogin(ctx, workKey(row.ID), *row.Node, spec.Image)
	req.RegistryLogin = login

	got, _, err := s.Containers.PutContainer(ctx, row.ContainerID.String(), req)
	if err != nil {
		if _, no := nodescontrol.AsProblem(err); no {
			forgetLogin()
		}
		s.noteRenewalFailed(row.ID, targetImage, 0)
		return true, s.noteNotRenewed(ctx, row, err.Error())
	}

	if err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) || err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() || w.ContainerID == nil || *w.ContainerID != *row.ContainerID {
			return nil
		}
		if w.ContainerGeneration == nil || got.Generation > *w.ContainerGeneration {
			g := got.Generation
			w.ContainerGeneration = &g
			_, err = q.UpdateWorkspace(ctx, updateOf(w))
			return err
		}
		return nil
	}); err != nil {
		return true, err
	}

	if got.PullFailed {
		forgetLogin()
		s.noteRenewalFailed(row.ID, targetImage, got.Generation)
		return true, s.noteNotRenewed(ctx, row, cmp.Or(deref(got.Problem), "image pull failed"))
	}

	s.mu.Lock()
	s.renewals[row.ID] = renewalAttempt{image: targetImage, generation: got.Generation, startedAt: now}
	s.mu.Unlock()
	if strings.Contains(deref(row.RuntimeError), "its node takes no new container now") {
		_ = s.noteNotRenewed(ctx, row, "")
	}
	s.log().Info("a project workspace's container is renewed in place",
		"workspace", row.ID, "node", *row.Node, "container", row.ContainerID.String(),
		"generation", got.Generation, "image", targetImage, "by", by)
	return true, nil
}

// noteRenewalFailed records a failed renewal attempt for rowID without resetting an existing
// cooldown for the same (image, generation).
func (s *Service) noteRenewalFailed(rowID int64, image string, generation int64) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.renewals[rowID]; ok && prev.image == image && !prev.failedAt.IsZero() && (generation == 0 || prev.generation == generation) {
		return
	}
	startedAt := now
	if prev, ok := s.renewals[rowID]; ok && prev.image == image && (generation == 0 || prev.generation == generation) {
		startedAt = prev.startedAt
	}
	s.renewals[rowID] = renewalAttempt{image: image, generation: generation, startedAt: startedAt, failedAt: now}
}

// renewalConnected marks an in-flight in-place renewal as completed once the new container's
// daemon connects, clearing any recreate request it fulfilled and any stale notRenewed note.
func (s *Service) renewalConnected(rowID int64, version string) {
	s.mu.Lock()
	r, ok := s.renewals[rowID]
	if !ok || !r.failedAt.IsZero() || r.done {
		s.mu.Unlock()
		return
	}
	r.done = true
	s.renewals[rowID] = r
	s.mu.Unlock()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		bg, cancel := context.WithTimeout(s.background(), endStartTimeout)
		defer cancel()
		cleared, clearedNote := false, false
		var repoKey string
		err := s.tx(bg, func(q *store.Queries) error {
			w, err := q.LockWorkspace(bg, rowID)
			if errors.Is(err, pgx.ErrNoRows) || err != nil {
				return err
			}
			repoKey = w.Repository().Key()
			changed := false
			if w.RecreateRequestedAt != nil && !w.RecreateRequestedAt.After(r.startedAt) {
				clearRecreate(&w)
				changed = true
			}
			if isNotRenewed(w) && version != "" && version == strings.TrimSpace(s.Settings.ImageVersion) {
				w.RuntimeError = nil
				clearedNote = true
				changed = true
			}
			if !changed {
				return nil
			}
			cleared = true
			_, err = q.UpdateWorkspace(bg, updateOf(w))
			return err
		})
		if err != nil {
			s.log().Warn("could not clear renewal state after new daemon connected", "workspace", rowID, "error", err)
			return
		}
		if clearedNote {
			s.mu.Lock()
			delete(s.notRenewedFor, rowID)
			s.mu.Unlock()
		}
		if cleared {
			s.changedHint(repoKey, rowID)
			s.agentsOfRowChanged(bg, rowID)
		}
	}()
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
		if other = w.RuntimeError != nil && !isNotRenewed(w); other {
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
