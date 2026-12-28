package waits_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// Ported case by case from the Java service's AgentWaitAccessTest, DeskWaitAccessTest and
// ProjectAgentWaitAccessTest.

func aWait() map[string]any {
	return map[string]any{
		"label": "release-request 42",
		"selection": map[string]any{"event": "ReleaseRequestStateChanged", "when": []any{[]any{
			map[string]any{"path": "releaseRequestQualifiedId", "op": "exact", "value": "42"},
			map[string]any{"path": "state", "op": "exact", "value": "FINALIZED"}}}},
		"timeout": "PT2H",
	}
}

func sel(event string, path, op, value string) map[string]any {
	return map[string]any{"event": event, "when": []any{[]any{map[string]any{"path": path, "op": op, "value": value}}}}
}

func want(t *testing.T, a answer, status int) {
	t.Helper()
	if a.status != status {
		t.Fatalf("%d, want %d: %s", a.status, status, a.body)
	}
}

// --- AgentWaitAccessTest -------------------------------------------------------------------

type agentAccess struct {
	*apiServer
	id      uuid.UUID
	subject string
}

func agentFixture(t *testing.T) agentAccess {
	s := startAPI(t)
	id := uuid.New()
	subject := "tok-workspace-agent-" + id.String()
	s.agent(t, id, "wait-access-wrapper", subject)
	return agentAccess{s, id, subject}
}

func (a agentAccess) waits() string { return "/workspaces/api/agents/" + a.id.String() + "/waits" }

func (a agentAccess) as(t *testing.T, user string, roles ...string) string {
	return a.bearer(t, user, nil, roles...)
}

func TestAgentWaitsRefuseAnonymous(t *testing.T) {
	a := agentFixture(t)
	want(t, a.do(t, http.MethodPost, a.waits(), "", aWait()), 401)
}

func TestTheAgentItselfMayDeclareListAndCancelItsWaits(t *testing.T) {
	a := agentFixture(t)
	me := a.as(t, a.subject, "qits:agent")
	created := a.do(t, http.MethodPost, a.waits(), me, aWait())
	want(t, created, 201)
	body := created.json(t)
	if body["agentId"] != a.id.String() || body["state"] != "OPEN" || body["label"] != "release-request 42" {
		t.Fatalf("%s", created.body)
	}
	sel := body["selection"].(map[string]any)
	if sel["event"] != "ReleaseRequestStateChanged" ||
		sel["when"].([]any)[0].([]any)[1].(map[string]any)["value"] != "FINALIZED" {
		t.Fatalf("%s", created.body)
	}
	list := a.do(t, http.MethodGet, a.waits()+"?state=OPEN", me, nil)
	want(t, list, 200)
	if len(list.waits(t)) != 1 {
		t.Fatalf("%s", list.body)
	}
	// The agent read's waitingOn is the agent API's (qits-3344); its source is
	// pinned by the service tests.
	cancelled := a.do(t, http.MethodDelete, a.waits()+"/"+body["id"].(string), me, nil)
	want(t, cancelled, 200)
	if cancelled.json(t)["state"] != "CANCELLED" {
		t.Fatalf("%s", cancelled.body)
	}
}

func TestAnotherAgentsCredentialIsRefusedEveryVerb(t *testing.T) {
	a := agentFixture(t)
	created := a.do(t, http.MethodPost, a.waits(), a.as(t, "qits-projects", "qits:system"), aWait())
	want(t, created, 201)
	id := created.json(t)["id"].(string)
	other := a.as(t, "tok-workspace-agent-other", "qits:agent")
	for _, r := range []answer{
		a.do(t, http.MethodPost, a.waits(), other, aWait()),
		a.do(t, http.MethodGet, a.waits(), other, nil),
		a.do(t, http.MethodDelete, a.waits()+"/"+id, other, nil),
	} {
		want(t, r, 403)
		if r.message(t) != "An agent may declare, list and cancel only its own waits; this credential is not agent "+
			a.id.String()+"'s." {
			t.Errorf("%s", r.body)
		}
	}
}

func TestTheDeskAdminRoleIsAdmittedButBoundLikeAnAgent(t *testing.T) {
	a := agentFixture(t)
	created := a.do(t, http.MethodPost, a.waits(), a.as(t, "qits-projects", "qits:system"), aWait())
	want(t, created, 201)
	id := created.json(t)["id"].(string)
	desk := a.as(t, "desk-session-p", "qits:desk-admin", "qits:agent")
	want(t, a.do(t, http.MethodPost, a.waits(), desk, aWait()), 403)
	want(t, a.do(t, http.MethodGet, a.waits(), desk, nil), 403)
	want(t, a.do(t, http.MethodDelete, a.waits()+"/"+id, desk, nil), 403)
	// Bound by its project claim, never by its subject: even the agent's own subject holding
	// qits:desk-admin is a bound desk, and with no project claim it fails closed.
	own := a.do(t, http.MethodGet, a.waits(), a.as(t, a.subject, "qits:desk-admin"), nil)
	want(t, own, 403)
	if own.message(t) != "The delivery desk may act only within its own project." {
		t.Errorf("%s", own.body)
	}
}

