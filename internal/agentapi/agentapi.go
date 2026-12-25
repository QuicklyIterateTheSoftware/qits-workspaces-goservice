// Package agentapi is the HTTP side of the agent machinery (qits-3344): the
// Java AgentController, AgentDispatchController and the agent list of
// WorkspaceController. The role checks are the route table's
// (internal/api); this package adds the desk binding, an agent's binding to
// itself, and the refusals.
package agentapi

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// API is the operations of the agent machinery.
type API struct{ Service *agents.Service }

// agentID reads the {id} path parameter: a UUID, else 404 as Java answers.
func agentID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, calls.Refuse(http.StatusNotFound, "Agent not found: "+calls.Cut(raw, 64))
	}
	return id, nil
}

// boundAgent is agentID for an operation that acts on the agent: a bound desk
// acts only on its own project's. An unknown agent is left to the operation's
// 404.
func (a API) boundAgent(ctx context.Context, raw string) (uuid.UUID, error) {
	id, err := agentID(raw)
	if err != nil || !desk.Bound(ctx) {
		return id, err
	}
	project, found, err := a.Service.ProjectOfAgent(ctx, id)
	if err != nil || !found {
		return id, err
	}
	return id, requireProject(ctx, project, ownProject)
}

// --- the bindings (Java DeskBinding and the agent's own) ---------------------------------------

const (
	roleAdminAg = "qits:admin-agent"
	ownProject  = desk.OwnProject
	// deskPromptsOwnProject is the dispatch API's refusal of another project's item.
	deskPromptsOwnProject = "The delivery desk may prompt only the agents of its own project."
	noAdminAgent          = "The delivery desk may not create an admin agent: it would hold a workspace-admin " +
		"credential, pushes included."
	// adminNotPorted refuses admin: true to everyone else: admin agents are not ported (owner ruling).
	adminNotPorted = "This API creates no admin agent: an admin agent would hold the host's docker socket, " +
		"and this service has none."
	dispatchNoAdmin = "This API never creates an admin agent: an admin agent holds the host's docker socket and " +
		"comes only from a person's API, POST /workspaces/api/agents."
)

// requireProject refuses a bound desk that does not serve project.
func requireProject(ctx context.Context, project, message string) error {
	if !desk.InProject(ctx, project) {
		return calls.Refuse(http.StatusForbidden, message)
	}
	return nil
}

// requireRepository refuses a repository of another project; one that cannot
// be looked up counts as such, and an unknown one is the API's 404.
func (a API) requireRepository(ctx context.Context, repositoryID string) error {
	if !desk.Bound(ctx) {
		return nil
	}
	project, found, err := a.Service.ProjectOfRepository(ctx, repositoryID)
	if err != nil {
		return calls.Refuse(http.StatusForbidden, ownProject)
	}
	if !found {
		return notFound("Repository not found: ", repositoryID)
	}
	return requireProject(ctx, project, ownProject)
}

