package lifecycle

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// CreateWorkerSlot opens the workspace of the worker (qits-5421) and starts it, unnarrated: a dedicated slot,
// as a standing agent's. The worker's row names it from the same transaction on, so none is ever left over.
func (s *Service) CreateWorkerSlot(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, error) {
	return s.createSlot(ctx, repositoryID, "worker", func(q *store.Queries, r store.Repository) (store.Workspace, error) {
		project, name := r.Names()
		w, err := q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, CausationID: causation(ctx)})
		if err != nil {
			return w, err
		}
		n, err := q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &w.ID, AgentID: worker})
		if err == nil && n == 0 {
			err = errors.New("the worker has ended")
		}
		return w, err
	})
}

// fills tells whether a new placement of the row is filled from the mirror: with the toggle on, and a
// worker's always, since it needs every project.
func (s *Service) fills(ctx context.Context, rowID int64) (bool, error) {
	if s.FillFromMirror != nil && s.FillFromMirror(ctx, rowID) {
		return true, nil
	}
	return s.q.IsWorkerWorkspace(ctx, rowID)
}
