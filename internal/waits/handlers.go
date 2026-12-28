package waits

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/leader"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The wait APIs (Java AgentWaitController, DeskWaitController and
// ProjectAgentWaitController). The role checks are the route table's; this
// adds who may act on which holder, and the bodies.

const (
	maxEcho = 200
)

// The roles a check reads.
const (
	roleAdmin      = "qits:admin"
	roleAdminAgent = "qits:admin-agent"
	roleSystem     = "qits:system"
	roleDeskAdmin  = "qits:desk-admin"
	roleAgent      = "qits:agent"
)

// everyHolder are the roles that act on every agent's and every desk's waits:
// an admin agent does as a person does (qits-5558).
var everyHolder = []string{roleAdmin, roleAdminAgent, roleSystem}

// The 403s.
const (
	ownAgentOnly      = "An agent may declare, list and cancel only its own waits; this credential is not agent "
	ownDeskOnly       = "A desk may declare, list and cancel only its own project's waits; this credential's project is not "
	onlyProjectAgents = "only a project's long-running agent holds these waits"
)

// API is the operations of the waits.
type API struct{ Service *Service }

// --- views ----------------------------------------------------------------------------------

// The shapes of the API, as docs/openapi.yml has them.
type (
	// View is a wait of an agent or a desk.
	View = apigen.WaitView
	// ProjectAgentView is a wait of a project's long-running agent, with its work item, by its
	// qualified id. It names the subject by its qualified id and its ref only.
	ProjectAgentView = apigen.ProjectAgentWaitView
)

// instantOf is a time as Java writes it, null for none.
func instantOf(t *time.Time) json.RawMessage {
	if t == nil {
		return json.RawMessage("null")
	}
	return textOf(javaInstant(*t))
}

func textOf(s string) json.RawMessage {
	raw, _ := json.Marshal(s) // a string does not fail
	return raw
}

// ViewOf is a wait's view: its selection as JSON, or as text when the stored
// one is not JSON.
func ViewOf(w store.AgentWait) View {
	h := heldView(w)
	return View{ID: h.ID, AgentID: h.AgentID, Label: h.Label, Selection: h.Selection, State: h.State, CreatedAt: h.CreatedAt,
		ExpiresAt: h.ExpiresAt, MatchedEventID: h.MatchedEventID, ClosedAt: h.ClosedAt, SubjectKind: h.SubjectKind,
		SubjectRef: h.SubjectRef, SubjectQualifiedID: h.SubjectQualifiedID, SubjectProjectSlug: h.SubjectProjectSlug, TargetStates: h.TargetStates,
		SubjectState: h.SubjectState, SubjectStateAt: h.SubjectStateAt, SubjectExpectedBy: h.SubjectExpectedBy,
		SubjectError: h.SubjectError, BrokenReason: h.BrokenReason, Work: deref(w.WorkQualifiedID)}
}

func projectAgentViewOf(w store.AgentWait) ProjectAgentView {
	h := heldView(w)
	return ProjectAgentView{ID: h.ID, AgentID: h.AgentID, Label: h.Label, Selection: h.Selection, State: h.State, CreatedAt: h.CreatedAt,
		ExpiresAt: h.ExpiresAt, MatchedEventID: h.MatchedEventID, ClosedAt: h.ClosedAt, SubjectKind: h.SubjectKind,
		SubjectRef: h.SubjectRef, SubjectQualifiedID: h.SubjectQualifiedID, SubjectProjectSlug: h.SubjectProjectSlug, TargetStates: h.TargetStates,
		SubjectState: h.SubjectState, SubjectStateAt: h.SubjectStateAt, SubjectExpectedBy: h.SubjectExpectedBy,
		SubjectError: h.SubjectError, BrokenReason: h.BrokenReason, Work: w.WorkQualifiedID}
}

func viewsOf(rows []store.AgentWait) apigen.WaitList {
	out := apigen.WaitList{Waits: make([]View, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, ViewOf(row))
	}
	return out
}

// --- the request body -----------------------------------------------------------------------

// createBody is a declaration's body. The three APIs beside /waits take the same one, and leave
// alone the fields their holder has no use for.
type createBody = apigen.DeclareWaitRequest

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

const notThisJSON = "The request body is not valid JSON for this request."

var bodies = calls.Bodies{Invalid: calls.Saying(notThisJSON)}

