// Package agentapi is the HTTP side of the agent machinery (qits-3344): the
// Java AgentController, AgentDispatchController and the agent list of
// WorkspaceController. The role checks are the route table's
// (internal/api); this package adds the desk binding, an agent's binding to
// itself, and the bodies.
package agentapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const prefix = "/workspaces/api"

// Handlers are the built routes, by their ServeMux pattern.
func Handlers(s *agents.Service, log *slog.Logger) map[string]http.Handler {
	if log == nil {
		log = slog.Default()
	}
	h := &handlers{s: s, log: log}
	routes := map[string]http.Handler{
		"GET " + prefix + "/workspaces/{id}/agents":      http.HandlerFunc(h.workspaceAgents),
		"GET " + prefix + "/agents":                      http.HandlerFunc(h.list),
		"GET " + prefix + "/agents/me":                   http.HandlerFunc(h.me),
		"GET " + prefix + "/projects/{projectId}/agents": http.HandlerFunc(h.projectAgents),
		"PUT " + prefix + "/projects/{projectId}/agents": http.HandlerFunc(h.wantProjectAgents),
		"GET " + prefix + "/agents/{id}":                 h.agent(h.get),
		"POST " + prefix + "/agents":                     http.HandlerFunc(h.create),
		"POST " + prefix + "/agents/{id}/discard":        h.agent(h.bound(h.discard)),
		"POST " + prefix + "/agents/{id}/prompt":         h.agent(h.bound(h.prompt)),
		"POST " + prefix + "/agents/{id}/interrupt":      h.agent(h.bound(h.interrupt)),
		"POST " + prefix + "/agents/{id}/stop":           h.agent(h.bound(h.stop)),
		"POST " + prefix + "/agents/{id}/restart":        h.agent(h.bound(h.restart)),
		"POST " + prefix + "/agents/{id}/renew-token":    h.agent(h.bound(h.renewToken)),
		"GET " + prefix + "/agents/{id}/active-process":  h.agent(h.activeProcess),
		"POST " + prefix + "/agent-dispatches":           http.HandlerFunc(h.dispatch),
		"POST " + prefix + "/agent-dispatches/delivery":  http.HandlerFunc(h.delivery),
		"POST " + prefix + "/agent-dispatches/blocked":   http.HandlerFunc(h.blocked),
		"POST " + prefix + "/agent-dispatches/entity":    http.HandlerFunc(h.entity),
		"GET " + prefix + "/agent-dispatches/references": http.HandlerFunc(h.references),
	}
	maps.Copy(routes, h.adhocRoutes())
	return routes
}

type handlers struct {
	s   *agents.Service
	log *slog.Logger
}

type agentHandler func(w http.ResponseWriter, r *http.Request, id uuid.UUID)

// agent reads the {id} path parameter: a UUID, else 404 as Java answers.
func (h *handlers) agent(next agentHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("id")
		id, err := uuid.Parse(raw)
		if err != nil {
			app.JSON(w, http.StatusNotFound, app.Problem{Message: "Agent not found: " + cut(raw, 64)})
			return
		}
		next(w, r, id)
	})
}

// --- the bindings (Java DeskBinding and the agent's own) ---------------------------------------

const (
	roleDesk      = "qits:desk"
	roleDeskAdmin = "qits:desk-admin"
	roleAgent     = "qits:agent"
	roleAdminAg   = "qits:admin-agent"
	ownProject    = "The delivery desk may act only within its own project."
	// deskPromptsOwnProject is the dispatch API's refusal of another project's item.
	deskPromptsOwnProject = "The delivery desk may prompt only the agents of its own project."
	noAdminAgent          = "The delivery desk may not create an admin agent: it would hold a workspace-admin " +
		"credential, pushes included."
	// adminNotPorted refuses admin: true to everyone else: admin agents are not ported (owner ruling).
	adminNotPorted = "This service creates no admin agent: an admin agent would hold the host's docker socket, " +
		"and this service has none."
	dispatchNoAdmin = "This API never creates an admin agent: an admin agent holds the host's docker socket and " +
		"comes only from a person's API, POST /workspaces/api/agents."
)

var unbound = []string{auth.RoleAdmin, roleAdminAg, auth.RoleSystem}

// boundDesk: a caller with qits:desk or qits:desk-admin and none of admin,
// admin-agent and system acts only within its token's project.
func boundDesk(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	return c != nil && (c.HasRole(roleDesk) || c.HasRole(roleDeskAdmin)) && !slices.ContainsFunc(unbound, c.HasRole)
}

