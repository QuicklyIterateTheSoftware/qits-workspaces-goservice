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
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/reqbody"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const prefix = "/workspaces/api"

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

func (s *Reads) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Handlers are the built routes, by their ServeMux pattern.
func Handlers(s *Reads) map[string]http.Handler {
	return map[string]http.Handler{
		"GET " + prefix + "/history":                   http.HandlerFunc(s.listHistory),
		"GET " + prefix + "/history/{id}":              s.row(s.getHistory),
		"PATCH " + prefix + "/history/{id}":            s.row(s.updateHistory),
		"GET " + prefix + "/work/workspaces":           http.HandlerFunc(s.openWorkspaces),
		"GET " + prefix + "/work/{workRef}/workspaces": http.HandlerFunc(s.workItemWorkspaces),
		"GET " + prefix + "/pins":                      http.HandlerFunc(s.pins),
	}
}

// --- the history ---

// HistoryEntry is a workspace in the history list (Java WorkspaceHistoryDto).
type HistoryEntry struct {
	ID          int64      `json:"id"`
	WorkspaceID string     `json:"workspaceId"`
	Parent      *string    `json:"parent"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
	ResolvedAt  *time.Time `json:"resolvedAt"`
}

// HistoryEvent is one event of a workspace's timeline (Java
// WorkspaceEventDto).
type HistoryEvent struct {
	Type   string    `json:"type"`
	Branch *string   `json:"branch"`
	Parent *string   `json:"parent"`
	Target *string   `json:"target"`
	Commit *string   `json:"commit"`
	Note   *string   `json:"note"`
	At     time.Time `json:"at"`
}

// HistoryDetail is one workspace's record (Java WorkspaceHistoryDetailDto).
type HistoryDetail struct {
	ID          int64          `json:"id"`
	WorkspaceID string         `json:"workspaceId"`
	Parent      *string        `json:"parent"`
	Status      string         `json:"status"`
	Preamble    *string        `json:"preamble"`
	Result      *string        `json:"result"`
	CreatedAt   time.Time      `json:"createdAt"`
	ResolvedAt  *time.Time     `json:"resolvedAt"`
	Events      []HistoryEvent `json:"events"`
	Placement   string         `json:"placement"`
}

type entry struct {
	Workspace HistoryEntry `json:"workspace"`
}

func (s *Reads) listHistory(w http.ResponseWriter, r *http.Request) {
	repoID := r.URL.Query().Get("repositoryId")
	entries := []entry{}
	if repoID != "" && !desk.MayUse(r, s.Repositories, repoID) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
		return
	}
	if repoID != "" && len(repoID) <= maxRef {
		rows, err := s.q().ListWorkspacesByRepository(r.Context(), repoID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for _, row := range rows {
			entries = append(entries, entry{HistoryEntry{ID: row.ID, WorkspaceID: row.WorkspaceID, Status: row.Status,
				CreatedAt: row.CreatedAt.UTC(), ResolvedAt: utc(row.ResolvedAt)}})
		}
	}
	apijson.Write(w, http.StatusOK, struct {
		Entries []entry `json:"entries"`
	}{entries})
}

func (s *Reads) detail(ctx context.Context, row store.Workspace) (HistoryDetail, error) {
	events, err := s.q().ListWorkspaceEvents(ctx, row.ID)
	if err != nil {
		return HistoryDetail{}, err
	}
	d := HistoryDetail{ID: row.ID, WorkspaceID: row.WorkspaceID, Status: row.Status, Preamble: row.Preamble,
		Result: row.Result, CreatedAt: row.CreatedAt.UTC(), ResolvedAt: utc(row.ResolvedAt),
		Events: make([]HistoryEvent, 0, len(events)), Placement: store.Placement}
	for _, e := range events {
		d.Events = append(d.Events, HistoryEvent{Type: e.Type, Branch: e.Branch, Parent: e.Parent, Target: e.Target,
			Commit: e.CommitHash, Note: e.Note, At: e.At.UTC()})
	}
	return d, nil
}

type detailBody struct {
	Workspace HistoryDetail `json:"workspace"`
}

func (s *Reads) getHistory(w http.ResponseWriter, r *http.Request, row store.Workspace) {
	if !s.deskOnRow(w, r, row) {
		return
	}
	s.answerDetail(w, r, row)
}

func (s *Reads) answerDetail(w http.ResponseWriter, r *http.Request, row store.Workspace) {
	d, err := s.detail(r.Context(), row)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, detailBody{d})
}

func (s *Reads) updateHistory(w http.ResponseWriter, r *http.Request, row store.Workspace) {
	if !s.deskOnRow(w, r, row) {
		return
	}
	var body struct {
		Preamble *string `json:"preamble"`
		Result   *string `json:"result"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	updated, err := s.q().UpdateWorkspaceNarrative(r.Context(), store.UpdateWorkspaceNarrativeParams{
		ID: row.ID, Preamble: body.Preamble, Result: body.Result})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.answerDetail(w, r, updated)
}

// deskOnRow is DeskBinding.requireWorkspace, for reads too: a bound desk
// only on a row of a repository of its project. A row whose project cannot
// be resolved counts as another's.
func (s *Reads) deskOnRow(w http.ResponseWriter, r *http.Request, row store.Workspace) bool {
	if desk.MayUse(r, s.Repositories, row.RepositoryID) {
		return true
	}
	apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
	return false
}

