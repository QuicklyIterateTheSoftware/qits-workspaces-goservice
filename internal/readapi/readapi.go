// Package readapi is the read routes of qits-3347: the workspace history (the
// Java WorkspaceHistoryController's list, get and update), the workspaces of
// work items (WorkItemWorkspacesController) and the launch pins
// (PinsController). The role checks are the route table's (internal/api);
// this package adds the desk binding and the bodies.
//
// A workspace has no branch, parent or work item since qits-1152 (see the
// header of migrations/V0002__workspaces.sql): the history answers parent
// null, and the work-item reads answer from the agents, as Java's live paths
// do.
package readapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// maxRef bounds a work reference and a repository id from a request.
const maxRef = 255

// Reads are what the routes need.
type Reads struct {
	DB           store.DBTX
	Repositories lifecycle.Repositories
	// ImageRepo and ImageVersion are the workspace image a launch by this
	// process pulls (the lifecycle's spec): the pins.
	ImageRepo    string
	ImageVersion string
	Log          *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

func (s *Reads) q() *store.Queries { return store.New(s.DB) }

// API is the operations of the reads.
type API struct{ Reads *Reads }

var bodies = calls.Bodies{Invalid: calls.Saying("The request body is not valid JSON for this request.")}

// --- the history ---

// HistoryEntry is a workspace in the history list (Java WorkspaceHistoryDto).
type HistoryEntry = apigen.WorkspaceHistoryDto

// HistoryEvent is one event of a workspace's timeline (Java
// WorkspaceEventDto).
type HistoryEvent = apigen.WorkspaceEventDto

// HistoryDetail is one workspace's record (Java WorkspaceHistoryDetailDto).
type HistoryDetail = apigen.WorkspaceHistoryDetailDto

func (a API) listWorkspaceHistory(ctx context.Context, call apigen.ListWorkspaceHistoryCall) (none apigen.ListWorkspaceHistoryAnswer, _ error) {
	repoID := call.RepositoryID()
	entries := []apigen.Entry2{}
	if repoID != "" && !desk.MayUse(ctx, a.Reads.Repositories, repoID) {
		return none, calls.Refuse(http.StatusForbidden, desk.OwnProject)
	}
	if repoID != "" && len(repoID) <= maxRef {
		repo := store.Repository{RepositoryID: repoID}
		if a.Reads.Repositories != nil {
			// Rows without a UUID are found by the name (qits-4935); the history does not fail over it.
			if r, found, err := a.Reads.Repositories.Find(ctx, repoID); err == nil && found {
				repo.RepositoryProject, repo.RepositoryName = r.Ref().RepositoryProject, r.Ref().RepositoryName
			}
		}
		rows, err := a.Reads.q().ListWorkspacesByRepository(ctx, store.ListWorkspacesByRepositoryParams(repo))
		if err != nil {
			return none, err
		}
		for _, row := range rows {
			entries = append(entries, apigen.Entry2{Workspace: HistoryEntry{ID: row.ID, WorkspaceID: row.WorkspaceID,
				Status: enum.Of(apigen.ParseWorkspaceStatus, row.Status), CreatedAt: row.CreatedAt.UTC(), ResolvedAt: utc(row.ResolvedAt),
				Parent: nil}})
		}
	}
	return apigen.ListWorkspaceHistory200(apigen.Response14{Entries: entries}), nil
}

func (s *Reads) detail(ctx context.Context, row store.Workspace) (HistoryDetail, error) {
	events, err := s.q().ListWorkspaceEvents(ctx, row.ID)
	if err != nil {
		return HistoryDetail{}, err
	}
	d := HistoryDetail{ID: row.ID, WorkspaceID: row.WorkspaceID, Status: enum.Of(apigen.ParseWorkspaceStatus, row.Status), Preamble: row.Preamble,
		Result: row.Result, CreatedAt: row.CreatedAt.UTC(), ResolvedAt: utc(row.ResolvedAt),
		Events: make([]HistoryEvent, 0, len(events)), Placement: enum.Of(apigen.ParseWorkspacePlacement, apigen.WorkspacePlacementTarget.String()),
		Parent: nil}
	for _, e := range events {
		d.Events = append(d.Events, HistoryEvent{Type: enum.Of(apigen.ParseWorkspaceEventType, e.Type), Branch: e.Branch, Parent: e.Parent, Target: e.Target,
			Commit: e.CommitHash, Note: e.Note, At: e.At.UTC()})
	}
	return d, nil
}

func (a API) getWorkspaceHistory(ctx context.Context, call apigen.GetWorkspaceHistoryCall) (none apigen.GetWorkspaceHistoryAnswer, _ error) {
	id, err := call.ID()
	row, err := a.row(ctx, id, err)
	if err != nil {
		return none, err
	}
	d, err := a.Reads.detail(ctx, row)
	return apigen.GetWorkspaceHistory200(apigen.Response15{Workspace: d}), err
}

func (a API) updateWorkspaceHistory(ctx context.Context, call apigen.UpdateWorkspaceHistoryCall) (none apigen.UpdateWorkspaceHistoryAnswer, _ error) {
	id, err := call.ID()
	row, err := a.row(ctx, id, err)
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	updated, err := a.Reads.q().UpdateWorkspaceNarrative(ctx, store.UpdateWorkspaceNarrativeParams{ID: row.ID, Preamble: b.Preamble, Result: b.Result})
	if err != nil {
		return none, err
	}
	d, err := a.Reads.detail(ctx, updated)
	return apigen.UpdateWorkspaceHistory200(apigen.Response13{Workspace: d}), err
}

// row reads the row {id}, any status: a number naming a row, else 404. For
// reads too it is DeskBinding.requireWorkspace: a bound desk only on a row of a
// repository of its project. A row whose project cannot be resolved counts as
// another's.
func (a API) row(ctx context.Context, id int64, err error) (store.Workspace, error) {
	if err != nil {
		return store.Workspace{}, calls.NoWorkspace(err)
	}
	row, err := a.Reads.q().GetWorkspace(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, calls.Refuse(http.StatusNotFound, "Workspace not found: "+calls.PathText(ctx, "id"))
	}
	if err == nil && !desk.MayUse(ctx, a.Reads.Repositories, row.Repository().Key()) {
		err = calls.Refuse(http.StatusForbidden, desk.OwnProject)
	}
	return row, err
}

// --- the workspaces of work items ---

// WorkItemWorkspace is a workspace as a work list sees it (Java
// WorkItemWorkspaceDto): one per agent, with the agent's work item and
// wrapper branch and its workspace's row.
type WorkItemWorkspace = apigen.WorkItemWorkspaceDto

// listOpenWorkspaces is every placed ACTIVE agent, oldest first.
func (a API) listOpenWorkspaces(ctx context.Context, _ apigen.ListOpenWorkspacesCall) (none apigen.ListOpenWorkspacesAnswer, _ error) {
	agents, err := a.Reads.q().ListPlacedLiveAgents(ctx)
	if err != nil {
		return none, err
	}
	active := agents[:0]
	for _, a := range agents {
		if a.State == apigen.AgentStateActive.String() {
			active = append(active, a)
		}
	}
	out, err := a.Reads.workspacesOf(ctx, active)
	return apigen.ListOpenWorkspaces200(out), err
}

// listWorkItemWorkspaces is every placed agent of one work item, by its id or
// its qualified id, newest first.
func (a API) listWorkItemWorkspaces(ctx context.Context, call apigen.ListWorkItemWorkspacesCall) (none apigen.ListWorkItemWorkspacesAnswer, _ error) {
	var agents []store.AgentWorktree
	if ref := strings.TrimSpace(call.WorkRef()); ref != "" && len(ref) <= maxRef {
		var err error
		if agents, err = a.Reads.q().ListPlacedAgentsByWorkRef(ctx,
			store.ListPlacedAgentsByWorkRefParams(workids.RefOf(ref, ""))); err != nil {
			return none, err
		}
	}
	out, err := a.Reads.workspacesOf(ctx, agents)
	return apigen.ListWorkItemWorkspaces200(out), err
}

func (s *Reads) workspacesOf(ctx context.Context, agents []store.AgentWorktree) (apigen.WorkItemWorkspaces, error) {
	views, err := s.views(ctx, s.deskAgents(ctx, agents))
	entries := make([]apigen.WorkItemWorkspaceEntry, len(views))
	for i, v := range views {
		entries[i] = apigen.WorkItemWorkspaceEntry{Workspace: v}
	}
	return apigen.WorkItemWorkspaces{Entries: entries}, err
}

// deskAgents keeps, for a bound desk, only the agents of repositories in its
// project; everyone else sees all. Each repository is looked up once.
func (s *Reads) deskAgents(ctx context.Context, agents []store.AgentWorktree) []store.AgentWorktree {
	if !desk.Bound(ctx) {
		return agents
	}
	allowed := map[string]bool{}
	kept := []store.AgentWorktree{}
	for _, a := range agents {
		ok, seen := allowed[a.Repository().Key()]
		if !seen {
			ok = desk.MayUse(ctx, s.Repositories, a.Repository().Key())
			allowed[a.Repository().Key()] = ok
		}
		if ok {
			kept = append(kept, a)
		}
	}
	return kept
}

// views is Java AgentService.workItemViews: an agent whose workspace row is
// gone is left out.
func (s *Reads) views(ctx context.Context, agents []store.AgentWorktree) ([]WorkItemWorkspace, error) {
	var ids []int64
	for _, a := range agents {
		if a.WorkspaceID != nil {
			ids = append(ids, *a.WorkspaceID)
		}
	}
	rows := map[int64]store.Workspace{}
	if len(ids) > 0 {
		list, err := s.q().ListWorkspacesByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, row := range list {
			rows[row.ID] = row
		}
	}
	names := map[string]string{}
	for _, a := range agents {
		if _, asked := names[a.Repository().Key()]; asked || s.Repositories == nil {
			continue
		}
		repo, _, err := s.Repositories.Find(ctx, a.Repository().Key())
		if err != nil {
			break // the names are left out; the next ones would fail too
		}
		names[a.Repository().Key()] = repo.Name
	}
	out := []WorkItemWorkspace{}
	for _, a := range agents {
		if a.WorkspaceID == nil {
			continue
		}
		row, ok := rows[*a.WorkspaceID]
		if !ok {
			continue
		}
		status := apigen.WorkspaceStatusActive.String()
		var resolved *time.Time
		switch a.State {
		case apigen.AgentStateObsolete.String():
			status = apigen.WorkspaceStatusIntegrated.String()
		case apigen.AgentStateRemoved.String():
			status = apigen.WorkspaceStatusAbandoned.String()
			if a.ObsoleteAt != nil {
				status = apigen.WorkspaceStatusIntegrated.String()
			}
		}
		if a.State != apigen.AgentStateActive.String() {
			resolved = a.RemovedAt
			if resolved == nil {
				resolved = a.ObsoleteAt
			}
		}
		runtime := row.RuntimeStatus
		out = append(out, WorkItemWorkspace{ID: row.ID, WorkID: a.WorkID, QualifiedID: a.EntityID,
			RepositoryName: names[a.Repository().Key()], WorkspaceID: row.WorkspaceID, Branch: a.WrapperBranch, Status: status,
			RuntimeStatus: &runtime, CreatedAt: a.CreatedAt.UTC(), ResolvedAt: utc(resolved)})
	}
	return out, nil
}

// --- the pins ---

// LaunchPin is one image a launch would pull.
type LaunchPin = apigen.LaunchPin

func (a API) listLaunchPins(context.Context, apigen.ListLaunchPinsCall) (apigen.ListLaunchPinsAnswer, error) {
	now := time.Now
	if a.Reads.Now != nil {
		now = a.Reads.Now
	}
	return apigen.ListLaunchPins200(apigen.LaunchPins{GeneratedAt: now().UTC(), Pins: Pins(a.Reads.ImageRepo, a.Reads.ImageVersion)}), nil
}

// Pins are the images a launch by this process pulls, in image then
// launches order (Java PinsController.pins). A blank repository or version
// names nothing and leaves its row out.
func Pins(imageRepo, imageVersion string) []LaunchPin {
	pins := []LaunchPin{}
	if strings.TrimSpace(imageRepo) != "" && strings.TrimSpace(imageVersion) != "" {
		pins = append(pins, LaunchPin{Image: RegistryRelative(strings.TrimSpace(imageRepo)),
			Version: strings.TrimSpace(imageVersion), Launches: "workspace"})
	}
	sort.SliceStable(pins, func(i, j int) bool {
		if pins[i].Image != pins[j].Image {
			return pins[i].Image < pins[j].Image
		}
		return pins[i].Launches < pins[j].Launches
	})
	return pins
}

// RegistryRelative strips a leading registry host from a repository: a first
// path segment holding a "." or a ":" is a host, never a namespace.
func RegistryRelative(repo string) string {
	first, rest, ok := strings.Cut(repo, "/")
	if !ok {
		return repo
	}
	if strings.ContainsAny(first, ".:") {
		return rest
	}
	return repo
}

// --- helpers ---

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