// A bound desk-admin acts on an agent of its own project; "*" names every project.
func TestABoundDeskAdminActsOnAnAgentOfItsProject(t *testing.T) {
	s := startAPI(t)
	id := uuid.New()
	s.agent(t, id, lifecycletest.RepoID, "tok-workspace-agent-x")
	path := "/workspaces/api/agents/" + id.String() + "/waits"
	for _, project := range []string{lifecycletest.ProjectID, "*"} {
		desk := s.bearer(t, "desk-session-p", map[string]any{"project": project}, "qits:desk-admin", "qits:agent")
		want(t, s.do(t, http.MethodGet, path, desk, nil), 200)
	}
	other := s.bearer(t, "desk-session-p", map[string]any{"project": uuid.NewString()}, "qits:desk-admin")
	want(t, s.do(t, http.MethodGet, path, other, nil), 403)
	desk := s.bearer(t, "desk-session-p", map[string]any{"project": lifecycletest.ProjectID}, "qits:desk-admin")
	// Refused while the project cannot be told, and only then.
	s.repos.Down = true
	want(t, s.do(t, http.MethodGet, path, desk, nil), 403)
	s.repos.Down = false
	want(t, s.do(t, http.MethodGet, path, desk, nil), 200)
	// An unknown agent is left to the call, which answers 404.
	want(t, s.do(t, http.MethodGet, "/workspaces/api/agents/"+uuid.NewString()+"/waits", desk, nil), 404)
}

// The delivery desk without a project claim acts on an agent of any project
// (qits-5426). Its own waits are the platform's project's (qits-5427).
func TestTheDeskWithoutAProjectActsOnAnyAgent(t *testing.T) {
	s := startAPI(t)
	id := uuid.New()
	s.agent(t, id, lifecycletest.RepoID, "tok-workspace-agent-x")
	path := "/workspaces/api/agents/" + id.String() + "/waits"
	delivery := map[string]any{"context_kind": "desk-delivery"}
	full := []string{"qits:agent", "qits:desk", "qits:desk-admin"}
	desk := s.bearer(t, "desk-delivery-x", delivery, full...)
	created := s.do(t, http.MethodPost, path, desk, aWait())
	want(t, created, 201)
	want(t, s.do(t, http.MethodGet, path, desk, nil), 200)
	want(t, s.do(t, http.MethodGet, anyWaits+"?agent="+id.String(), desk, nil), 200)
	want(t, s.do(t, http.MethodDelete, path+"/"+created.json(t)["id"].(string), desk, nil), 200)
	for name, bearer := range map[string]string{
		"another project's": s.bearer(t, "d", map[string]any{"context_kind": "desk-delivery", "project": uuid.NewString()}, full...),
		"an empty list's":   s.bearer(t, "d", map[string]any{"context_kind": "desk-delivery", "project": []string{}}, full...),
		"another kind":      s.bearer(t, "d", map[string]any{"context_kind": "desk-session"}, full...),
		"no kind":           s.bearer(t, "d", nil, full...),
		"desk-admin alone":  s.bearer(t, "d", delivery, "qits:agent", "qits:desk-admin"),
	} {
		if r := s.do(t, http.MethodGet, path, bearer, nil); r.status != 403 {
			t.Errorf("%s: %d %s", name, r.status, r.body)
		}
	}
	// "*" names every project here, as before.
	want(t, s.do(t, http.MethodGet, path, s.bearer(t, "d", map[string]any{"context_kind": "desk-delivery", "project": "*"}, full...), nil), 200)

	project := uuid.NewString()
	want(t, s.do(t, http.MethodPost, deskWaits(project), desk, deskWait()), 403)
	want(t, s.do(t, http.MethodPost, anyWaits, desk, deskWait()), 201)
	want(t, s.do(t, http.MethodGet, anyWaits+"?desk="+project, desk, nil), 403)
}

func TestAPersonAndThePlatformActOnAnyAgent(t *testing.T) {
	a := agentFixture(t)
	want(t, a.do(t, http.MethodPost, a.waits(), a.as(t, "alice", "qits:admin"), aWait()), 201)
	list := a.do(t, http.MethodGet, a.waits(), a.as(t, "qits-projects", "qits:system"), nil)
	want(t, list, 200)
	if len(list.waits(t)) != 1 {
		t.Fatalf("%s", list.body)
	}
}

