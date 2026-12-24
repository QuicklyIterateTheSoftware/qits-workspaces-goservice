package waits

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apijson"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The wait APIs (Java AgentWaitController, DeskWaitController and
// ProjectAgentWaitController). The role checks are the route table's; this
// adds who may act on which holder, and the bodies.

const (
	agentWaits        = "/workspaces/api/agents/{agentId}/waits"
	deskWaits         = "/workspaces/api/desks/{projectId}/waits"
	projectAgentWaits = "/workspaces/api/project-agent/waits"
	maxBody           = 1 << 20
	maxEcho           = 200
)

// The roles a check reads.
const (
	roleAdmin     = "qits:admin"
	roleSystem    = "qits:system"
	roleDeskAdmin = "qits:desk-admin"
	roleAgent     = "qits:agent"
)

// The 403s.
const (
	ownAgentOnly      = "An agent may declare, list and cancel only its own waits; this credential is not agent "
	ownDeskOnly       = "A desk may declare, list and cancel only its own project's waits; this credential's project is not "
	onlyProjectAgents = "only a project's long-running agent holds these waits"
)

// Handlers are the wait routes, by their ServeMux pattern.
func (s *Service) Handlers() map[string]http.Handler {
	return map[string]http.Handler{
		"POST " + anyWaits:                          http.HandlerFunc(s.createWait),
		"GET " + anyWaits:                           http.HandlerFunc(s.listWaits),
		"DELETE " + anyWaits + "/{waitId}":          http.HandlerFunc(s.cancelWait),
		"POST " + agentWaits:                        http.HandlerFunc(s.createAgentWait),
		"GET " + agentWaits:                         http.HandlerFunc(s.listAgentWaits),
		"DELETE " + agentWaits + "/{waitId}":        http.HandlerFunc(s.cancelAgentWait),
		"POST " + deskWaits:                         http.HandlerFunc(s.createDeskWait),
		"GET " + deskWaits:                          http.HandlerFunc(s.listDeskWaits),
		"DELETE " + deskWaits + "/{waitId}":         http.HandlerFunc(s.cancelDeskWait),
		"POST " + projectAgentWaits:                 http.HandlerFunc(s.createProjectAgentWait),
		"GET " + projectAgentWaits:                  http.HandlerFunc(s.listProjectAgentWaits),
		"DELETE " + projectAgentWaits + "/{waitId}": http.HandlerFunc(s.cancelProjectAgentWait),
	}
}

// --- views ----------------------------------------------------------------------------------

// View is Java WaitView.
type View struct {
	viewStart
	SubjectID *string `json:"subjectId"`
	viewEnd
}

// viewStart and viewEnd are what every wait's view has, around View's SubjectID.
type viewStart struct {
	ID             string          `json:"id"`
	AgentID        *string         `json:"agentId"`
	Label          string          `json:"label"`
	Selection      json.RawMessage `json:"selection"`
	State          string          `json:"state"`
	CreatedAt      *string         `json:"createdAt"`
	ExpiresAt      *string         `json:"expiresAt"`
	MatchedEventID *string         `json:"matchedEventId"`
	ClosedAt       *string         `json:"closedAt"`
	SubjectKind    *string         `json:"subjectKind"`
	SubjectRef     *string         `json:"subjectRef"`
}

type viewEnd struct {
	SubjectQualifiedID *string  `json:"subjectQualifiedId"`
	TargetStates       []string `json:"targetStates"`
	SubjectState       *string  `json:"subjectState"`
	SubjectStateAt     *string  `json:"subjectStateAt"`
	SubjectExpectedBy  *string  `json:"subjectExpectedBy"`
	SubjectError       *string  `json:"subjectError"`
	BrokenReason       *string  `json:"brokenReason"`
}

// ProjectAgentView is Java ProjectAgentWaitView: a View with its work item, by
// its qualified id. It names the subject by its qualified id and its ref only.
type ProjectAgentView struct {
	viewStart
	viewEnd
	Work *string `json:"work"`
}

func instantOf(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return ptr(javaInstant(*t))
}

