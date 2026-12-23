// Package workspaceapi is the HTTP side of the workspace lifecycle
// (qits-3341): the routes of the Java WorkspaceController that list, read,
// start, stop, delete, recreate and discard a workspace. The role checks are
// the route table's (internal/api); this package adds the desk binding and
// the bodies.
package workspaceapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

const prefix = "/workspaces/api/workspaces"

// Lifecycle is what the handlers ask of the lifecycle. *lifecycle.Service is one.
type Lifecycle interface {
	List(ctx context.Context, repositoryID string) ([]lifecycle.Workspace, error)
	Get(ctx context.Context, id int64) (lifecycle.Workspace, error)
	ActiveProcess(ctx context.Context, id int64) (string, error)
	LiveAgentIDs(ctx context.Context, rowID int64) ([]string, error)
	ProjectOf(ctx context.Context, rowID int64) (string, bool, error)
	Start(ctx context.Context, id int64) (string, error)
	Stop(ctx context.Context, id int64, by string) error
	Delete(ctx context.Context, id int64, by string) error
	Recreate(ctx context.Context, id int64, by string) (string, error)
	Discard(ctx context.Context, id int64, result string) error
}

// Handlers are the built routes, by their ServeMux pattern, for app.Deps.
func Handlers(l Lifecycle, log *slog.Logger) map[string]http.Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &handlers{l: l, log: log}
	return map[string]http.Handler{
		"GET " + prefix:                               http.HandlerFunc(h.list),
		"GET " + prefix + "/{id}":                     h.row(h.get),
		"GET " + prefix + "/{id}/active-process":      h.row(h.activeProcess),
		"POST " + prefix + "/{id}/ensure-container":   h.row(h.bound(h.ensure)),
		"POST " + prefix + "/{id}/stop-container":     h.row(h.bound(h.stop)),
		"POST " + prefix + "/{id}/delete-container":   h.row(h.bound(h.delete)),
		"POST " + prefix + "/{id}/recreate-container": h.row(h.bound(h.recreate)),
		"POST " + prefix + "/{id}/discard":            h.row(h.bound(h.discard)),
	}
}

type handlers struct {
	l   Lifecycle
	log *slog.Logger
}

type rowHandler func(w http.ResponseWriter, r *http.Request, id int64)

// row reads the {id} path parameter: a number, else 404 as JAX-RS answers.
func (h *handlers) row(next rowHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("id")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			app.JSON(w, http.StatusNotFound, app.Problem{Message: "Workspace not found: " + cut(raw, 64)})
			return
		}
		next(w, r, id)
	})
}

// The desk binding (Java DeskBinding.requireWorkspace).
const (
	roleDesk      = "qits:desk"
	roleDeskAdmin = "qits:desk-admin"
	ownProject    = "The delivery desk may act only within its own project."
)

var unbound = []string{auth.RoleAdmin, "qits:admin-agent", auth.RoleSystem}

// bound refuses a delivery desk acting on a workspace of another project: a
// caller with qits:desk or qits:desk-admin and none of admin, admin-agent and
// system may act only on a workspace whose repository is in its token's
// project. An unknown row is left to the route's 404; a row whose project
// cannot be resolved counts as another's.
func (h *handlers) bound(next rowHandler) rowHandler {
	return func(w http.ResponseWriter, r *http.Request, id int64) {
		c := auth.ClaimsFrom(r.Context())
		if c == nil || !(c.HasRole(roleDesk) || c.HasRole(roleDeskAdmin)) || slices.ContainsFunc(unbound, c.HasRole) {
			next(w, r, id)
			return
		}
		project, found, err := h.l.ProjectOf(r.Context(), id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		if found && (project == "" || !claimMatches(c.Raw, "project", project)) {
			app.JSON(w, http.StatusForbidden, app.Problem{Message: ownProject})
			return
		}
		next(w, r, id)
	}
}

// claimMatches tells whether the validated token's claim name is value, or
// holds it.
func claimMatches(raw, name, value string) bool {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return false
	}
	switch v := claims[name].(type) {
	case string:
		return v == value
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && s == value {
				return true
			}
		}
	}
	return false
}