// An admin agent acts on any agent and on any desk, as a person does (qits-5558). A desk's wait names it as who
// declared it.
func TestAnAdminAgentActsOnAnyAgentAndDesk(t *testing.T) {
	a := agentFixture(t)
	admin := a.bearer(t, "tok-workspace-admin-other", map[string]any{"project": uuid.NewString(), "context_kind": "workspace-admin",
		"agent": uuid.NewString()}, "qits:agent", "qits:admin-agent")
	desk := deskWaits(uuid.NewString())
	for path, body := range map[string]map[string]any{a.waits(): aWait(), desk: deskWait()} {
		created := a.do(t, http.MethodPost, path, admin, body)
		want(t, created, 201)
		id := created.json(t)["id"].(string)
		if w, err := a.q.GetWait(t.Context(), uuid.MustParse(id)); err != nil ||
			path == desk && (w.WaiterSubject == nil || *w.WaiterSubject != "tok-workspace-admin-other") {
			t.Fatalf("%s: %+v %v", path, w, err)
		}
		if list := a.do(t, http.MethodGet, path, admin, nil); len(list.waits(t)) != 1 {
			t.Fatalf("%s: %s", path, list.body)
		}
		want(t, a.do(t, http.MethodDelete, path+"/"+id, admin, nil), 200)
	}
}

func TestAnUnprivilegedRoleIsRefused(t *testing.T) {
	a := agentFixture(t)
	want(t, a.do(t, http.MethodGet, a.waits(), a.as(t, "bob", "qits:reader"), nil), 403)
}

func TestAnInvalidSelectionOrTimeoutIsA400WithTheReason(t *testing.T) {
	a := agentFixture(t)
	admin := a.as(t, "alice", "qits:admin")
	r := a.do(t, http.MethodPost, a.waits(), admin, map[string]any{"selection": map[string]any{"event": "*"}})
	want(t, r, 400)
	contains(t, r.message(t), "Invalid selection")
	r = a.do(t, http.MethodPost, a.waits(), admin, map[string]any{"selection": sel("ReleaseRequestStepChanged", "stepRunId", "near", "1")})
	want(t, r, 400)
	contains(t, r.message(t), "not an operator")
	r = a.do(t, http.MethodPost, a.waits(), admin, map[string]any{"selection": map[string]any{"event": "ReleaseRequestStateChanged"},
		"timeout": "2 hours"})
	want(t, r, 400)
	contains(t, r.message(t), "ISO-8601")
	if r.message(t) != "'2 hours' is not an ISO-8601 duration such as PT2H or P1D, nor a short one such as 2h or 1h30m." {
		t.Errorf("%s", r.body)
	}
	want(t, a.do(t, http.MethodPost, a.waits(), admin, map[string]any{"label": "x"}), 400)
}

func TestAPathTheEventNeverCarriesIsA400NamingTheClosestField(t *testing.T) {
	a := agentFixture(t)
	admin := a.as(t, "alice", "qits:admin")
	me := a.as(t, a.subject, "qits:agent")
	r := a.do(t, http.MethodPost, a.waits(), admin, map[string]any{"selection": sel("ReleaseRequestStepChanged", "repositoryId", "exact", "x")})
	want(t, r, 400)
	contains(t, r.message(t), "Invalid selection: ReleaseRequestStepChanged carries no field 'repositoryId'")
	contains(t, r.message(t), "Name 'repoName' and 'projectSlug' instead")
	contains(t, r.message(t), "Its fields: attempt, changedAt,")
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"selection": sel("EntityTransitioned", "entities.status", "exact", "DONE")})
	want(t, r, 400)
	contains(t, r.message(t), "write 'entities[].status'")
	if l := a.do(t, http.MethodGet, a.waits(), me, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"selection": sel("SomeoneElsesEvent", "whatever.it[].carries", "exact", "x")})
	want(t, r, 400)
	if r.message(t) != "Invalid selection: 'SomeoneElsesEvent' is not an event the platform publishes. A new event needs an entry in event-fields.json first." {
		t.Errorf("%s", r.body)
	}
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"selection": map[string]any{"event": "ReleaseReqeustChanged"}})
	want(t, r, 400)
	contains(t, r.message(t), "did you mean 'ReleaseRequestChanged'?")
	if l := a.do(t, http.MethodGet, a.waits(), me, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
}

func TestABranchTheDeliveryLedgerNeverFollowsIsA400NamingTheRequestToWaitOn(t *testing.T) {
	a := agentFixture(t)
	r := a.do(t, http.MethodPost, a.waits(), a.as(t, "alice", "qits:admin"),
		map[string]any{"selection": sel("BranchDeliveryChanged", "branch", "exact", "maintenance/automations/dependency-bump/x")})
	want(t, r, 400)
	contains(t, r.message(t), "is never announced for")
	contains(t, r.message(t), "ReleaseRequestStateChanged")
}