// ViewOf is a wait's view: its selection as JSON, or as text when the stored
// one is not JSON.
func ViewOf(w store.AgentWait) View {
	v := View{viewStart: viewStart{ID: w.ID.String(), Label: w.Label, State: w.State, CreatedAt: instantOf(&w.CreatedAt),
		ExpiresAt: instantOf(w.ExpiresAt), MatchedEventID: w.MatchedEventID, ClosedAt: instantOf(w.ClosedAt),
		SubjectKind: w.SubjectKind, SubjectRef: w.SubjectRef,
		Selection: json.RawMessage("null")}, SubjectID: w.SubjectID, viewEnd: viewEnd{
		SubjectQualifiedID: w.SubjectQualifiedID, TargetStates: targetStatesOf(w.TargetStates),
		SubjectState: w.SubjectState, SubjectStateAt: instantOf(w.SubjectStateAt),
		SubjectExpectedBy: instantOf(w.SubjectExpectedBy), SubjectError: w.SubjectError, BrokenReason: w.BrokenReason}}
	if w.AgentID != nil {
		v.AgentID = ptr(w.AgentID.String())
	}
	if w.Selection != nil {
		if json.Valid([]byte(*w.Selection)) {
			var b bytes.Buffer
			_ = json.Compact(&b, []byte(*w.Selection))
			v.Selection = b.Bytes()
		} else {
			raw, _ := json.Marshal(*w.Selection)
			v.Selection = raw
		}
	}
	return v
}

func projectAgentViewOf(w store.AgentWait) ProjectAgentView {
	v := ViewOf(w)
	return ProjectAgentView{viewStart: v.viewStart, viewEnd: v.viewEnd, Work: w.WorkQualifiedID}
}

type waitList[T any] struct {
	Waits []T `json:"waits"`
}

// --- the request body -----------------------------------------------------------------------

type createBody struct {
	Label     json.RawMessage `json:"label"`
	Selection json.RawMessage `json:"selection"`
	Timeout   json.RawMessage `json:"timeout"`
	Work      json.RawMessage `json:"work"`
	// The presets (qits-3651), each instead of a selection: a branch's
	// delivery (branch, repository, until) or a release request's outcome.
	Branch         json.RawMessage `json:"branch"`
	Repository     json.RawMessage `json:"repository"`
	Until          json.RawMessage `json:"until"`
	ReleaseRequest json.RawMessage `json:"releaseRequest"`
	// Of /waits only: the holder, and the work item to wait on.
	Agent    json.RawMessage `json:"agent"`
	Desk     json.RawMessage `json:"desk"`
	WorkItem json.RawMessage `json:"workItem"`
	Statuses []string        `json:"statuses"`
}

// scalar is a JSON scalar as Jackson binds it to a String; nil for null or
// absent; ok = false for an object or a list.
func scalar(raw json.RawMessage) (*string, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil, true
	}
	switch t[0] {
	case '{', '[':
		return nil, false
	case '"':
		var s string
		if json.Unmarshal(t, &s) != nil {
			return nil, false
		}
		return &s, true
	}
	s := string(t)
	return &s, true
}

// readBody reads the create body; it answers 400 itself.
func readBody(w http.ResponseWriter, r *http.Request) (createBody, bool) {
	var b createBody
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			apijson.Write(w, http.StatusRequestEntityTooLarge, apijson.Problem{Message: "The request body is too large."})
		} else {
			apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "The request body could not be read."})
		}
		return b, false
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return b, true
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "The request body is not valid JSON for this request."})
		return b, false
	}
	for _, f := range []json.RawMessage{b.Label, b.Timeout, b.Work, b.Branch, b.Repository, b.Until, b.ReleaseRequest,
		b.Agent, b.Desk, b.WorkItem} {
		if _, ok := scalar(f); !ok {
			apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "The request body is not valid JSON for this request."})
			return b, false
		}
	}
	return b, true
}

