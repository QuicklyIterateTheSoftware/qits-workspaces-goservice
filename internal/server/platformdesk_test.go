package server_test

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// The delivery desk of the project with the slug qits reaches the agents of
// every project (qits-5058). Nobody else of that project does, no other desk
// does, and neither does it while the projects cannot be read.
func TestThePlatformsDeskServesEveryProject(t *testing.T) {
	f := startIDs(t)
	platform := uuid.NewString()
	deskRoles := []string{api.Agent, api.Desk, api.DeskAdmin}
	token := func(project, kind string, roles ...string) string {
		return f.idp.MintWith(t, map[string]any{"sub": "tok-desk", "project": project, "context_kind": kind}, roles...)
	}
	desk := token(platform, "desk-delivery", deskRoles...)
	const only = "only within its own project"
	stop, draft := ws+"/agents/ledger-2/stop", ws+"/agents/ledger-2/prompt-draft"
	refused := func(bearer string) {
		t.Helper()
		f.want(bearer, "POST", stop, "", 403, only)
		f.want(bearer, "PUT", draft, `{"text":"x"}`, 403, only)
	}

	// A project of that name is not the platform's: the slug says it.
	f.owners.extra = map[string]agents.ProjectDecl{platform: {Slug: "impostor", Name: "qits"}}
	refused(desk)

	f = startIDs(t)
	token = func(project, kind string, roles ...string) string {
		return f.idp.MintWith(t, map[string]any{"sub": "tok-desk", "project": project, "context_kind": kind}, roles...)
	}
	f.owners.extra = map[string]agents.ProjectDecl{platform: {Slug: "qits", Name: "Qits"}}
	refused(token(lt.ProjectID, "desk-delivery", deskRoles...))
	refused(token("*", "desk-delivery", deskRoles...))
	refused(token("", "desk-session", deskRoles...))
	refused(token("", "desk-delivery", api.DeskAdmin))
	refused(token("qits", "desk-delivery", deskRoles...))
	refused(token(platform, "desk-session", api.DeskAdmin))
	agent := token(platform, "workspace", api.Agent)
	if code, body := f.do(agent, "POST", stop, ""); code != 403 {
		t.Errorf("an agent of the platform's project: %d %s", code, body)
	}
	// It reads no sessions of another project's agent either (qits-4739).
	f.want(agent, "GET", ws+"/agents/ledger-2/sessions", "", 403, "only within the caller's own project")

	desk = token(platform, "desk-delivery", deskRoles...)
	f.want(desk, "PUT", draft, `{"text":"x"}`, 200, `"serializedPrompt":"x"`)
	f.want(desk, "GET", ws+"/agents/ledger-2/sessions", "", 200, `"sessions":[]`)
	f.want(desk, "GET", ws+"/agents/ledger-2/waits", "", 200, `"waits":[]`)
	f.want(desk, "POST", stop, "", 200, `"runState":"STOPPED"`)
	// Another project's desk waits stay that project's own.
	if code, body := f.do(desk, "GET", ws+"/desks/"+otherProject+"/waits", ""); code != 403 {
		t.Errorf("another project's desk waits: %d %s", code, body)
	}
	f.want(desk, "GET", ws+"/desks/"+platform+"/waits", "", 200, `"waits":[]`)
}

// The delivery desk whose token has no project claim is the platform's, also
// while the projects cannot be read (qits-5426).
func TestTheDeliveryDeskWithoutAProjectServesEveryProject(t *testing.T) {
	f := startIDs(t)
	deskRoles := []string{api.Agent, api.Desk, api.DeskAdmin}
	token := func(claims map[string]any, roles ...string) string {
		claims["sub"] = "tok-desk"
		return f.idp.MintWith(t, claims, roles...)
	}
	const only = "only within its own project"
	theirs := ws + "/agents/" + f.theirs.ID.String()
	for name, bearer := range map[string]string{
		"another project's": token(map[string]any{"context_kind": "desk-delivery", "project": lt.ProjectID}, deskRoles...),
		"every project's":   token(map[string]any{"context_kind": "desk-delivery", "project": "*"}, deskRoles...),
		"an empty list's":   token(map[string]any{"context_kind": "desk-delivery", "project": []string{}}, deskRoles...),
		"another kind":      token(map[string]any{"context_kind": "desk-session"}, deskRoles...),
		"no kind":           token(map[string]any{}, deskRoles...),
		"desk-admin alone":  token(map[string]any{"context_kind": "desk-delivery"}, api.Agent, api.DeskAdmin),
	} {
		if code, body := f.do(bearer, "POST", theirs+"/stop", ""); code != 403 || !strings.Contains(body, only) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	desk := token(map[string]any{"context_kind": "desk-delivery"}, deskRoles...)
	f.owners.down = true
	f.want(desk, "PUT", theirs+"/prompt-draft", `{"text":"x"}`, 200, `"serializedPrompt":"x"`)
	f.want(desk, "GET", theirs+"/sessions", "", 200, `"sessions":[]`)
	f.want(desk, "GET", theirs+"/waits", "", 200, `"waits":[]`)
	f.want(desk, "POST", theirs+"/stop", "", 200, `"runState":"STOPPED"`)
	// Its own waits are stored by the project, which this token does not name.
	f.want(desk, "GET", ws+"/desks/"+otherProject+"/waits", "", 403, "only its own project's waits")
	f.want(desk, "GET", ws+"/waits", "", 400, "No holder")
}

// A caller whose project cannot be looked up reaches nothing that is compared by the slug; its own desk,
// named by the UUID as in its token, stays open to it (qits-4964).
func TestADeskWhoseProjectCannotBeLookedUpIsRefused(t *testing.T) {
	f := startIDs(t)
	platform := uuid.NewString()
	f.owners.extra = map[string]agents.ProjectDecl{platform: {Slug: "qits", Name: "Qits"}}
	desk := func(project string, roles ...string) string {
		return f.idp.MintWith(t, map[string]any{"sub": "tok-desk", "project": project, "context_kind": "desk-delivery"}, append(roles, api.Agent, api.Desk)...)
	}
	stop := ws + "/agents/" + f.theirs.ID.String() + "/stop"
	const only = "only within its own project"
	f.owners.down = true
	for _, project := range []string{platform, otherProject, lt.ProjectID} {
		f.want(desk(project), "POST", stop, "", 403, only)
	}
	f.want(desk(otherProject, api.DeskAdmin), "GET", ws+"/desks/"+otherProject+"/waits", "", 200, `"waits":[]`)
	f.owners.down = false
	// Only the UUID as qits-projects writes it names a project in a token.
	for _, project := range []string{lt.ProjectID, uuid.NewString(), "ledger", "Twice", strings.ToUpper(otherProject), "*"} {
		f.want(desk(project), "POST", stop, "", 403, only)
	}
	f.want(desk(otherProject), "POST", stop, "", 200, `"runState":"STOPPED"`)
}