func TestAMaintenanceBranchOnAReleaseRequestWaitIsA400(t *testing.T) {
	a := agentFixture(t)
	r := a.do(t, http.MethodPost, a.waits(), a.as(t, "alice", "qits:admin"),
		map[string]any{"selection": sel("ReleaseRequestStateChanged", "branches[]", "prefix", "maintenance/")})
	want(t, r, 400)
	contains(t, r.message(t), "No release request names a 'maintenance/' branch")
}

func TestNoSelectionAndATimeoutIsATimer(t *testing.T) {
	a := agentFixture(t)
	me := a.as(t, a.subject, "qits:agent")
	r := a.do(t, http.MethodPost, a.waits(), me, map[string]any{"label": "look again", "timeout": "PT30M"})
	want(t, r, 201)
	b := r.json(t)
	if b["agentId"] != a.id.String() || b["state"] != "OPEN" || b["label"] != "look again" || b["selection"] != nil ||
		b["subjectKind"] != "TIMER" || b["subjectRef"] != nil || len(b["targetStates"].([]any)) != 0 {
		t.Fatalf("%s", r.body)
	}
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"selection": nil, "timeout": "PT1H"})
	want(t, r, 201)
	if b := r.json(t); b["subjectKind"] != "TIMER" || !strings.HasPrefix(b["label"].(string), "timer until ") {
		t.Fatalf("%s", r.body)
	}
	if l := a.do(t, http.MethodGet, a.waits()+"?state=OPEN", me, nil); len(l.waits(t)) != 2 {
		t.Fatalf("%s", l.body)
	}
}

func TestNoSelectionAndNoTimeoutOrATimerOverADayIsA400(t *testing.T) {
	a := agentFixture(t)
	me := a.as(t, a.subject, "qits:agent")
	r := a.do(t, http.MethodPost, a.waits(), me, map[string]any{"label": "x"})
	want(t, r, 400)
	contains(t, r.message(t), "A wait needs a selection")
	contains(t, r.message(t), "for a timer, a timeout")
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"timeout": "PT25H"})
	want(t, r, 400)
	contains(t, r.message(t), "24 hours")
	if l := a.do(t, http.MethodGet, a.waits(), me, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
}

func TestAnUnknownAgentIsA404(t *testing.T) {
	a := agentFixture(t)
	admin := a.as(t, "alice", "qits:admin")
	r := a.do(t, http.MethodGet, "/workspaces/api/agents/"+uuid.NewString()+"/waits", admin, nil)
	want(t, r, 404)
	contains(t, r.message(t), "Agent not found: ")
	r = a.do(t, http.MethodGet, "/workspaces/api/agents/not-an-agent/waits", admin, nil)
	want(t, r, 404)
	if r.message(t) != "Agent not found: not-an-agent" {
		t.Errorf("%s", r.body)
	}
}

// The door's own answers beside Java's access test: a bad state, a wait not of this agent, a
// body over the cap, an agent no longer ACTIVE, and the cap of eight.
func TestAgentWaitAPIsOwnAnswers(t *testing.T) {
	a := agentFixture(t)
	admin := a.as(t, "alice", "qits:admin")
	r := a.do(t, http.MethodGet, a.waits()+"?state=SOMETIMES", admin, nil)
	want(t, r, 400)
	if r.message(t) != "Unknown wait state 'SOMETIMES'; use OPEN, MATCHED, BROKEN, TIMED_OUT or CANCELLED." {
		t.Errorf("%s", r.body)
	}
	want(t, a.do(t, http.MethodGet, a.waits()+"?state=broken", admin, nil), 200)
	r = a.do(t, http.MethodDelete, a.waits()+"/not-a-wait", admin, nil)
	want(t, r, 404)
	if r.message(t) != "Wait not found: not-a-wait" {
		t.Errorf("%s", r.body)
	}
	missing := uuid.NewString()
	r = a.do(t, http.MethodDelete, a.waits()+"/"+missing, admin, nil)
	want(t, r, 404)
	if r.message(t) != "Wait not found: "+missing {
		t.Errorf("%s", r.body)
	}
	huge := bytes.Repeat([]byte("x"), 2<<20)
	big := a.raw(t, http.MethodPost, a.waits(), admin, append(append([]byte(`{"label":"`), huge...), []byte(`"}`)...), nil)
	want(t, big, 413)
	for i := 0; i < waits.MaxOpen; i++ {
		want(t, a.do(t, http.MethodPost, a.waits(), admin, aWait()), 201)
	}
	r = a.do(t, http.MethodPost, a.waits(), admin, aWait())
	want(t, r, 409)
	if b := r.json(t); b["code"] != "TOO_MANY_WAITS" ||
		b["message"] != "Agent "+a.id.String()+" already has 8 open waits; cancel one first." {
		t.Errorf("%s", r.body)
	}
	a.exec(t, "update agent_worktree set state = 'OBSOLETE' where id = $1", a.id)
	r = a.do(t, http.MethodPost, a.waits(), admin, aWait())
	want(t, r, 409)
	if b := r.json(t); b["code"] != "AGENT_NOT_ACTIVE" ||
		b["message"] != "Agent "+a.id.String()+" is OBSOLETE; only an ACTIVE agent waits." {
		t.Errorf("%s", r.body)
	}
}