// agentOnly: a caller whose only power here is qits:agent.
func agentOnly(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	return c != nil && c.HasRole(roleAgent) &&
		!slices.ContainsFunc([]string{auth.RoleAdmin, roleAdminAg, auth.RoleSystem, roleDeskAdmin, roleDesk}, c.HasRole)
}

// requireProject refuses a bound desk whose token does not name project.
func requireProject(r *http.Request, project, message string) error {
	c := auth.ClaimsFrom(r.Context())
	if project == "" || c == nil || !claimMatches(c.Raw, "project", project) {
		return &lifecycle.Refusal{Status: http.StatusForbidden, Message: message}
	}
	return nil
}

// requireRepository refuses a repository of another project; one that cannot
// be looked up counts as such, and an unknown one is the API's 404.
func (h *handlers) requireRepository(r *http.Request, repositoryID string) error {
	if !boundDesk(r) {
		return nil
	}
	project, found, err := h.s.ProjectOfRepository(r.Context(), repositoryID)
	if err != nil {
		return &lifecycle.Refusal{Status: http.StatusForbidden, Message: ownProject}
	}
	if !found {
		return notFound("Repository not found: ", repositoryID)
	}
	return requireProject(r, project, ownProject)
}

// bound refuses a bound desk acting on another project's agent; an unknown
// agent is left to the route's 404.
func (h *handlers) bound(next agentHandler) agentHandler {
	return func(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
		if err := h.requireAgent(r, id); err != nil {
			h.fail(w, r, err)
			return
		}
		next(w, r, id)
	}
}

func (h *handlers) requireAgent(r *http.Request, id uuid.UUID) error {
	if !boundDesk(r) {
		return nil
	}
	project, found, err := h.s.ProjectOfAgent(r.Context(), id)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	return requireProject(r, project, ownProject)
}

// requireWorkItem checks a bound desk against every agent of the work item,
// whatever its state: the set a delivery or a mark acts on. An item with no
// agent is no violation, as nothing is acted on. Java checks only the ACTIVE
// agent, so an OBSOLETE or REMOVED one of another project was reachable.
func (h *handlers) requireWorkItem(r *http.Request, workID string) error {
	if !boundDesk(r) {
		return nil
	}
	projects, err := h.s.ProjectsOfWork(r.Context(), workID)
	if err != nil {
		return err
	}
	for _, p := range projects {
		if err := requireProject(r, p, deskPromptsOwnProject); err != nil {
			return err
		}
	}
	return nil
}

// requireDispatch checks a bound desk's dispatch against what it can act
// on, not only the repository it names: every existing agent of the work
// item (requireWorkItem; Dispatch also refuses an agent in another
// repository) and the own project, at qits-projects, of the work item and of
// each item in also. An item qits-projects does not know, or cannot be asked
// about, is refused.
func (h *handlers) requireDispatch(r *http.Request, repositoryID, workID string, also ...*string) error {
	if !boundDesk(r) {
		return nil
	}
	if err := h.requireRepository(r, repositoryID); err != nil {
		return err
	}
	if err := h.requireWorkItem(r, workID); err != nil {
		return err
	}
	ids := []string{workID}
	for _, v := range also {
		if id := str(v); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		project, found, err := h.s.ProjectOfWorkItem(r.Context(), id)
		if err != nil {
			return &lifecycle.Refusal{Status: http.StatusForbidden, Message: ownProject}
		}
		if !found {
			return notFound("Work item not found: ", id)
		}
		if err := requireProject(r, project, ownProject); err != nil {
			return err
		}
	}
	return nil
}

func trimmedPtr(v *string) *string {
	t := strings.TrimSpace(str(v))
	return &t
}

func notFound(what, id string) error {
	return &lifecycle.Refusal{Status: http.StatusNotFound, Message: what + cut(id, 100)}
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

// principal is the caller's name: upn, then preferred_username, then sub.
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

func subject(r *http.Request) string {
	if c := auth.ClaimsFrom(r.Context()); c != nil {
		return c.Subject
	}
	return ""
}

// --- the bodies --------------------------------------------------------------------------------

// maxBody bounds a request body.
const maxBody = 1 << 20

// read decodes the JSON body into v; an empty body leaves v as it is.
func read(w http.ResponseWriter, r *http.Request, v any) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return &lifecycle.Refusal{Status: http.StatusRequestEntityTooLarge, Message: "The request body is too large."}
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return &lifecycle.Refusal{Status: http.StatusBadRequest, Message: "The request body cannot be read: " + cut(err.Error(), 200)}
	}
	return nil
}