// declaration is the body's selection, timeout and label, checked as Java's
// selectionOf and timeoutOf: the matcher's reason, the catalogue, and the
// branches the ledger never follows.
func (s *Service) declaration(ctx context.Context, b createBody) (Declaration, error) {
	var d Declaration
	branch, _ := scalar(b.Branch)
	request, _ := scalar(b.ReleaseRequest)
	repository, _ := scalar(b.Repository)
	until, _ := scalar(b.Until)
	sel := bytes.TrimSpace(b.Selection)
	hasSelection := len(sel) > 0 && string(sel) != "null"
	switch {
	case branch != nil && request != nil:
		return d, badRequest("A wait is on a branch or on a release request, not both: give `branch` or `releaseRequest`.")
	case (branch != nil || request != nil) && hasSelection:
		return d, badRequest("`branch` and `releaseRequest` compose the selection themselves; give them or `selection`, not both.")
	case branch == nil && (repository != nil || until != nil):
		return d, badRequest("`repository` and `until` belong to a branch wait; name its `branch`.")
	case branch != nil:
		var err error
		if d, err = BranchDeclaration(BranchPreset{Branch: *branch, Repository: deref(repository), Until: deref(until)}); err != nil {
			return d, err
		}
	case request != nil:
		var err error
		if d, err = ReleaseRequestDeclaration(*request); err != nil {
			return d, err
		}
	}
	if label, _ := scalar(b.Label); (label != nil && !javaBlank(*label)) || d.Label == nil {
		d.Label = label
	}
	if hasSelection {
		parsed, err := selection.Parse(sel)
		if err != nil {
			return d, badRequest("Invalid selection: " + err.Error())
		}
		if r := FieldRefusal(ctx, ShippedCatalog(), s.witnessLog(), s.Settings.FieldWitnessWindow, parsed, s.now(), s.log()); r != "" {
			return d, badRequest("Invalid selection: " + r)
		}
		if r := UnfollowedRefusal(parsed); r != "" {
			return d, badRequest("Invalid selection: " + r)
		}
		d.Selection = &parsed
	}
	if t, _ := scalar(b.Timeout); t != nil && !javaBlank(*t) {
		parsed, ok := parseDuration(javaTrim(*t))
		if !ok {
			return d, badRequest("'" + bounded(*t, maxEcho) + "' is not an ISO-8601 duration such as PT2H or P1D, nor a short one such as 2h or 1h30m.")
		}
		d.Timeout = &parsed
	}
	return d, nil
}

func (s *Service) witnessLog() RecentEvents {
	if s.Recent == nil {
		return nil
	}
	return s.Recent
}

// --- answering ------------------------------------------------------------------------------

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	var e *Error
	if errors.As(err, &e) {
		apijson.Write(w, e.Status, apijson.Problem{Message: e.Message, Code: e.Code})
		return
	}
	level := slog.LevelError
	if httpx.CallerGone(r, err) {
		level = slog.LevelDebug // the caller left; nothing is wrong here (qits-4800)
	}
	s.log().Log(r.Context(), level, "a wait request failed", "path", r.URL.Path, "error", err)
	apijson.Write(w, http.StatusInternalServerError, apijson.Problem{Message: "The request could not be completed."})
}

func uuidOf(raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	return id, err == nil && len(raw) == 36
}

func hasRole(r *http.Request, roles ...string) bool {
	c := auth.ClaimsFrom(r.Context())
	if c == nil {
		return false
	}
	for _, role := range roles {
		if c.HasRole(role) {
			return true
		}
	}
	return false
}

// principal is the caller's name as Quarkus gives it: upn, then
// preferred_username, then sub.
func principal(r *http.Request) string {
	c := auth.ClaimsFrom(r.Context())
	if c == nil {
		return ""
	}
	if v := claim(r, "upn"); v != "" {
		return v
	}
	if v := claim(r, "preferred_username"); v != "" {
		return v
	}
	return c.Subject
}

// claim is a string claim of the validated token, "" when absent or blank.
func claim(r *http.Request, name string) string {
	c := auth.ClaimsFrom(r.Context())
	if c == nil {
		return ""
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(c.Raw, claims); err != nil {
		return ""
	}
	switch v := claims[name].(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v
		}
	case float64, bool:
		return selection.AsString(v)
	}
	return ""
}

// claimMatches is Java MachineIdentity.claimMatches: the claim is the value,
// or "*".
func claimMatches(r *http.Request, name, value string) bool {
	v := claim(r, name)
	return v != "" && (v == "*" || v == value)
}

// --- an agent's waits -----------------------------------------------------------------------

// authorizedAgent is Java AgentWaitController.authorized: admin and system act
// on any agent; a bound desk-admin on an agent of its project; everyone else
// on its own agent only.
func (s *Service) authorizedAgent(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("agentId")
	id, ok := uuidOf(raw)
	if !ok {
		apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Agent not found: " + bounded(raw, maxEcho)})
		return id, false
	}
	err := s.requireLeader(r, id)
	switch {
	case err != nil:
	case hasRole(r, roleAdmin, roleSystem):
	case hasRole(r, roleDeskAdmin) && desk.Bound(r):
		err = s.requireDeskAgent(r, id)
	default:
		err = s.RequireOwnAgent(r.Context(), id, principal(r))
	}
	if err != nil {
		s.fail(w, r, err)
		return id, false
	}
	return id, true
}