// --- DeskWaitAccessTest --------------------------------------------------------------------

func deskWaits(project string) string { return "/workspaces/api/desks/" + project + "/waits" }

func deskWait() map[string]any {
	return map[string]any{
		"label": "release-request 42",
		"selection": map[string]any{"event": "ReleaseRequestStateChanged", "when": []any{[]any{
			map[string]any{"path": "releaseRequestQualifiedId", "op": "exact", "value": "42"}}}},
		"timeout": "PT2H",
	}
}

func asDesk(t *testing.T, s *apiServer, project string) string {
	return s.bearer(t, "desk-session-"+project, map[string]any{"project": project, "context_kind": "desk-session"},
		"qits:agent", "qits:desk-admin")
}

func asSystem(t *testing.T, s *apiServer) string {
	return s.bearer(t, "qits-projects", nil, "qits:system")
}

func TestTheDeskDeclaresListsAndCancelsItsOwnProjectsWaits(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	desk := asDesk(t, s, project)
	r := s.do(t, http.MethodPost, deskWaits(project), desk, deskWait())
	want(t, r, 201)
	b := r.json(t)
	if b["state"] != "OPEN" || b["agentId"] != nil || b["label"] != "release-request 42" ||
		b["selection"].(map[string]any)["event"] != "ReleaseRequestStateChanged" {
		t.Fatalf("%s", r.body)
	}
	if l := s.do(t, http.MethodGet, deskWaits(project)+"?state=OPEN", desk, nil); len(l.waits(t)) != 1 {
		t.Fatalf("%s", l.body)
	}
	c := s.do(t, http.MethodDelete, deskWaits(project)+"/"+b["id"].(string), desk, nil)
	want(t, c, 200)
	if c.json(t)["state"] != "CANCELLED" {
		t.Fatalf("%s", c.body)
	}
	if l := s.do(t, http.MethodGet, deskWaits(project)+"?state=OPEN", desk, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
}

func TestAnotherProjectsDeskIsRefusedEveryVerb(t *testing.T) {
	s := startAPI(t)
	project, other := uuid.NewString(), uuid.NewString()
	r := s.do(t, http.MethodPost, deskWaits(project), asSystem(t, s), deskWait())
	want(t, r, 201)
	id := r.json(t)["id"].(string)
	desk := asDesk(t, s, other)
	for _, r := range []answer{
		s.do(t, http.MethodPost, deskWaits(project), desk, deskWait()),
		s.do(t, http.MethodGet, deskWaits(project), desk, nil),
		s.do(t, http.MethodDelete, deskWaits(project)+"/"+id, desk, nil),
	} {
		want(t, r, 403)
		if r.message(t) != "A desk may declare, list and cancel only its own project's waits; this credential's project is not "+project+"." {
			t.Errorf("%s", r.body)
		}
	}
	// A wait of another desk, asked for through the caller's own API, is not found there.
	want(t, s.do(t, http.MethodDelete, deskWaits(other)+"/"+id, desk, nil), 404)
}

func TestADeskAdminTokenWithNoProjectClaimIsRefused(t *testing.T) {
	s := startAPI(t)
	want(t, s.do(t, http.MethodGet, deskWaits(uuid.NewString()), s.bearer(t, "desk-unbound", nil, "qits:desk-admin"), nil), 403)
}

// MachineIdentity.claimMatches: a project claim of "*" names every project.
func TestADeskAdminWithTheAnyProjectClaimActsOnEveryDesk(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	want(t, s.do(t, http.MethodGet, deskWaits(project), asDesk(t, s, "*"), nil), 200)
}

func TestNeitherAWorkspaceAgentNorThePlainDeskIsAdmitted(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	want(t, s.do(t, http.MethodPost, deskWaits(project), s.bearer(t, "tok-workspace-agent-x",
		map[string]any{"project": project, "context_kind": "workspace", "agent": uuid.NewString()}, "qits:agent"), deskWait()), 403)
	want(t, s.do(t, http.MethodPost, deskWaits(project), s.bearer(t, "desk-delivery-x",
		map[string]any{"project": project, "context_kind": "desk-delivery"}, "qits:agent", "qits:desk"), deskWait()), 403)
	want(t, s.do(t, http.MethodGet, deskWaits(project), s.bearer(t, "desk-session-x",
		map[string]any{"project": project, "context_kind": "desk-session"}, "qits:agent"), nil), 403)
}

func TestThePlatformActsOnAnyProjectsDesk(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	want(t, s.do(t, http.MethodPost, deskWaits(project), asSystem(t, s), deskWait()), 201)
	l := s.do(t, http.MethodGet, deskWaits(project), s.bearer(t, "alice", nil, "qits:admin"), nil)
	want(t, l, 200)
	if len(l.waits(t)) != 1 {
		t.Fatalf("%s", l.body)
	}
}

func TestADeskHoldsAtMostEightOpenWaits(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	desk := asDesk(t, s, project)
	for i := 0; i < 8; i++ {
		want(t, s.do(t, http.MethodPost, deskWaits(project), desk, deskWait()), 201)
	}
	r := s.do(t, http.MethodPost, deskWaits(project), desk, deskWait())
	want(t, r, 409)
	if b := r.json(t); b["code"] != "TOO_MANY_WAITS" ||
		b["message"] != "The desk of project "+project+" already has 8 open waits; cancel one first." {
		t.Errorf("%s", r.body)
	}
}

func TestAnInvalidSelectionTimeoutOrProjectIsA400(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	desk := asDesk(t, s, project)
	build := map[string]any{"event": "ReleaseRequestStateChanged"}
	want(t, s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"selection": build, "timeout": "P31D"}), 400)
	r := s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"selection": build, "timeout": "PT25H"})
	want(t, r, 400)
	contains(t, r.message(t), "24 hours")
	want(t, s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"selection": build, "timeout": "two hours"}), 400)
	r = s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"selection": map[string]any{"event": "ReleaseReqeustChanged"}})
	want(t, r, 400)
	contains(t, r.message(t), "did you mean 'ReleaseRequestChanged'?")
	want(t, s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"label": "x"}), 400)
	want(t, s.do(t, http.MethodGet, deskWaits(project)+"?state=SOMETIMES", desk, nil), 400)
	want(t, s.do(t, http.MethodGet, deskWaits(project)+"?state=BROKEN", desk, nil), 200)
	r = s.do(t, http.MethodGet, deskWaits("not-a-project"), asSystem(t, s), nil)
	want(t, r, 400)
	if r.message(t) != "'not-a-project' is not a project id." {
		t.Errorf("%s", r.body)
	}
}