type rowHandler func(w http.ResponseWriter, r *http.Request, row store.Workspace)

// row reads the {id} row, any status: a number naming a row, else 404.
func (s *Reads) row(next rowHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("id")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Workspace not found: " + cut(raw, 64)})
			return
		}
		row, err := s.q().GetWorkspace(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Workspace not found: " + raw})
			return
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		next(w, r, row)
	})
}

// --- the workspaces of work items ---

// WorkItemWorkspace is a workspace as a work list sees it (Java
// WorkItemWorkspaceDto): one per agent, with the agent's work item and
// wrapper branch and its workspace's row.
type WorkItemWorkspace struct {
	ID             int64      `json:"id"`
	WorkID         *string    `json:"workId"`
	QualifiedID    *string    `json:"qualifiedId"`
	RepositoryID   string     `json:"repositoryId"`
	RepositoryName string     `json:"repositoryName,omitempty"`
	WorkspaceID    string     `json:"workspaceId"`
	Branch         *string    `json:"branch"`
	Status         string     `json:"status"`
	RuntimeStatus  *string    `json:"runtimeStatus"`
	CreatedAt      time.Time  `json:"createdAt"`
	ResolvedAt     *time.Time `json:"resolvedAt"`
}

type workEntry struct {
	Workspace WorkItemWorkspace `json:"workspace"`
}

// openWorkspaces is every placed ACTIVE agent, oldest first.
func (s *Reads) openWorkspaces(w http.ResponseWriter, r *http.Request) {
	agents, err := s.q().ListPlacedLiveAgents(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	active := agents[:0]
	for _, a := range agents {
		if a.State == store.AgentActive {
			active = append(active, a)
		}
	}
	s.answerViews(w, r, active)
}

// workItemWorkspaces is every placed agent of one work item, by its id or
// its qualified id, newest first.
func (s *Reads) workItemWorkspaces(w http.ResponseWriter, r *http.Request) {
	ref := strings.TrimSpace(r.PathValue("workRef"))
	if ref == "" || len(ref) > maxRef {
		s.answerViews(w, r, nil)
		return
	}
	agents, err := s.q().ListPlacedAgentsByWorkRef(r.Context(), ref)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.answerViews(w, r, agents)
}

func (s *Reads) answerViews(w http.ResponseWriter, r *http.Request, agents []store.AgentWorktree) {
	agents = s.deskAgents(r, agents)
	views, err := s.views(r.Context(), agents)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	entries := make([]workEntry, len(views))
	for i, v := range views {
		entries[i] = workEntry{v}
	}
	apijson.Write(w, http.StatusOK, struct {
		Entries []workEntry `json:"entries"`
	}{entries})
}

// deskAgents keeps, for a bound desk, only the agents of repositories in its
// project; everyone else sees all. Each repository is looked up once.
func (s *Reads) deskAgents(r *http.Request, agents []store.AgentWorktree) []store.AgentWorktree {
	if !desk.Bound(r) {
		return agents
	}
	allowed := map[string]bool{}
	kept := []store.AgentWorktree{}
	for _, a := range agents {
		ok, seen := allowed[a.RepositoryID]
		if !seen {
			ok = desk.MayUse(r, s.Repositories, a.RepositoryID)
			allowed[a.RepositoryID] = ok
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
		if _, asked := names[a.RepositoryID]; asked || s.Repositories == nil {
			continue
		}
		repo, _, err := s.Repositories.Find(ctx, a.RepositoryID)
		if err != nil {
			break // the names are left out; the next ones would fail too
		}
		names[a.RepositoryID] = repo.Name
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
		status := store.WorkspaceActive
		var resolved *time.Time
		switch a.State {
		case store.AgentObsolete:
			status = store.WorkspaceIntegrated
		case store.AgentRemoved:
			status = store.WorkspaceAbandoned
			if a.ObsoleteAt != nil {
				status = store.WorkspaceIntegrated
			}
		}
		if a.State != store.AgentActive {
			resolved = a.RemovedAt
			if resolved == nil {
				resolved = a.ObsoleteAt
			}
		}
		runtime := row.RuntimeStatus
		out = append(out, WorkItemWorkspace{ID: row.ID, WorkID: a.WorkID, QualifiedID: a.EntityID,
			RepositoryID: a.RepositoryID, RepositoryName: names[a.RepositoryID], WorkspaceID: row.WorkspaceID, Branch: a.WrapperBranch, Status: status,
			RuntimeStatus: &runtime, CreatedAt: a.CreatedAt.UTC(), ResolvedAt: utc(resolved)})
	}
	return out, nil
}

// --- the pins ---

// LaunchPin is one image a launch would pull.
type LaunchPin struct {
	Image    string `json:"image"`
	Version  string `json:"version"`
	Launches string `json:"launches"`
}

func (s *Reads) pins(w http.ResponseWriter, _ *http.Request) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	apijson.Write(w, http.StatusOK, struct {
		GeneratedAt time.Time   `json:"generatedAt"`
		Pins        []LaunchPin `json:"pins"`
	}{now().UTC(), Pins(s.ImageRepo, s.ImageVersion)})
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

func (s *Reads) fail(w http.ResponseWriter, r *http.Request, err error) {
	if httpx.CallerGone(r, err) {
		return
	}
	s.log().Error("a read failed", "error", err)
	apijson.Write(w, http.StatusInternalServerError, apijson.Problem{Message: "The request could not be completed."})
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