// requireLeader keeps everyone but its leader, the platform and the agent
// itself from an ad-hoc agent's waits: a wait's label is said to the agent,
// so declaring one is a way to prompt it. Reading them stays as for any agent.
func (s *Service) requireLeader(r *http.Request, id uuid.UUID) error {
	claims := auth.ClaimsFrom(r.Context())
	if r.Method == http.MethodGet || leader.Platform(claims) {
		return nil
	}
	a, err := s.q.GetAgent(r.Context(), id)
	if isNoRows(err) || (err == nil && a.Kind != store.KindAdhoc) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.CommissionedTokenSubject != nil && principal(r) == *a.CommissionedTokenSubject {
		return nil
	}
	if a.WorkspaceID != nil {
		w, err := s.q.GetWorkspace(r.Context(), *a.WorkspaceID)
		if err != nil && !isNoRows(err) {
			return err
		}
		if err == nil && leader.Leads(claims, w) {
			return nil
		}
	}
	return &Error{Status: http.StatusForbidden, Code: leader.CodeNotLeader, Message: "Another person leads this agent."}
}

// requireDeskAgent is Java DeskBinding.requireAgent: an unknown agent is left
// to the call; a known one's repository must be of the token's project.
func (s *Service) requireDeskAgent(r *http.Request, id uuid.UUID) error {
	a, err := s.q.GetAgent(r.Context(), id)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	project := ""
	if s.Repositories != nil && strings.TrimSpace(a.RepositoryID) != "" {
		if repo, found, err := s.Repositories.Find(r.Context(), a.RepositoryID); err == nil && found {
			project = repo.ProjectID
		}
	}
	if strings.TrimSpace(project) == "" || !claimMatches(r, "project", project) && !desk.IsPlatform(r) {
		return forbidden(desk.OwnProject)
	}
	return nil
}

func (s *Service) createAgentWait(w http.ResponseWriter, r *http.Request) {
	id, ok := s.authorizedAgent(w, r)
	if !ok {
		return
	}
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	d, err := s.declaration(r.Context(), b)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	created, err := s.Create(r.Context(), id, d)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusCreated, ViewOf(created))
}

// stateOf is a ?state of every state: OPEN, MATCHED, BROKEN, TIMED_OUT or
// CANCELLED, any case; none is every state.
func stateOf(raw string) (*string, error) {
	if javaBlank(raw) {
		return nil, nil
	}
	v := strings.ToUpper(javaTrim(raw))
	switch v {
	case store.WaitOpen, store.WaitMatched, store.WaitBroken, store.WaitTimedOut, store.WaitCancelled:
		return &v, nil
	}
	return nil, badRequest("Unknown wait state '" + bounded(raw, maxEcho) +
		"'; use OPEN, MATCHED, BROKEN, TIMED_OUT or CANCELLED.")
}

func (s *Service) listAgentWaits(w http.ResponseWriter, r *http.Request) {
	id, ok := s.authorizedAgent(w, r)
	if !ok {
		return
	}
	state, err := stateOf(r.URL.Query().Get("state"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := s.List(r.Context(), id, state)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := waitList[View]{Waits: make([]View, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, ViewOf(row))
	}
	apijson.Write(w, http.StatusOK, out)
}

func waitIDOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("waitId")
	id, ok := uuidOf(raw)
	if !ok {
		apijson.Write(w, http.StatusNotFound, apijson.Problem{Message: "Wait not found: " + bounded(raw, maxEcho)})
	}
	return id, ok
}

func (s *Service) cancelAgentWait(w http.ResponseWriter, r *http.Request) {
	id, ok := s.authorizedAgent(w, r)
	if !ok {
		return
	}
	wait, ok := waitIDOf(w, r)
	if !ok {
		return
	}
	cancelled, err := s.Cancel(r.Context(), id, wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, ViewOf(cancelled))
}

// --- a desk's waits -------------------------------------------------------------------------

// authorizedDesk is Java DeskWaitController.authorized: admin and system act
// on any project; a desk-admin on the one its token's project claim names.
func (s *Service) authorizedDesk(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("projectId")
	if !hasRole(r, roleAdmin, roleSystem) && (javaBlank(raw) || !claimMatches(r, "project", raw)) {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: ownDeskOnly + bounded(raw, maxEcho) + "."})
		return uuid.Nil, false
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		apijson.Write(w, http.StatusBadRequest, apijson.Problem{Message: "'" + bounded(raw, maxEcho) + "' is not a project id."})
		return uuid.Nil, false
	}
	return id, true
}

