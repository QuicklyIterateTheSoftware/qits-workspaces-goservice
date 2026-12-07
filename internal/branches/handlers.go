package branches

import (
	"context"
	"errors"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/auth"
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
		h.fail(w, err)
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
		h.fail(w, err)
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
		h.fail(w, err)
		return
	}
	apijson.Write(w, http.StatusOK, res)
}

// deskInRepository is DeskBinding.requireRepository: a bound desk only for a
// repository of its project. An unknown repository and a blank id are left
// to the route; a registry that does not answer is 403.
func (h *handlers) deskInRepository(w http.ResponseWriter, r *http.Request, repoID string) bool {
	if !desk.Bound(r) || repoID == "" {
		return true
	}
	if !ValidRepositoryID(repoID) {
		return true
	}
	repo, found, err := h.s.Repositories.Find(r.Context(), repoID)
	if err == nil && !found {
		return true
	}
	if err != nil || !desk.InProject(r, repo.ProjectID) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: desk.OwnProject})
		return false
	}
	return true
}

func (h *handlers) sweep(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DryRun       bool               `json:"dryRun"`
		Repositories *[]SweepRepository `json:"repositories"`
		KeepPrefixes []string           `json:"keepPrefixes"`
	}
	if _, ok := reqbody.Decode(w, r, reqbody.Max, &body); !ok {
		return
	}
	if !body.DryRun && desk.Bound(r) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{
			Message: "The delivery desk may only dry-run the branch sweep: deleting a branch is a push."})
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
	apijson.Write(w, http.StatusOK, h.s.Sweep(r.Context(), *body.Repositories, body.KeepPrefixes, body.DryRun))
}

// refusalBody is the Java error envelope: message, then code and reason
// where the refusal has them.
type refusalBody struct {
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

func (h *handlers) fail(w http.ResponseWriter, err error) {
	if ref, ok := AsRefusal(err); ok {
		if ref.Status >= 500 {
			h.s.log().Error("a branch request failed", "error", err)
		}
		apijson.Write(w, ref.Status, refusalBody{Message: ref.Message, Code: ref.Code, Reason: ref.Reason})
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	h.s.log().Error("a branch request failed", "error", err)
	apijson.Write(w, http.StatusInternalServerError, apijson.Problem{Message: "The request could not be completed."})
}