func required(name string, v *string) error {
	if v == nil || strings.TrimSpace(*v) == "" {
		return &lifecycle.Refusal{Status: http.StatusBadRequest, Message: name + " must not be blank"}
	}
	return nil
}

// workItem normalizes the id of a work item in place, before any check, so
// that every check, the call and the database see one value: without spaces
// around it, and a uuid in lower case. A text that cannot be an id is no item.
func workItem(v *string) error {
	*v = strings.TrimSpace(*v)
	if !lifecycle.PathRef(*v) {
		return notFound("Work item not found: ", *v)
	}
	if id, err := uuid.Parse(*v); err == nil && len(*v) == 36 {
		*v = id.String()
	}
	return nil
}

// requiredWorkItem is workItem for the field workId, which must be there.
func requiredWorkItem(v *string) error {
	if err := required("workId", v); err != nil {
		return err
	}
	return workItem(v)
}

func harnessOf(v *string) (string, error) {
	if v == nil {
		return "", nil
	}
	switch *v {
	case store.HarnessClaude, store.HarnessKimi:
		return *v, nil
	}
	return "", &lifecycle.Refusal{Status: http.StatusBadRequest, Message: "Unknown harness: " + cut(*v, 40)}
}

func str(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// --- the routes --------------------------------------------------------------------------------

type agentList struct {
	Agents []agents.Agent `json:"agents"`
}

func (h *handlers) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var workID, state *string
	var workspaceID *int64
	if v := q.Get("workId"); q.Has("workId") {
		workID = &v
	}
	if v := q.Get("workspaceId"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			app.JSON(w, http.StatusNotFound, app.Problem{Message: "Not a workspace id: " + cut(v, 64)})
			return
		}
		workspaceID = &n
	}
	if v := q.Get("state"); v != "" {
		upper := strings.ToUpper(v)
		switch upper {
		case store.AgentActive, store.AgentObsolete, store.AgentRemoved:
			state = &upper
		default:
			app.JSON(w, http.StatusNotFound, app.Problem{Message: "Not an agent state: " + cut(v, 64)})
			return
		}
	}
	list, err := h.s.List(r.Context(), workID, workspaceID, state, q.Get("projectId"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, agentList{list})
}

func (h *handlers) workspaceAgents(w http.ResponseWriter, r *http.Request) {
	raw := r.PathValue("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		app.JSON(w, http.StatusNotFound, app.Problem{Message: "Workspace not found: " + cut(raw, 64)})
		return
	}
	list, err := h.s.ListLiveInWorkspace(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, agentList{list})
}

func (h *handlers) me(w http.ResponseWriter, r *http.Request) {
	m, err := h.s.Me(r.Context(), subject(r))
	h.answer(w, r, m, err)
}

func (h *handlers) get(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	a, err := h.s.Get(r.Context(), id)
	h.answer(w, r, a, err)
}

type createRequest struct {
	RepositoryID  *string `json:"repositoryId"`
	WorkID        *string `json:"workId"`
	EntityID      *string `json:"entityId"`
	Kind          *string `json:"kind"`
	WrapperBranch *string `json:"wrapperBranch"`
	Admin         bool    `json:"admin"`
	Harness       *string `json:"harness"`
	Instruction   *string `json:"instruction"`
}