// requireWorkItem checks a bound desk against every agent of the work item,
// whatever its state: the set a delivery or a mark acts on. An item with no
// agent is no violation, as nothing is acted on. Java checks only the ACTIVE
// agent, so an OBSOLETE or REMOVED one of another project was reachable.
func (a API) requireWorkItem(ctx context.Context, workID string) error {
	if !desk.Bound(ctx) {
		return nil
	}
	projects, err := a.Service.ProjectsOfWork(ctx, workID)
	if err != nil {
		return err
	}
	for _, p := range projects {
		if err := requireProject(ctx, p, deskPromptsOwnProject); err != nil {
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
func (a API) requireDispatch(ctx context.Context, repositoryID, workID string, also ...*string) error {
	if !desk.Bound(ctx) {
		return nil
	}
	if err := a.requireRepository(ctx, repositoryID); err != nil {
		return err
	}
	if err := a.requireWorkItem(ctx, workID); err != nil {
		return err
	}
	ids := []string{workID}
	for _, v := range also {
		if id := strings.TrimSpace(enum.Or(v)); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		project, found, err := a.Service.ProjectOfWorkItem(ctx, id)
		if err != nil {
			return calls.Refuse(http.StatusForbidden, ownProject)
		}
		if !found {
			return notFound("Work item not found: ", id)
		}
		if err := requireProject(ctx, project, ownProject); err != nil {
			return err
		}
	}
	return nil
}

func notFound(what, id string) error {
	return calls.Refuse(http.StatusNotFound, what+calls.Cut(id, 100))
}

// principal is the caller's name: upn, then preferred_username, then sub.
func principal(ctx context.Context) string {
	c := auth.ClaimsFrom(ctx)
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

// --- the bodies --------------------------------------------------------------------------------

var bodies = calls.Bodies{Invalid: func(err error) string { return "The request body cannot be read: " + calls.Cut(err.Error(), 200) }}

func badRequest(message string) error { return calls.Refuse(http.StatusBadRequest, message) }

func required(name, v string) error {
	if strings.TrimSpace(v) == "" {
		return badRequest(name + " must not be blank")
	}
	return nil
}

// repositoryKey is the repository a body names, as a lookup takes it: its repositoryId, which decides
// because a name can change, else <project>/<name> (qits-4935). A name without its project could be
// another project's, so it is refused.
func repositoryKey(id, projectSlug, name string) (string, error) {
	name = strings.TrimSpace(name)
	if strings.TrimSpace(id) != "" || name == "" {
		return id, required("repositoryId", id)
	}
	if err := required("projectSlug", projectSlug); err != nil {
		return "", err
	}
	return store.Repository{RepositoryProject: strings.ToLower(strings.TrimSpace(projectSlug)), RepositoryName: name}.Key(), nil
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
	if err := required("workId", *v); err != nil {
		return err
	}
	return workItem(v)
}

func harnessOf(v *string) (string, error) {
	if v == nil {
		return "", nil
	}
	if _, err := apigen.ParseAgentHarness(*v); err != nil {
		return "", badRequest("Unknown harness: " + calls.Cut(*v, 40))
	}
	return *v, nil
}

// --- the operations ----------------------------------------------------------------------------

func (a API) listAgents(ctx context.Context, call apigen.ListAgentsCall) (none apigen.ListAgentsAnswer, _ error) {
	var workID, state *string
	var workspaceID *int64
	if call.HasWorkID() {
		v := call.WorkID()
		workID = &v
	}
	if v := calls.QueryText(ctx, "workspaceId"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return none, calls.Refuse(http.StatusNotFound, "Not a workspace id: "+calls.Cut(v, 64))
		}
		workspaceID = &n
	}
	if v := calls.QueryText(ctx, "state"); v != "" {
		upper := strings.ToUpper(v)
		if _, err := apigen.ParseAgentState(upper); err != nil {
			return none, calls.Refuse(http.StatusNotFound, "Not an agent state: "+calls.Cut(v, 64))
		}
		state = &upper
	}
	list, err := a.Service.List(ctx, workID, workspaceID, state, call.ProjectID())
	return apigen.ListAgents200(apigen.Response2{Agents: list}), err
}

func (a API) listWorkspaceAgents(ctx context.Context, call apigen.ListWorkspaceAgentsCall) (none apigen.ListWorkspaceAgentsAnswer, _ error) {
	id, err := call.ID()
	if err != nil {
		return none, calls.NoWorkspace(err)
	}
	list, err := a.Service.ListLiveInWorkspace(ctx, id)
	return apigen.ListWorkspaceAgents200(apigen.Response12{Agents: list}), err
}

func (a API) getMe(ctx context.Context, _ apigen.GetMeCall) (apigen.GetMeAnswer, error) {
	subject := ""
	if c := auth.ClaimsFrom(ctx); c != nil {
		subject = c.Subject
	}
	m, err := a.Service.Me(ctx, subject)
	return apigen.GetMe200(m), err
}

func (a API) getAgent(ctx context.Context, call apigen.GetAgentCall) (none apigen.GetAgentAnswer, _ error) {
	id, err := agentID(call.ID())
	if err != nil {
		return none, err
	}
	v, err := a.Service.Get(ctx, id)
	return apigen.GetAgent200(v), err
}

func (a API) createAgent(ctx context.Context, call apigen.CreateAgentCall) (none apigen.CreateAgentAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	wanted, err := calls.Member[string](bodies, b.Harness, "CreateAgentRequest", "harness")
	if err != nil {
		return none, err
	}
	if b.RepositoryID, err = repositoryKey(b.RepositoryID, b.ProjectSlug, b.RepositoryName); err != nil {
		return none, err
	}
	if err := requiredWorkItem(&b.WorkID); err != nil {
		return none, err
	}
	if enum.Or(b.Admin) {
		if desk.Bound(ctx) {
			return none, calls.Refuse(http.StatusForbidden, noAdminAgent)
		}
		return none, badRequest(adminNotPorted)
	}
	harness, err := harnessOf(wanted)
	if err != nil {
		return none, err
	}
	if err := a.requireDispatch(ctx, b.RepositoryID, b.WorkID); err != nil {
		return none, err
	}
	epic := strings.EqualFold(b.Kind, "EPIC")
	branch := b.WrapperBranch
	if strings.TrimSpace(branch) == "" {
		item := enum.Or(b.EntityID)
		if strings.TrimSpace(item) == "" {
			item = b.WorkID
		}
		if epic {
			branch = "epic/" + item
		} else {
			branch = "ticket/" + item
		}
	}
	req := agents.Request{RepositoryID: b.RepositoryID, WrapperBranch: branch, WorkID: b.WorkID, EntityID: b.EntityID,
		Harness: harness, Instruction: b.Instruction}
	if epic {
		req.EpicID = &b.WorkID
	} else {
		req.TicketID = &b.WorkID
	}
	d, err := a.Service.Dispatch(ctx, req)
	return apigen.CreateAgent200(d), err
}

func (a API) discardAgent(ctx context.Context, call apigen.DiscardAgentCall) (none apigen.DiscardAgentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Service.Discard(ctx, id, enum.Or(b.Force), principal(ctx))
	return apigen.DiscardAgent200(v), err
}

func (a API) promptAgent(ctx context.Context, call apigen.PromptAgentCall) (none apigen.PromptAgentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if err := required("text", b.Text); err != nil {
		return none, err
	}
	if err := a.Service.MayPrompt(ctx, id, auth.ClaimsFrom(ctx)); err != nil {
		return none, err
	}
	by := principal(ctx)
	if by == "" {
		by = "an unnamed caller"
	}
	d, err := a.Service.Deliver(ctx, id, b.Text, enum.Or(b.CompactFirst), by)
	return apigen.PromptAgent200(d), err
}

func (a API) interruptAgent(ctx context.Context, call apigen.InterruptAgentCall) (none apigen.InterruptAgentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	d, err := a.Service.Interrupt(ctx, id, principal(ctx))
	return apigen.InterruptAgent200(d), err
}

func (a API) stopAgent(ctx context.Context, call apigen.StopAgentCall) (none apigen.StopAgentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	v, err := a.Service.Stop(ctx, id, principal(ctx))
	return apigen.StopAgent200(v), err
}

func (a API) restartAgent(ctx context.Context, call apigen.RestartAgentCall) (none apigen.RestartAgentAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	v, err := a.Service.Restart(ctx, id, principal(ctx))
	return apigen.RestartAgent200(v), err
}

// noSystemRenewal refuses a token renewal to the system credential, which the
// role check admits on every route: a renewal is a person's (qits-4742).
const noSystemRenewal = "A token renewal is a person's: the platform's system credential renews no agent's token."

// systemOnly: a caller whose only power here is qits:system, which the role
// check admits on every route. One holding a person's role as well is that person.
func systemOnly(ctx context.Context) bool {
	c := auth.ClaimsFrom(ctx)
	return c == nil || c.HasRole(auth.RoleSystem) &&
		!slices.ContainsFunc([]string{auth.RoleAdmin, roleAdminAg, desk.RoleDeskAdmin, desk.RoleDesk}, c.HasRole)
}

// renewAgentToken renews the agent's qits-idp token (qits-4742); the body,
// optional, is {"force": bool}.
func (a API) renewAgentToken(ctx context.Context, call apigen.RenewAgentTokenCall) (none apigen.RenewAgentTokenAnswer, _ error) {
	id, err := a.boundAgent(ctx, call.ID())
	if err != nil {
		return none, err
	}
	if systemOnly(ctx) {
		return none, calls.Refuse(http.StatusForbidden, noSystemRenewal)
	}
	if err := a.Service.MayRenew(ctx, id, auth.ClaimsFrom(ctx)); err != nil {
		return none, err
	}
	b, err := calls.OptionalBody(bodies, call.Body)
	if err != nil {
		return none, err
	}
	v, err := a.Service.RenewToken(ctx, id, enum.Or(b.Force), principal(ctx))
	return apigen.RenewAgentToken200(v), err
}

func (a API) getAgentActiveProcess(ctx context.Context, call apigen.GetAgentActiveProcessCall) (none apigen.GetAgentActiveProcessAnswer, _ error) {
	id, err := agentID(call.ID())
	if err != nil {
		return none, err
	}
	p, err := a.Service.ActiveProcessOf(ctx, id)
	var out apigen.Response3
	if p != "" {
		out.TechnicalProcessID = &p
	}
	return apigen.GetAgentActiveProcess200(out), err
}

func (a API) dispatchAgent(ctx context.Context, call apigen.DispatchAgentCall) (none apigen.DispatchAgentAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	wanted, err := calls.Member[string](bodies, b.Harness, "DispatchAgentRequest", "harness")
	if err != nil {
		return none, err
	}
	if b.RepositoryID, err = repositoryKey(b.RepositoryID, b.ProjectSlug, b.RepositoryName); err != nil {
		return none, err
	}
	for _, f := range []struct{ name, v string }{{"wrapperBranch", b.WrapperBranch}, {"workId", b.WorkID}} {
		if err := required(f.name, f.v); err != nil {
			return none, err
		}
	}
	for _, v := range []*string{&b.WorkID, b.TicketID, b.EpicID} {
		if v == nil || strings.TrimSpace(*v) == "" {
			continue
		}
		if err := workItem(v); err != nil {
			return none, err
		}
	}
	if enum.Or(b.Admin) {
		return none, badRequest(dispatchNoAdmin)
	}
	harness, err := harnessOf(wanted)
	if err != nil {
		return none, err
	}
	if err := a.requireDispatch(ctx, b.RepositoryID, b.WorkID, b.TicketID, b.EpicID); err != nil {
		return none, err
	}
	req := agents.Request{RepositoryID: b.RepositoryID, WrapperBranch: b.WrapperBranch, WorkID: b.WorkID,
		EntityID: b.EntityID, TicketID: b.TicketID, EpicID: b.EpicID, Harness: harness, Instruction: b.Instruction}
	if b.EntityTitle != nil || b.EntityStatus != nil || b.EntityBlocked != nil {
		req.Facts = &agents.Facts{Title: b.EntityTitle, Status: b.EntityStatus, Blocked: enum.Or(b.EntityBlocked)}
	}
	d, err := a.Service.Dispatch(ctx, req)
	return apigen.DispatchAgent200(d), err
}

func (a API) deliverAgentTurn(ctx context.Context, call apigen.DeliverAgentTurnCall) (none apigen.DeliverAgentTurnAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if err := requiredWorkItem(&b.WorkID); err != nil {
		return none, err
	}
	if err := required("text", b.Text); err != nil {
		return none, err
	}
	if err := a.requireWorkItem(ctx, b.WorkID); err != nil {
		return none, err
	}
	d, err := a.Service.DeliverToWork(ctx, b.WorkID, b.Text, enum.Or(b.CompactFirst))
	return apigen.DeliverAgentTurn200(d), err
}

func (a API) markAgentDispatchBlocked(ctx context.Context, call apigen.MarkAgentDispatchBlockedCall) (none apigen.MarkAgentDispatchBlockedAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	if err := requiredWorkItem(&b.WorkID); err != nil {
		return none, err
	}
	if err := a.requireWorkItem(ctx, b.WorkID); err != nil {
		return none, err
	}
	m, err := a.Service.MarkBlocked(ctx, b.WorkID, enum.Or(b.Blocked), cutPtr(b.BlockSource), cutPtr(b.BlockedBy))
	return apigen.MarkAgentDispatchBlocked200(m), err
}

func (a API) markAgentDispatchEntity(ctx context.Context, call apigen.MarkAgentDispatchEntityCall) (none apigen.MarkAgentDispatchEntityAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	blocked, err := calls.Member[bool](bodies, b.Blocked, "MarkEntityRequest", "blocked")
	if err != nil {
		return none, err
	}
	if err := requiredWorkItem(&b.WorkID); err != nil {
		return none, err
	}
	if blocked == nil {
		return none, badRequest("blocked must not be null")
	}
	if err := a.requireWorkItem(ctx, b.WorkID); err != nil {
		return none, err
	}
	m, err := a.Service.MarkEntity(ctx, b.WorkID, agents.Facts{Title: cutPtr(b.Title), Status: cutPtr(b.Status), Blocked: *blocked},
		cutPtr(b.BlockSource), cutPtr(b.BlockedBy))
	return apigen.MarkAgentDispatchEntity200(m), err
}

// maxRefs bounds the ids a references read takes.
const maxRefs = 500

func (a API) listAgentDispatchReferences(ctx context.Context, call apigen.ListAgentDispatchReferencesCall) (apigen.ListAgentDispatchReferencesAnswer, error) {
	var all []string
	for _, v := range slices.Concat(call.WorkID(), call.TicketID(), call.EpicID()) {
		if strings.TrimSpace(v) != "" && len(all) < maxRefs {
			all = append(all, v)
		}
	}
	list, err := a.Service.Referencing(ctx, all)
	entries := make([]apigen.Entry, len(list))
	for i, v := range list {
		entries[i] = apigen.Entry{Agent: v}
	}
	return apigen.ListAgentDispatchReferences200(apigen.Response4{Entries: entries}), err
}

// cutPtr bounds a stored free text.
func cutPtr(s *string) *string {
	if s == nil {
		return nil
	}
	v := calls.Cut(*s, 500)
	return &v
}