// readBody reads a declaration's body, and refuses a field that is no scalar.
func readBody(read func(limit int64) (createBody, error)) (createBody, error) {
	b, err := calls.Body(bodies, read)
	if err != nil {
		return b, err
	}
	for _, f := range []json.RawMessage{b.Label, b.Timeout, b.Work, b.Branch, b.Repository, b.Until, b.ReleaseRequest,
		b.Agent, b.Desk, b.WorkItem} {
		if _, ok := scalar(f); !ok {
			return b, badRequest(notThisJSON)
		}
	}
	return b, nil
}

// rawBody is readBody for an API whose document names only some of the fields.
func rawBody(read func(limit int64) (json.RawMessage, error)) (createBody, error) {
	return readBody(func(limit int64) (b createBody, _ error) {
		raw, err := read(limit)
		if err == nil {
			err = json.Unmarshal(raw, &b)
		}
		return b, err
	})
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
	project := javaTrim(b.Project)
	sel := bytes.TrimSpace(b.Selection)
	hasSelection := len(sel) > 0 && string(sel) != "null"
	switch {
	case branch != nil && request != nil:
		return d, badRequest("A wait is on a branch or on a release request, not both: give `branch` or `releaseRequest`.")
	case (branch != nil || request != nil) && hasSelection:
		return d, badRequest("`branch` and `releaseRequest` compose the selection themselves; give them or `selection`, not both.")
	case branch == nil && (repository != nil || until != nil):
		return d, badRequest("`repository` and `until` belong to a branch wait; name its `branch`.")
	case branch == nil && project != "":
		return d, badRequest("`project` belongs to a branch wait; name its `branch`. In a selection it is the condition projectSlug=<slug>.")
	case branch != nil:
		var err error
		if d, err = BranchDeclaration(BranchPreset{Branch: *branch, Repository: deref(repository), ProjectSlug: project, Until: deref(until)}); err != nil {
			return d, err
		}
		if project != "" {
			// The turn that ends the wait names it by its label.
			*d.Label += " (project " + project + ")"
		}
	case request != nil:
		id, err := s.readableRequest(ctx, *request)
		if err != nil {
			return d, err
		}
		if d, err = ReleaseRequestDeclaration(id); err != nil {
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

// --- the caller ----------------------------------------------------------------------------
func uuidOf(raw string) (uuid.UUID, bool) {
	id, err := uuid.Parse(raw)
	return id, err == nil && len(raw) == 36
}

func hasRole(ctx context.Context, roles ...string) bool {
	c := auth.ClaimsFrom(ctx)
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
func principal(ctx context.Context) string {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return ""
	}
	if v := claim(ctx, "upn"); v != "" {
		return v
	}
	if v := claim(ctx, "preferred_username"); v != "" {
		return v
	}
	return c.Subject
}

// claim is a string claim of the validated token, "" when absent or blank.
func claim(ctx context.Context, name string) string {
	c := auth.ClaimsFrom(ctx)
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
func claimMatches(ctx context.Context, name, value string) bool {
	v := claim(ctx, name)
	return v != "" && (v == "*" || v == value)
}

// --- an agent's waits -----------------------------------------------------------------------

// authorizedAgent is Java AgentWaitController.authorized: everyHolder acts
// on any agent; a bound desk-admin on an agent of its project; everyone else
// on its own agent only. writes says that the call is no read.
func (s *Service) authorizedAgent(ctx context.Context, raw string, writes bool) (uuid.UUID, error) {
	id, ok := uuidOf(raw)
	if !ok {
		return id, notFound("Agent not found: " + bounded(raw, maxEcho))
	}
	if writes {
		if err := s.requireLeader(ctx, id); err != nil {
			return id, err
		}
	}
	switch {
	case hasRole(ctx, everyHolder...):
		return id, nil
	case hasRole(ctx, roleDeskAdmin) && desk.Bound(ctx):
		return id, s.requireDeskAgent(ctx, id)
	}
	return id, s.RequireOwnAgent(ctx, id, principal(ctx))
}

// requireLeader keeps everyone but its leader, the platform and the agent
// itself from an ad-hoc agent's waits: a wait's label is said to the agent,
// so declaring one is a way to prompt it. Reading them stays as for any agent.
func (s *Service) requireLeader(ctx context.Context, id uuid.UUID) error {
	claims := auth.ClaimsFrom(ctx)
	if leader.Platform(claims) {
		return nil
	}
	a, err := s.q.GetAgent(ctx, id)
	if isNoRows(err) || (err == nil && a.Kind != apigen.AgentKindAdhoc.String()) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.CommissionedTokenSubject != nil && principal(ctx) == *a.CommissionedTokenSubject {
		return nil
	}
	if a.WorkspaceID != nil {
		w, err := s.q.GetWorkspace(ctx, *a.WorkspaceID)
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
// to the call; a known one's repository must be of the token's project, or of
// any for the platform's desk (desk.IsPlatform).
func (s *Service) requireDeskAgent(ctx context.Context, id uuid.UUID) error {
	a, err := s.q.GetAgent(ctx, id)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return err
	}
	project := ""
	if s.Repositories != nil && strings.TrimSpace(a.Repository().Key()) != "" {
		if repo, found, err := s.Repositories.Find(ctx, a.Repository().Key()); err == nil && found {
			project = repo.ProjectSlug
		}
	}
	if strings.TrimSpace(project) == "" || claim(ctx, "project") != "*" && !desk.InProject(ctx, project) {
		return forbidden(desk.OwnProject)
	}
	return nil
}

func (a API) createAgentWait(ctx context.Context, call apigen.CreateAgentWaitCall) (none apigen.CreateAgentWaitAnswer, _ error) {
	id, err := a.Service.authorizedAgent(ctx, call.AgentID(), true)
	if err != nil {
		return none, err
	}
	b, err := rawBody(call.Body)
	if err != nil {
		return none, err
	}
	created, err := a.Service.declareFor(ctx, holder{agent: id}, onItsOwnAPI(b), "")
	return apigen.CreateAgentWait201(ViewOf(created)), err
}

// onItsOwnAPI is a body of an API older than /waits, which knows no wait on a
// work item and no project: those fields are left alone there, as ever.
func onItsOwnAPI(b createBody) createBody {
	b.WorkItem, b.Statuses, b.Project = nil, nil, ""
	return b
}

// stateOf is a ?state of every state: OPEN, MATCHED, BROKEN, TIMED_OUT or
// CANCELLED, any case; none is every state.
func stateOf(raw string) (*string, error) {
	if javaBlank(raw) {
		return nil, nil
	}
	v := strings.ToUpper(javaTrim(raw))
	switch v {
	case apigen.AgentWaitStateOpen.String(), apigen.AgentWaitStateMatched.String(), apigen.AgentWaitStateBroken.String(), apigen.AgentWaitStateTimedOut.String(), apigen.AgentWaitStateCancelled.String():
		return &v, nil
	}
	return nil, badRequest("Unknown wait state '" + bounded(raw, maxEcho) +
		"'; use OPEN, MATCHED, BROKEN, TIMED_OUT or CANCELLED.")
}

func (a API) listAgentWaits(ctx context.Context, call apigen.ListAgentWaitsCall) (none apigen.ListAgentWaitsAnswer, _ error) {
	id, err := a.Service.authorizedAgent(ctx, call.AgentID(), false)
	if err != nil {
		return none, err
	}
	state, err := stateOf(call.State())
	if err != nil {
		return none, err
	}
	item, err := a.Service.itemOfAgent(ctx, id, call.Work())
	if err != nil {
		return none, err
	}
	rows, err := a.Service.List(ctx, id, item, state)
	return apigen.ListAgentWaits200(viewsOf(rows)), err
}

func waitID(raw string) (uuid.UUID, error) {
	id, ok := uuidOf(raw)
	if !ok {
		return id, notFound("Wait not found: " + bounded(raw, maxEcho))
	}
	return id, nil
}

func (a API) cancelAgentWait(ctx context.Context, call apigen.CancelAgentWaitCall) (none apigen.CancelAgentWaitAnswer, _ error) {
	id, err := a.Service.authorizedAgent(ctx, call.AgentID(), true)
	if err != nil {
		return none, err
	}
	wait, err := waitID(call.WaitID())
	if err != nil {
		return none, err
	}
	cancelled, err := a.Service.Cancel(ctx, id, wait)
	return apigen.CancelAgentWait200(ViewOf(cancelled)), err
}

// --- a desk's waits -------------------------------------------------------------------------

// holdsPlatformWaits is desk.HoldsPlatformWaits, for where a parameter is named desk.
func holdsPlatformWaits(ctx context.Context) bool { return desk.HoldsPlatformWaits(ctx) }

// platformProject is the platform's own project, whose desk's waits are those of a desk that names none.
var platformProject = project{slug: desk.PlatformProject}

// authorizedDesk is Java DeskWaitController.authorized: everyHolder acts
// on any project; a desk-admin on the one its token's project claim names, and
// one of desk.HoldsPlatformWaits on the platform's own.
func (s *Service) authorizedDesk(ctx context.Context, raw string) (none project, _ error) {
	if !hasRole(ctx, everyHolder...) {
		own := !javaBlank(raw) && claimMatches(ctx, "project", raw)
		if id, ok := uuidOf(raw); ok && holdsPlatformWaits(ctx) {
			p, err := s.projectByID(ctx, id)
			if err != nil {
				return none, err
			}
			own = p.slug == platformProject.slug && raw == id.String()
		}
		if !own {
			return none, forbidden(ownDeskOnly + bounded(raw, maxEcho) + ".")
		}
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return none, badRequest("'" + bounded(raw, maxEcho) + "' is not a project id.")
	}
	return s.projectByID(ctx, id)
}

func (a API) createDeskWait(ctx context.Context, call apigen.CreateDeskWaitCall) (none apigen.CreateDeskWaitAnswer, _ error) {
	project, err := a.Service.authorizedDesk(ctx, call.ProjectID())
	if err != nil {
		return none, err
	}
	b, err := rawBody(call.Body)
	if err != nil {
		return none, err
	}
	created, err := a.Service.declareFor(ctx, holder{desk: project}, onItsOwnAPI(b), principal(ctx))
	return apigen.CreateDeskWait201(ViewOf(created)), err
}

func (a API) listDeskWaits(ctx context.Context, call apigen.ListDeskWaitsCall) (none apigen.ListDeskWaitsAnswer, _ error) {
	project, err := a.Service.authorizedDesk(ctx, call.ProjectID())
	if err != nil {
		return none, err
	}
	state, err := stateOf(call.State())
	if err != nil {
		return none, err
	}
	rows, err := a.Service.ListForDesk(ctx, project, state)
	return apigen.ListDeskWaits200(viewsOf(rows)), err
}

func (a API) cancelDeskWait(ctx context.Context, call apigen.CancelDeskWaitCall) (none apigen.CancelDeskWaitAnswer, _ error) {
	project, err := a.Service.authorizedDesk(ctx, call.ProjectID())
	if err != nil {
		return none, err
	}
	wait, err := waitID(call.WaitID())
	if err != nil {
		return none, err
	}
	cancelled, err := a.Service.CancelForDesk(ctx, project, wait)
	return apigen.CancelDeskWait200(ViewOf(cancelled)), err
}

// --- a project agent's waits ----------------------------------------------------------------

// projectAgent is Java ProjectAgentCaller: qits:agent, a principal,
// context_kind project-agent and a project claim that is a uuid. Without the
// claim (desk.StandingWithoutProject) it is the ACTIVE standing agent whose
// credential it is. Its project is that of its row, so its waits stay the same ones.
// ok is false for anybody else.
func (s *Service) projectAgent(ctx context.Context) (_ holder, ok bool, _ error) {
	subject := principal(ctx)
	if !hasRole(ctx, roleAgent) || javaBlank(subject) || claim(ctx, "context_kind") != desk.KindStanding {
		return holder{}, false, nil
	}
	claimed, h := uuid.Nil, holder{subject: subject}
	if !desk.StandingWithoutProject(ctx) {
		id, err := uuid.Parse(strings.TrimSpace(claim(ctx, "project")))
		if err != nil {
			return holder{}, false, nil
		}
		claimed = id
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if err != nil && !isNoRows(err) {
		return holder{}, false, err
	}
	if err == nil && a.Kind == apigen.AgentKindStanding.String() && deref(a.ProjectSlug) != "" {
		h.project = project{slug: *a.ProjectSlug, id: claimed}
		return h, true, nil
	}
	if claimed == uuid.Nil {
		return holder{}, false, nil
	}
	h.project, err = s.projectByID(ctx, claimed)
	return h, err == nil, err
}

func (s *Service) requireProjectAgent(ctx context.Context) (holder, error) {
	h, ok, err := s.projectAgent(ctx)
	if err == nil && !ok {
		err = forbidden(onlyProjectAgents)
	}
	return h, err
}

func (a API) createProjectAgentWait(ctx context.Context, call apigen.CreateProjectAgentWaitCall) (none apigen.CreateProjectAgentWaitAnswer, _ error) {
	h, err := a.Service.requireProjectAgent(ctx)
	if err != nil {
		return none, err
	}
	b, err := rawBody(call.Body)
	if err != nil {
		return none, err
	}
	// A branch wait is held for the item its branch names (ticket/<id>, epic/<id>), as the
	// membership wait is (qits-3651). This API waits on no work item itself.
	b = onItsOwnAPI(b)
	work := workOf(b)
	if work == "" {
		return none, badRequest("a project agent's wait names its work item: work")
	}
	// The body's own checks first: they cost no call to qits-projects.
	d, err := a.Service.declaration(ctx, b)
	if err != nil {
		return none, err
	}
	item, workID, err := a.Service.workOfProjectAgent(ctx, work)
	if err != nil {
		return none, err
	}
	created, err := a.Service.CreateForProjectAgent(ctx, h.subject, h.project, workID, item.QualifiedID, d)
	return apigen.CreateProjectAgentWait201(projectAgentViewOf(created)), err
}

// projectAgentState is a ?state of open (the default) or all.
func projectAgentState(raw string) (*string, error) {
	if javaBlank(raw) {
		return ptr(apigen.AgentWaitStateOpen.String()), nil
	}
	switch strings.ToLower(javaTrim(raw)) {
	case "open":
		return ptr(apigen.AgentWaitStateOpen.String()), nil
	case "all":
		return nil, nil
	}
	return nil, badRequest("Unknown wait state '" + bounded(raw, maxEcho) + "'; use open or all.")
}

func (a API) listProjectAgentWaits(ctx context.Context, call apigen.ListProjectAgentWaitsCall) (none apigen.ListProjectAgentWaitsAnswer, _ error) {
	h, err := a.Service.requireProjectAgent(ctx)
	if err != nil {
		return none, err
	}
	state, err := projectAgentState(call.State())
	if err != nil {
		return none, err
	}
	item, err := a.Service.itemOf(ctx, h, call.Work())
	if err != nil {
		return none, err
	}
	rows, err := a.Service.ListForProjectAgent(ctx, h.subject, h.project, item, state)
	out := apigen.ProjectAgentWaitList{Waits: make([]ProjectAgentView, 0, len(rows))}
	for _, row := range rows {
		out.Waits = append(out.Waits, projectAgentViewOf(row))
	}
	return apigen.ListProjectAgentWaits200(out), err
}

// itemOf is the work item a project agent's waits are narrowed to, nil for none. An item none of them is
// held for is looked up, to say when it is not there or not one a wait is held for.
func (s *Service) itemOf(ctx context.Context, h holder, work string) (*workids.Ref, error) {
	if javaBlank(work) {
		return nil, nil
	}
	ref := workids.RefOf(javaTrim(work), "")
	if _, ok := uuidOf(javaTrim(work)); ok {
		return s.namedByUUID(ctx, ref)
	}
	if ref.QualifiedID != "" {
		if held, err := s.ListForProjectAgent(ctx, h.subject, h.project, &ref, nil); err != nil || len(held) > 0 {
			return &ref, err
		}
	}
	item, _, err := s.workOfProjectAgent(ctx, work)
	return &workids.Ref{QualifiedID: item.QualifiedID, WorkID: item.ID}, err
}

// namedByUUID is ref with the qualified id beside it, when a wait may be found by that alone.
func (s *Service) namedByUUID(ctx context.Context, ref workids.Ref) (*workids.Ref, error) {
	refs, err := s.workIDs.Refs(ctx, []workids.Ref{ref})
	if err != nil {
		s.log().Warn("the work item of a list of waits could not be read", "work", ref.WorkID, "error", err)
		return nil, &Error{503, "", "Work item " + ref.WorkID + " cannot be read now. Try again."}
	}
	return &refs[0], nil
}

// itemOfAgent is itemOf for an agent's waits.
func (s *Service) itemOfAgent(ctx context.Context, agent uuid.UUID, work string) (*workids.Ref, error) {
	if javaBlank(work) {
		return nil, nil
	}
	ref := workids.RefOf(javaTrim(work), "")
	if _, ok := uuidOf(javaTrim(work)); ok {
		return s.namedByUUID(ctx, ref)
	}
	if ref.QualifiedID != "" {
		if held, err := s.List(ctx, agent, &ref, nil); err != nil || len(held) > 0 {
			return &ref, err
		}
	}
	item, err := s.workOfAgent(ctx, agent, work)
	if err != nil {
		return nil, err
	}
	return &workids.Ref{QualifiedID: item.QualifiedID, WorkID: idOrNone(item.ID)}, nil
}

func (a API) cancelProjectAgentWait(ctx context.Context, call apigen.CancelProjectAgentWaitCall) (none apigen.CancelProjectAgentWaitAnswer, _ error) {
	h, err := a.Service.requireProjectAgent(ctx)
	if err != nil {
		return none, err
	}
	wait, err := waitID(call.WaitID())
	if err != nil {
		return none, err
	}
	_, err = a.Service.CancelForProjectAgent(ctx, h.subject, h.project, wait)
	return apigen.CancelProjectAgentWait204(), err
}