func TestNoSelectionAndATimeoutIsADeskTimer(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	desk := asDesk(t, s, project)
	r := s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"timeout": "PT45M"})
	want(t, r, 201)
	if b := r.json(t); b["agentId"] != nil || b["selection"] != nil || b["subjectKind"] != "TIMER" ||
		!strings.Contains(b["label"].(string), "timer until ") {
		t.Fatalf("%s", r.body)
	}
	r = s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"label": "x"})
	want(t, r, 400)
	contains(t, r.message(t), "for a timer, a timeout")
	r = s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"timeout": "PT25H"})
	want(t, r, 400)
	contains(t, r.message(t), "24 hours")
}

func TestADeskPathTheEventNeverCarriesIsA400NamingTheClosestField(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	desk := asDesk(t, s, project)
	r := s.do(t, http.MethodPost, deskWaits(project), desk, map[string]any{"selection": sel("ReleaseRequestStepChanged", "repositoryId", "exact", "x")})
	want(t, r, 400)
	contains(t, r.message(t), "Invalid selection: ReleaseRequestStepChanged carries no field 'repositoryId'")
	contains(t, r.message(t), "Name 'repoName' and 'projectSlug' instead")
	if l := s.do(t, http.MethodGet, deskWaits(project), desk, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
}

func TestADeskBranchTheDeliveryLedgerNeverFollowsIsA400(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	r := s.do(t, http.MethodPost, deskWaits(project), asDesk(t, s, project),
		map[string]any{"selection": sel("BranchDeliveryChanged", "branch", "exact", "main")})
	want(t, r, 400)
	contains(t, r.message(t), "is never announced for")
	contains(t, r.message(t), "ReleaseRequestStateChanged")
}

// --- ProjectAgentWaitAccessTest ------------------------------------------------------------

const (
	projectAgentWaits = "/workspaces/api/project-agent/waits"
	developer         = "tok-project-agent-qits-developer"
)

func item(s *apiServer, project, archetype string) waits.WorkItem {
	i := waits.WorkItem{ID: uuid.NewString(), QualifiedID: "pa-" + uuid.NewString()[:8], Archetype: archetype, ProjectID: project, ProjectSlug: "other"}
	if project == lifecycletest.ProjectID || project == lifecycletest.PlatformProjectID {
		i.ProjectSlug = lifecycletest.SlugOf(project)
	}
	s.items.add(i)
	return i
}

func paWait(work string) map[string]any {
	w := deskWait()
	w["work"] = work
	return w
}

func asProjectAgent(t *testing.T, s *apiServer, subject, project string) string {
	return s.bearer(t, subject, map[string]any{"project": project, "context_kind": "project-agent"}, "qits:agent")
}

func TestAProjectAgentDeclaresListsAndCancelsItsOwnWaitsForAWorkItem(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket := item(s, project, "TICKET")
	me := asProjectAgent(t, s, developer, project)
	r := s.do(t, http.MethodPost, projectAgentWaits, me, paWait(ticket.QualifiedID))
	want(t, r, 201)
	b := r.json(t)
	if b["state"] != "OPEN" || b["agentId"] != nil || b["label"] != "release-request 42" ||
		b["selection"].(map[string]any)["event"] != "ReleaseRequestStateChanged" || b["work"] != ticket.QualifiedID ||
		b["subjectRef"] == nil {
		t.Fatalf("%s", r.body)
	}
	// The item and the subject go by their readable ids alone (qits-4886).
	for _, gone := range []string{"workId", "subjectId"} {
		if _, has := b[gone]; has {
			t.Fatalf("the answer has %s: %s", gone, r.body)
		}
	}
	id := b["id"].(string)
	// Named by its uuid too, on an epic.
	epic := item(s, project, "EPIC")
	r = s.do(t, http.MethodPost, projectAgentWaits, me, paWait(epic.ID))
	want(t, r, 201)
	if r.json(t)["work"] != epic.QualifiedID {
		t.Fatalf("%s", r.body)
	}
	if l := s.do(t, http.MethodGet, projectAgentWaits, me, nil); len(l.waits(t)) != 2 {
		t.Fatalf("%s", l.body)
	}
	l := s.do(t, http.MethodGet, projectAgentWaits+"?work="+ticket.QualifiedID, me, nil)
	if w := l.waits(t); len(w) != 1 || w[0].(map[string]any)["id"] != id {
		t.Fatalf("%s", l.body)
	}
	if l := s.do(t, http.MethodGet, projectAgentWaits+"?work="+ticket.ID, me, nil); len(l.waits(t)) != 1 {
		t.Fatalf("%s", l.body)
	}
	// Another project agent's subject sees none of them, nor may it cancel one.
	reviewer := asProjectAgent(t, s, "tok-project-agent-qits-reviewer", project)
	if l := s.do(t, http.MethodGet, projectAgentWaits, reviewer, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
	want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+id, reviewer, nil), 404)
	want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+id, me, nil), 204)
	want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+id, me, nil), 204)
	if l := s.do(t, http.MethodGet, projectAgentWaits+"?work="+ticket.QualifiedID, me, nil); len(l.waits(t)) != 0 {
		t.Fatalf("%s", l.body)
	}
	l = s.do(t, http.MethodGet, projectAgentWaits+"?work="+ticket.QualifiedID+"&state=all", me, nil)
	if w := l.waits(t); len(w) != 1 || w[0].(map[string]any)["state"] != "CANCELLED" {
		t.Fatalf("%s", l.body)
	}
	r = s.do(t, http.MethodGet, projectAgentWaits+"?state=sometimes", me, nil)
	want(t, r, 400)
	if r.message(t) != "Unknown wait state 'sometimes'; use open or all." {
		t.Errorf("%s", r.body)
	}
	want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/not-a-wait", me, nil), 404)
}