func (s *Service) createDeskWait(w http.ResponseWriter, r *http.Request) {
	project, ok := s.authorizedDesk(w, r)
	if !ok {
		return
	}
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	d, err := s.declaration(r.Context(), b)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	created, err := s.CreateForDesk(r.Context(), project, d, principal(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusCreated, ViewOf(created))
}

func (s *Service) listDeskWaits(w http.ResponseWriter, r *http.Request) {
	project, ok := s.authorizedDesk(w, r)
	if !ok {
		return
	}
	state, err := stateOf(r.URL.Query().Get("state"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rows, err := s.ListForDesk(r.Context(), project, state)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := waitList[View]{Waits: make([]View, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, ViewOf(row))
	}
	apijson.Write(w, http.StatusOK, out)
}

func (s *Service) cancelDeskWait(w http.ResponseWriter, r *http.Request) {
	project, ok := s.authorizedDesk(w, r)
	if !ok {
		return
	}
	wait, ok := waitIDOf(w, r)
	if !ok {
		return
	}
	cancelled, err := s.CancelForDesk(r.Context(), project, wait)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusOK, ViewOf(cancelled))
}

// --- a project agent's waits ----------------------------------------------------------------

// projectAgent is Java ProjectAgentCaller: qits:agent, a principal,
// context_kind project-agent and a project claim that is a uuid.
func projectAgent(r *http.Request) (string, uuid.UUID, bool) {
	if !hasRole(r, roleAgent) {
		return "", uuid.Nil, false
	}
	subject := principal(r)
	if javaBlank(subject) || claim(r, "context_kind") != "project-agent" {
		return "", uuid.Nil, false
	}
	project, err := uuid.Parse(strings.TrimSpace(claim(r, "project")))
	if err != nil {
		return "", uuid.Nil, false
	}
	return subject, project, true
}

func (s *Service) requireProjectAgent(w http.ResponseWriter, r *http.Request) (string, uuid.UUID, bool) {
	subject, project, ok := projectAgent(r)
	if !ok {
		apijson.Write(w, http.StatusForbidden, apijson.Problem{Message: onlyProjectAgents})
	}
	return subject, project, ok
}

func (s *Service) createProjectAgentWait(w http.ResponseWriter, r *http.Request) {
	subject, project, ok := s.requireProjectAgent(w, r)
	if !ok {
		return
	}
	b, ok := readBody(w, r)
	if !ok {
		return
	}
	work, _ := scalar(b.Work)
	if work == nil || javaBlank(*work) {
		// A branch wait is held for the item its branch names (ticket/<id>, epic/<id>), as the
		// membership wait is (qits-3651).
		if branch, _ := scalar(b.Branch); branch != nil {
			if m := itemOfBranch.FindStringSubmatch(javaTrim(*branch)); m != nil {
				work = &m[1]
			}
		}
	}
	if work == nil || javaBlank(*work) {
		s.fail(w, r, badRequest("a project agent's wait names its work item: work"))
		return
	}
	// The body's own checks first: they cost no call to qits-projects.
	d, err := s.declaration(r.Context(), b)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	item, workID, err := s.workOfProjectAgent(r.Context(), project, *work)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	created, err := s.CreateForProjectAgent(r.Context(), subject, project, workID, item.QualifiedID, d)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	apijson.Write(w, http.StatusCreated, projectAgentViewOf(created))
}

// projectAgentState is a ?state of open (the default) or all.
func projectAgentState(raw string) (*string, error) {
	if javaBlank(raw) {
		return ptr(store.WaitOpen), nil
	}
	switch strings.ToLower(javaTrim(raw)) {
	case "open":
		return ptr(store.WaitOpen), nil
	case "all":
		return nil, nil
	}
	return nil, badRequest("Unknown wait state '" + bounded(raw, maxEcho) + "'; use open or all.")
}

func (s *Service) listProjectAgentWaits(w http.ResponseWriter, r *http.Request) {
	subject, project, ok := s.requireProjectAgent(w, r)
	if !ok {
		return
	}
	state, err := projectAgentState(r.URL.Query().Get("state"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var workID *uuid.UUID
	if work := r.URL.Query().Get("work"); !javaBlank(work) {
		if id, ok := uuidOf(javaTrim(work)); ok {
			workID = &id
		} else {
			_, id, err := s.workOfProjectAgent(r.Context(), project, work)
			if err != nil {
				s.fail(w, r, err)
				return
			}
			workID = &id
		}
	}
	rows, err := s.ListForProjectAgent(r.Context(), subject, project, workID, state)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := waitList[ProjectAgentView]{Waits: make([]ProjectAgentView, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, projectAgentViewOf(row))
	}
	apijson.Write(w, http.StatusOK, out)
}

func (s *Service) cancelProjectAgentWait(w http.ResponseWriter, r *http.Request) {
	subject, project, ok := s.requireProjectAgent(w, r)
	if !ok {
		return
	}
	wait, ok := waitIDOf(w, r)
	if !ok {
		return
	}
	if _, err := s.CancelForProjectAgent(r.Context(), subject, project, wait); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
