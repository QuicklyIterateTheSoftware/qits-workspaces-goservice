package branches

import (
	"log/slog"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/reqbody"
)

const prefix = "/workspaces/api"

// Limits on a sweep request, so one request cannot hold the service for long.
const (
	maxSweepRepositories = 1000
	maxKeepPrefixes      = 100
)

// Handlers are the routes of the Java BranchController,
// BranchResolutionController and GcController, by their ServeMux pattern.
// The role checks are the route table's (internal/api).
func Handlers(s *Service) map[string]http.Handler {
	h := &handlers{s: s}
	return map[string]http.Handler{
		"POST " + prefix + "/branches/merge":      http.HandlerFunc(h.merge),
		"POST " + prefix + "/branches/cleanup":    http.HandlerFunc(h.cleanup),
		"POST " + prefix + "/branches/resolution": http.HandlerFunc(h.resolve),
		"POST " + prefix + "/gc/branches":         http.HandlerFunc(h.sweep),
	}
}

type handlers struct{ s *Service }

// person is the BranchController's own refusal in the method body, as Java
// keeps it beside the class's roles. qits:system passes too (owner ruling,
// qits-3092).
func person(w http.ResponseWriter, r *http.Request, route string) bool {
	if desk.HasAnyRole(r, auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem) {
		return true
	}
	apijson.Write(w, http.StatusForbidden, apijson.Problem{
		Message: route + " is a person's API: it wants qits:admin, and this token carries only machine roles"})
	return false
}

func (h *handlers) merge(w http.ResponseWriter, r *http.Request) {
	if !person(w, r, "/branches/merge") {
		return
	}
	var body struct {
		Source string `json:"source"`
		Target string `json:"target"`
		Result string `json:"result"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	res, err := h.s.Merge(r.Context(), r.URL.Query().Get("repositoryId"), body.Source, body.Target, body.Result)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, res)
}

func (h *handlers) cleanup(w http.ResponseWriter, r *http.Request) {
	if !person(w, r, "/branches/cleanup") {
		return
	}
	var body struct {
		Branch string `json:"branch"`
		Result string `json:"result"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	if body.Branch == "" {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "A branch is required."})
		return
	}
	if err := h.s.Cleanup(r.Context(), r.URL.Query().Get("repositoryId"), body.Branch); err != nil {
		h.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, struct {
		Success bool `json:"success"`
	}{true})
}

func (h *handlers) resolve(w http.ResponseWriter, r *http.Request) {
	repoID := r.URL.Query().Get("repositoryId")
	if !h.deskInRepository(w, r, repoID) {
		return
	}
	var body struct {
		Branch string `json:"branch"`
		Target string `json:"target"`
		Commit string `json:"commit"`
		Result string `json:"result"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	if len(body.Branch) > MaxName || len(repoID) > MaxName || len(body.Target) > MaxName || len(body.Commit) > MaxName {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "A branch, repository id, version or commit is too long."})
		return
	}
	res, err := h.s.Resolve(r.Context(), repoID, body.Branch, body.Target, body.Commit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, res)
}

// deskInRepository is DeskBinding.requireRepository, closed: a bound desk
// acts only on a repository the registry knows in its own project. Java lets
// an unknown repository through; here it is 403 too.
func (h *handlers) deskInRepository(w http.ResponseWriter, r *http.Request, repoID string) bool {
	if desk.MayUse(r, h.s.Repositories, repoID) {
		return true
	}
	apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
	return false
}

// deskRows is the sweep's repositories as a bound desk may name them: each
// one in its own project, with its name and main branch read from the
// registry, never from the request. Any other repository is 403, the dry run
// too: a dry run discloses the branches.
func (h *handlers) deskRows(w http.ResponseWriter, r *http.Request, rows []SweepRepository) ([]SweepRepository, bool) {
	out := make([]SweepRepository, 0, len(rows))
	for _, row := range rows {
		if !ValidRepositoryID(row.ID) {
			apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
			return nil, false
		}
		repo, found, err := h.s.Repositories.Find(r.Context(), row.ID)
		if err != nil || !found || !desk.InProject(r, repo.ProjectID) {
			apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
			return nil, false
		}
		out = append(out, SweepRepository{ID: row.ID, Name: repo.Name, MainBranch: repo.MainBranch})
	}
	return out, true
}

func (h *handlers) sweep(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DryRun       *bool              `json:"dryRun"`
		Repositories *[]SweepRepository `json:"repositories"`
		KeepPrefixes []string           `json:"keepPrefixes"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	if (body.DryRun == nil || !*body.DryRun) && desk.Bound(r) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{
			Message: "The delivery desk may only dry-run the branch sweep: deleting a branch is a push."})
		return
	}
	if body.DryRun == nil {
		// Never a guess: a sweep deletes, and a caller that meant one would not see a silent dry run (qits-4381).
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{
			Message: "dryRun is required: true only reports the merged branches, false deletes them."})
		return
	}
	if body.Repositories == nil {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "repositories is required."})
		return
	}
	if len(*body.Repositories) > maxSweepRepositories || len(body.KeepPrefixes) > maxKeepPrefixes {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "Too many repositories or kept prefixes in one sweep."})
		return
	}
	for _, repo := range *body.Repositories {
		if repo.ID != "" && !ValidRepositoryID(repo.ID) || len(repo.Name) > MaxName || len(repo.MainBranch) > MaxName {
			apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "A repository of the sweep is not valid: " + echo(repo.ID)})
			return
		}
	}
	rows := *body.Repositories
	if desk.Bound(r) {
		var ok bool
		if rows, ok = h.deskRows(w, r, rows); !ok {
			return
		}
	}
	apijson.Write(w, http.StatusOK, h.s.Sweep(r.Context(), rows, body.KeepPrefixes, *body.DryRun))
}

// refusalBody is the Java error envelope: message, then code and reason
// where the refusal has them.
type refusalBody struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	if ref, ok := AsRefusal(err); ok {
		if ref.Status >= 500 {
			level := slog.LevelError
			if httpx.CallerGone(r, err) {
				level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
			}
			h.s.log().Log(r.Context(), level, "a branch request failed", "error", err)
		}
		apijson.Write(w, ref.Status, refusalBody{Message: ref.Message, Code: ref.Code, Reason: ref.Reason})
		return
	}
	if httpx.CallerGone(r, err) {
		return
	}
	h.s.log().Error("a branch request failed", "error", err)
	apijson.Write(w, http.StatusInternalServerError, apijson.Problem{Message: "The request could not be completed."})
}