func TestAWaitWithoutItsWorkItemIsA400(t *testing.T) {
	s := startAPI(t)
	me := asProjectAgent(t, s, developer, uuid.NewString())
	for _, body := range []map[string]any{
		{"label": "x", "timeout": "PT1H"},
		{"label": "x", "timeout": "PT1H", "work": " "},
	} {
		r := s.do(t, http.MethodPost, projectAgentWaits, me, body)
		want(t, r, 400)
		if r.message(t) != "a project agent's wait names its work item: work" {
			t.Errorf("%s", r.body)
		}
	}
}

func TestAnotherProjectsItemIsTakenOneThatIsNoEpicOrTicketIsA400AndAnUnknownOneA404(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	me := asProjectAgent(t, s, developer, project)
	foreign := item(s, uuid.NewString(), "TICKET")
	r := s.do(t, http.MethodPost, projectAgentWaits, me, paWait(foreign.QualifiedID))
	want(t, r, 201)
	// It stays the agent's own wait, in the project of its token.
	if l := s.do(t, http.MethodGet, projectAgentWaits+"?work="+foreign.QualifiedID, me, nil).waits(t); len(l) != 1 {
		t.Errorf("listed %v", l)
	}
	want(t, s.do(t, http.MethodDelete, projectAgentWaits+"/"+r.json(t)["id"].(string), me, nil), 204)
	task := item(s, project, "TASK")
	r = s.do(t, http.MethodPost, projectAgentWaits, me, paWait(task.QualifiedID))
	want(t, r, 400)
	if r.message(t) != "Work item "+task.QualifiedID+" is a TASK; a project agent's wait is held for an EPIC or a TICKET." {
		t.Errorf("%s", r.body)
	}
	r = s.do(t, http.MethodPost, projectAgentWaits, me, paWait("qits-nowhere-1"))
	want(t, r, 404)
	if r.message(t) != "Work item not found: qits-nowhere-1" {
		t.Errorf("%s", r.body)
	}
}

