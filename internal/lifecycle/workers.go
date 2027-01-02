package lifecycle

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// CreateWorkerSlot opens the workspace of the worker (qits-5421) and starts it, unnarrated: a dedicated slot,
// as a standing agent's. The worker's row names it from the same transaction on, and is locked before: a second
// instance of this service that places the worker at the same time makes none (a start-first deploy has two).
func (s *Service) CreateWorkerSlot(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, error) {
	if w, claimed, err := s.claimStandbyForWorker(ctx, repositoryID, worker); err != nil {
		return store.Workspace{}, err
	} else if claimed {
		return w, nil
	}
	return s.createSlot(ctx, repositoryID, "worker", func(q *store.Queries, r store.Repository) (store.Workspace, error) {
		// Those that shared the last one move along (qits-5553). All are locked in one order, by any instance.
		moving, err := q.LockWorkersMovingWith(ctx, worker)
		if err != nil {
			return store.Workspace{}, err
		}
		i := slices.IndexFunc(moving, func(w store.Worker) bool { return w.AgentID == worker })
		if i < 0 {
			return store.Workspace{}, pgx.ErrNoRows
		}
		row := moving[i]
		if row.EndingAt != nil {
			return store.Workspace{}, errors.New("the worker is being ended")
		}
		if row.WorkspaceID != nil {
			if _, err := q.FindActiveWorkspace(ctx, *row.WorkspaceID); err == nil {
				return store.Workspace{}, errors.New("the worker has a workspace by now")
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return store.Workspace{}, err
			}
		}
		project, name := r.Names()
		w, err := q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, CausationID: causation(ctx)})
		if err != nil {
			return w, err
		}
		for _, m := range moving {
			if _, err := q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &w.ID, AgentID: m.AgentID}); err != nil {
				return w, err
			}
		}
		return w, nil
	})
}

// CodeWorkerNotFilled refuses a worker whose workspace would not be filled.
const CodeWorkerNotFilled = "WORKER_NOT_FILLED"

func workerNotFilled(why string) error {
	return &Refusal{Status: http.StatusConflict, Code: CodeWorkerNotFilled,
		Message: "A worker needs every project, and its workspace could not be filled with them: " + why}
}

// WorkerRoom is how many more workers can start now, their workspaces in the repository: only the nodes count
// that can fill one. A refusal when there is no such node.
func (s *Service) WorkerRoom(ctx context.Context, repositoryID string) (int, error) {
	if s.Containers == nil || s.FillProjects == nil {
		return 0, workerNotFilled("there are no placement nodes.")
	}
	listed, err := s.q.ListPlacementNodes(ctx)
	if err != nil {
		return 0, err
	}
	if len(listed) == 0 {
		return 0, workerNotFilled("there are no placement nodes.")
	}
	repo, err := s.requireRepositoryWithProject(ctx, repositoryID)
	if err != nil {
		return 0, err
	}
	projects, err := s.FillProjects(ctx)
	if err != nil {
		return 0, err
	}
	if !hasWrapper(projects, repo) {
		return 0, workerNotFilled("its repository " + repo.Name + " is no project's wrapper.")
	}
	nodes, unknown, err := s.candidates(ctx, store.Workspace{})
	if err != nil {
		return 0, err
	}
	var reclaimStandby *store.Workspace
	if standby, err := s.q.FindActiveStandbyWorkspace(ctx); err == nil && standby.Standby && standby.ContainerID != nil {
		reclaimStandby = &standby
	}
	m, err := s.measure(ctx, reclaimStandby)
	if err == nil {
		err = m.mirrorsErr // it tells which nodes have a mirror
	}
	if err != nil {
		return 0, err
	}
	size, room := int64(max(s.Settings.WorkerContainerMemoryMb, 1))*mib, 0
	var refusals []*nodescontrol.Problem
	var closed []string
	for _, c := range nodes {
		if p := s.whyNotFilled(m, c.node); p != nil {
			refusals = append(refusals, p)
		} else if r := m.room(s, c.node.Target); r.closed != nil {
			closed = append(closed, r.unfit)
		} else if r.unfit == "" && r.room != nil {
			avail := *r.room
			if reclaimStandby != nil && !m.applies(c.node.Target) && m.ownNode == c.node.Target {
				avail += m.ownUsed
			}
			room += int(max(avail, 0) / size)
		}
	}
	if len(refusals) == len(nodes) {
		return 0, workerNotFilled(whyNoNode(refusals, unknown))
	}
	if room == 0 && len(closed) > 0 {
		return 0, &Refusal{Status: http.StatusConflict, Code: CodeNoSpace, Message: "No node takes another worker now: " + strings.Join(closed, "; ")}
	}
	return room, nil
}

// containerMemoryMb is what the row's container may use on a node: a project workspace, the desk's, needs
// less than one that builds (qits-5402), and a worker's scales with its open items (qits-5866).
func (s *Service) containerMemoryMb(ctx context.Context, row store.Workspace) (int, error) {
	if row.Standby {
		return s.standbyMemoryMb(), nil
	}
	if row.ProjectAgents {
		return s.Settings.ProjectContainerMemoryMb, nil
	}
	if target, isWorker, err := s.workerWorkspaceTargetMb(ctx, row.ID); err != nil {
		return 0, err
	} else if isWorker {
		return target, nil
	}
	if worker, err := s.q.IsWorkerWorkspace(ctx, row.ID); err != nil || worker {
		return s.Settings.WorkerContainerMemoryMb, err
	}
	return s.Settings.ContainerMemoryMb, nil
}