// principal is the caller's name, as Quarkus names a token's principal: upn,
// then preferred_username, then sub. "" when there is none.
func principal(r *http.Request) string {
	c := auth.ClaimsFrom(r.Context())
	if c == nil {
		return ""
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(c.Raw, claims); err == nil {
		for _, k := range []string{"upn", "preferred_username"} {
			if s, ok := claims[k].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return c.Subject
}

type entry struct {
	Workspace lifecycle.Workspace `json:"workspace"`
}

func (h *handlers) list(w http.ResponseWriter, r *http.Request) {
	list, err := h.l.List(r.Context(), r.URL.Query().Get("repositoryId"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	entries := make([]entry, len(list))
	for i, ws := range list {
		entries[i] = entry{ws}
	}
	app.JSON(w, http.StatusOK, struct {
		Entries []entry `json:"entries"`
	}{entries})
}

func (h *handlers) get(w http.ResponseWriter, r *http.Request, id int64) {
	ws, err := h.l.Get(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, entry{ws})
}

func (h *handlers) activeProcess(w http.ResponseWriter, r *http.Request, id int64) {
	p, err := h.l.ActiveProcess(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, struct {
		TechnicalProcessID *string `json:"technicalProcessId"`
	}{nullable(p)})
}

type started struct {
	Workspace          lifecycle.Workspace `json:"workspace"`
	TechnicalProcessID *string             `json:"technicalProcessId"`
}

func (h *handlers) ensure(w http.ResponseWriter, r *http.Request, id int64) {
	p, err := h.l.Start(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ws, err := h.l.Get(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, started{ws, nullable(p)})
}

// verb runs a container verb on the row and answers the row, its
// affectedAgentIds the live agents read before the verb.
func (h *handlers) verb(w http.ResponseWriter, r *http.Request, id int64, name string,
	run func(ctx context.Context, id int64, by string) error) {
	affected, err := h.l.LiveAgentIDs(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	by := principal(r)
	if err := run(r.Context(), id, by); err != nil {
		h.fail(w, r, err)
		return
	}
	h.audit(id, name, by, affected)
	ws, err := h.l.Get(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ws.AffectedAgentIDs = nonNil(affected)
	app.JSON(w, http.StatusOK, ws)
}

func (h *handlers) stop(w http.ResponseWriter, r *http.Request, id int64) {
	h.verb(w, r, id, "stop-container", h.l.Stop)
}

func (h *handlers) delete(w http.ResponseWriter, r *http.Request, id int64) {
	h.verb(w, r, id, "delete-container", h.l.Delete)
}

func (h *handlers) recreate(w http.ResponseWriter, r *http.Request, id int64) {
	affected, err := h.l.LiveAgentIDs(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	by := principal(r)
	p, err := h.l.Recreate(r.Context(), id, by)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.audit(id, "recreate-container", by, affected)
	ws, err := h.l.Get(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, struct {
		Workspace          lifecycle.Workspace `json:"workspace"`
		TechnicalProcessID *string             `json:"technicalProcessId"`
		AffectedAgentIDs   []string            `json:"affectedAgentIds"`
	}{ws, nullable(p), nonNil(affected)})
}

// maxBody bounds a request body.
const maxBody = 1 << 20

func (h *handlers) discard(w http.ResponseWriter, r *http.Request, id int64) {
	var body struct {
		Result *string `json:"result"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		app.JSON(w, http.StatusRequestEntityTooLarge, app.Problem{Message: "The request body is too large."})
		return
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			app.JSON(w, http.StatusBadRequest, app.Problem{Message: "The request body is not a discard request: " + cut(err.Error(), 200)})
			return
		}
	}
	result := ""
	if body.Result != nil {
		result = *body.Result
	}
	if err := h.l.Discard(r.Context(), id, result); err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, struct {
		Success bool `json:"success"`
	}{true})
}

// audit is the one line each container verb writes.
func (h *handlers) audit(id int64, verb, by string, affected []string) {
	h.log.Info("Workspace "+strconv.FormatInt(id, 10)+" "+verb+" by "+by+"; affected agents ["+strings.Join(affected, ", ")+"]",
		"workspace", id, "verb", verb, "by", by)
}

// fail answers a lifecycle refusal as it is, and anything else as a 500
// that names nothing internal.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	if ref, ok := lifecycle.AsRefusal(err); ok {
		app.JSON(w, ref.Status, app.Problem{Message: ref.Message, Code: ref.Code})
		return
	}
	if httpx.CallerGone(r, err) {
		return
	}
	h.log.Error("a workspace request failed", "error", err)
	app.JSON(w, http.StatusInternalServerError, app.Problem{Message: "The request could not be completed."})
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