func (h *handlers) create(w http.ResponseWriter, r *http.Request) {
	var b createRequest
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := firstRefusal(b); err != nil {
		h.fail(w, r, err)
		return
	}
	if b.Admin {
		if boundDesk(r) {
			h.fail(w, r, &lifecycle.Refusal{Status: http.StatusForbidden, Message: noAdminAgent})
			return
		}
		h.fail(w, r, &lifecycle.Refusal{Status: http.StatusBadRequest, Message: adminNotPorted})
		return
	}
	harness, err := harnessOf(b.Harness)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.requireDispatch(r, *b.RepositoryID, *b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	epic := strings.EqualFold(str(b.Kind), "EPIC")
	branch := str(b.WrapperBranch)
	if strings.TrimSpace(branch) == "" {
		item := str(b.EntityID)
		if strings.TrimSpace(item) == "" {
			item = *b.WorkID
		}
		if epic {
			branch = "epic/" + item
		} else {
			branch = "ticket/" + item
		}
	}
	req := agents.Request{RepositoryID: *b.RepositoryID, WrapperBranch: branch, WorkID: *b.WorkID, EntityID: b.EntityID,
		Harness: harness, Instruction: b.Instruction}
	if epic {
		req.EpicID = b.WorkID
	} else {
		req.TicketID = b.WorkID
	}
	d, err := h.s.Dispatch(r.Context(), req)
	h.answer(w, r, d, err)
}

func firstRefusal(b createRequest) error {
	if err := required("repositoryId", b.RepositoryID); err != nil {
		return err
	}
	return requiredWorkItem(b.WorkID)
}

func (h *handlers) discard(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	var b struct {
		Force bool `json:"force"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	a, err := h.s.Discard(r.Context(), id, b.Force, principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) prompt(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	var b struct {
		Text         *string `json:"text"`
		CompactFirst bool    `json:"compactFirst"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := required("text", b.Text); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.s.MayPrompt(r.Context(), id, auth.ClaimsFrom(r.Context())); err != nil {
		h.fail(w, r, err)
		return
	}
	by := principal(r)
	if by == "" {
		by = "an unnamed caller"
	}
	d, err := h.s.Deliver(r.Context(), id, *b.Text, b.CompactFirst, by)
	h.answer(w, r, d, err)
}

func (h *handlers) interrupt(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	d, err := h.s.Interrupt(r.Context(), id, principal(r))
	h.answer(w, r, d, err)
}

func (h *handlers) stop(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	a, err := h.s.Stop(r.Context(), id, principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) restart(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	a, err := h.s.Restart(r.Context(), id, principal(r))
	h.answer(w, r, a, err)
}

// noSystemRenewal refuses a token renewal to the system credential, which the
// role check admits on every route: a renewal is a person's (qits-4742).
const noSystemRenewal = "A token renewal is a person's: the platform's system credential renews no agent's token."

// systemOnly: a caller whose only power here is qits:system, which the role
// check admits on every route. One holding a person's role as well is that person.
func systemOnly(r *http.Request) bool {
	c := auth.ClaimsFrom(r.Context())
	return c == nil || c.HasRole(auth.RoleSystem) &&
		!slices.ContainsFunc([]string{auth.RoleAdmin, roleAdminAg, roleDeskAdmin, roleDesk}, c.HasRole)
}

// renewToken renews the agent's qits-idp token (qits-4742); the body, optional,
// is {"force": bool}.
func (h *handlers) renewToken(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	if systemOnly(r) {
		h.fail(w, r, &lifecycle.Refusal{Status: http.StatusForbidden, Message: noSystemRenewal})
		return
	}
	var b struct {
		Force bool `json:"force"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	a, err := h.s.RenewToken(r.Context(), id, b.Force, principal(r))
	h.answer(w, r, a, err)
}

func (h *handlers) activeProcess(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	p, err := h.s.ActiveProcessOf(r.Context(), id)
	var out *string
	if p != "" {
		out = &p
	}
	h.answer(w, r, struct {
		TechnicalProcessID *string `json:"technicalProcessId"`
	}{out}, err)
}

type dispatchRequest struct {
	RepositoryID  *string `json:"repositoryId"`
	WrapperBranch *string `json:"wrapperBranch"`
	WorkID        *string `json:"workId"`
	EntityID      *string `json:"entityId"`
	EntityTitle   *string `json:"entityTitle"`
	EntityStatus  *string `json:"entityStatus"`
	EntityBlocked *bool   `json:"entityBlocked"`
	TicketID      *string `json:"ticketId"`
	EpicID        *string `json:"epicId"`
	Admin         *bool   `json:"admin"`
	Harness       *string `json:"harness"`
	Instruction   *string `json:"instruction"`
}

func (h *handlers) dispatch(w http.ResponseWriter, r *http.Request) {
	var b dispatchRequest
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	for _, f := range []struct {
		name string
		v    *string
	}{{"repositoryId", b.RepositoryID}, {"wrapperBranch", b.WrapperBranch}, {"workId", b.WorkID}} {
		if err := required(f.name, f.v); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	for _, v := range []*string{b.WorkID, b.TicketID, b.EpicID} {
		if v == nil || strings.TrimSpace(*v) == "" {
			continue
		}
		if err := workItem(v); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	if b.Admin != nil && *b.Admin {
		h.fail(w, r, &lifecycle.Refusal{Status: http.StatusBadRequest, Message: dispatchNoAdmin})
		return
	}
	harness, err := harnessOf(b.Harness)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.requireDispatch(r, *b.RepositoryID, *b.WorkID, trimmedPtr(b.TicketID), trimmedPtr(b.EpicID)); err != nil {
		h.fail(w, r, err)
		return
	}
	req := agents.Request{RepositoryID: *b.RepositoryID, WrapperBranch: *b.WrapperBranch, WorkID: *b.WorkID,
		EntityID: b.EntityID, TicketID: b.TicketID, EpicID: b.EpicID, Harness: harness, Instruction: b.Instruction}
	if b.EntityTitle != nil || b.EntityStatus != nil || b.EntityBlocked != nil {
		req.Facts = &agents.Facts{Title: b.EntityTitle, Status: b.EntityStatus, Blocked: b.EntityBlocked != nil && *b.EntityBlocked}
	}
	d, err := h.s.Dispatch(r.Context(), req)
	h.answer(w, r, d, err)
}

func (h *handlers) delivery(w http.ResponseWriter, r *http.Request) {
	var b struct {
		WorkID       *string `json:"workId"`
		Text         *string `json:"text"`
		CompactFirst bool    `json:"compactFirst"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := requiredWorkItem(b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := required("text", b.Text); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.requireWorkItem(r, *b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	d, err := h.s.DeliverToWork(r.Context(), *b.WorkID, *b.Text, b.CompactFirst)
	h.answer(w, r, d, err)
}

func (h *handlers) blocked(w http.ResponseWriter, r *http.Request) {
	var b struct {
		WorkID      *string `json:"workId"`
		Blocked     bool    `json:"blocked"`
		BlockSource *string `json:"blockSource"`
		BlockedBy   *string `json:"blockedBy"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := requiredWorkItem(b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := h.requireWorkItem(r, *b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	m, err := h.s.MarkBlocked(r.Context(), *b.WorkID, b.Blocked, cutPtr(b.BlockSource), cutPtr(b.BlockedBy))
	h.answer(w, r, m, err)
}

func (h *handlers) entity(w http.ResponseWriter, r *http.Request) {
	var b struct {
		WorkID      *string `json:"workId"`
		Title       *string `json:"title"`
		Status      *string `json:"status"`
		Blocked     *bool   `json:"blocked"`
		BlockSource *string `json:"blockSource"`
		BlockedBy   *string `json:"blockedBy"`
	}
	if err := read(w, r, &b); err != nil {
		h.fail(w, r, err)
		return
	}
	if err := requiredWorkItem(b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	if b.Blocked == nil {
		h.fail(w, r, &lifecycle.Refusal{Status: http.StatusBadRequest, Message: "blocked must not be null"})
		return
	}
	if err := h.requireWorkItem(r, *b.WorkID); err != nil {
		h.fail(w, r, err)
		return
	}
	m, err := h.s.MarkEntity(r.Context(), *b.WorkID, agents.Facts{Title: cutPtr(b.Title), Status: cutPtr(b.Status), Blocked: *b.Blocked},
		cutPtr(b.BlockSource), cutPtr(b.BlockedBy))
	h.answer(w, r, m, err)
}

// maxRefs bounds the ids a references read takes.
const maxRefs = 500

func (h *handlers) references(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var all []string
	for _, k := range []string{"workId", "ticketId", "epicId"} {
		for _, v := range q[k] {
			if strings.TrimSpace(v) != "" && len(all) < maxRefs {
				all = append(all, v)
			}
		}
	}
	list, err := h.s.Referencing(r.Context(), all)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	type entry struct {
		Agent agents.Agent `json:"agent"`
	}
	entries := make([]entry, len(list))
	for i, a := range list {
		entries[i] = entry{a}
	}
	app.JSON(w, http.StatusOK, struct {
		Entries []entry `json:"entries"`
	}{entries})
}

// --- the answers -------------------------------------------------------------------------------

func (h *handlers) answer(w http.ResponseWriter, r *http.Request, v any, err error) {
	if err != nil {
		h.fail(w, r, err)
		return
	}
	app.JSON(w, http.StatusOK, v)
}

// fail answers a refusal as it is, and anything else as a 500 that names
// nothing internal.
func (h *handlers) fail(w http.ResponseWriter, r *http.Request, err error) {
	if ref, ok := lifecycle.AsRefusal(err); ok {
		app.JSON(w, ref.Status, app.Problem{Message: ref.Message, Code: ref.Code})
		return
	}
	if httpx.CallerGone(r, err) {
		return
	}
	h.log.Error("an agent request failed", "error", err)
	app.JSON(w, http.StatusInternalServerError, app.Problem{Message: "The request could not be completed."})
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// cutPtr bounds a stored free text.
func cutPtr(s *string) *string {
	if s == nil {
		return nil
	}
	v := cut(*s, 500)
	return &v
}