func TestNeitherAWorkspaceAgentNorADeskNorThePlatformIsAdmitted(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket := item(s, project, "TICKET")
	expected := "only a project's long-running agent holds these waits"
	r := s.do(t, http.MethodPost, projectAgentWaits, s.bearer(t, "tok-workspace-agent-x",
		map[string]any{"project": project, "context_kind": "workspace", "agent": uuid.NewString()}, "qits:agent"), paWait(ticket.QualifiedID))
	want(t, r, 403)
	if r.message(t) != expected {
		t.Errorf("%s", r.body)
	}
	r = s.do(t, http.MethodPost, projectAgentWaits, s.bearer(t, "desk-session-x",
		map[string]any{"project": project, "context_kind": "desk-session"}, "qits:agent", "qits:desk-admin"), paWait(ticket.QualifiedID))
	want(t, r, 403)
	if r.message(t) != expected {
		t.Errorf("%s", r.body)
	}
	want(t, s.do(t, http.MethodGet, projectAgentWaits, s.bearer(t, "desk-delivery-x",
		map[string]any{"project": project, "context_kind": "desk-delivery"}, "qits:agent", "qits:desk"), nil), 403)
	// A project agent's kind with no project, or a project that is no uuid.
	want(t, s.do(t, http.MethodGet, projectAgentWaits, s.bearer(t, developer,
		map[string]any{"context_kind": "project-agent"}, "qits:agent"), nil), 403)
	want(t, s.do(t, http.MethodGet, projectAgentWaits, s.bearer(t, developer,
		map[string]any{"context_kind": "project-agent", "project": "*"}, "qits:agent"), nil), 403)
	// The platform holds no such waits either: the role is not even admitted.
	want(t, s.do(t, http.MethodGet, projectAgentWaits, asSystem(t, s), nil), 403)
	want(t, s.do(t, http.MethodGet, projectAgentWaits, s.bearer(t, "alice", nil, "qits:admin"), nil), 403)
}

func TestANinthOpenWaitOnOneItemIsRefusedWhileAnotherItemStillTakesOne(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket := item(s, project, "TICKET")
	me := asProjectAgent(t, s, developer, project)
	for i := 0; i < 8; i++ {
		want(t, s.do(t, http.MethodPost, projectAgentWaits, me, paWait(ticket.QualifiedID)), 201)
	}
	r := s.do(t, http.MethodPost, projectAgentWaits, me, paWait(ticket.QualifiedID))
	want(t, r, 409)
	if b := r.json(t); b["code"] != "TOO_MANY_WAITS" ||
		b["message"] != developer+" already has 8 open waits on "+ticket.QualifiedID+"; cancel one first." {
		t.Errorf("%s", r.body)
	}
	other := item(s, project, "TICKET")
	want(t, s.do(t, http.MethodPost, projectAgentWaits, me, paWait(other.QualifiedID)), 201)
}

func TestTheAgentAPIsRulesHoldForAProjectAgent(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket := item(s, project, "TICKET")
	me := asProjectAgent(t, s, developer, project)
	r := s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"selection": map[string]any{"event": "ReleaseRequestStateChanged"},
		"timeout": "PT25H", "work": ticket.ID})
	want(t, r, 400)
	contains(t, r.message(t), "24 hours")
	r = s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"selection": map[string]any{"event": "ReleaseReqeustChanged"},
		"work": ticket.ID})
	want(t, r, 400)
	contains(t, r.message(t), "did you mean 'ReleaseRequestChanged'?")
	r = s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"label": "x", "work": ticket.ID})
	want(t, r, 400)
	contains(t, r.message(t), "for a timer, a timeout")
	r = s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"timeout": "PT45M", "work": ticket.ID})
	want(t, r, 201)
	if b := r.json(t); b["subjectKind"] != "TIMER" || b["selection"] != nil || !strings.Contains(b["label"].(string), "timer until ") {
		t.Fatalf("%s", r.body)
	}
}
