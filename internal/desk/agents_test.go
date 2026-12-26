package desk_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// Which tokens the rules for a caller without a project take (qits-5427).
func TestWithoutAProject(t *testing.T) {
	const one, two = "00000000-0000-4000-8000-0000000000ab", "00000000-0000-4000-8000-0000000000cd"
	idp := testkit.NewIdp(t)
	agent, full := []string{"qits:agent"}, []string{"qits:agent", "qits:desk", "qits:desk-admin"}
	type claims = map[string]any
	for name, c := range map[string]struct {
		claims                      claims
		roles                       []string
		agent, standing, reads, own bool
	}{
		"a workspace":                   {claims{"context_kind": "workspace"}, agent, true, false, true, false},
		"an admin's of an agent's role": {claims{"context_kind": "workspace-admin"}, agent, true, false, true, false},
		"an admin agent":                {claims{"context_kind": "workspace-admin"}, []string{"qits:agent", "qits:admin-agent"}, false, false, true, false},
		"a standing agent":              {claims{"context_kind": "project-agent"}, agent, true, true, true, false},
		"a named agent":                 {claims{"context_kind": "named-agent"}, agent, true, false, true, false},
		"a refinement":                  {claims{"context_kind": "refinement", "entity": "e"}, agent, true, false, true, false},
		"a desk session":                {claims{"context_kind": "desk-session"}, agent, true, false, true, true},
		"a desk session with the roles": {claims{"context_kind": "desk-session"}, full, false, false, false, true},
		"the delivery desk":             {claims{"context_kind": "desk-delivery"}, full, false, false, false, true},
		"a delivery without the role":   {claims{"context_kind": "desk-delivery"}, agent, false, false, false, false},
		"a delivery of desk-admin":      {claims{"context_kind": "desk-delivery"}, []string{"qits:agent", "qits:desk-admin"}, false, false, false, false},
		"no kind":                       {nil, agent, false, false, false, false},
		"another kind":                  {claims{"context_kind": "agent-container"}, agent, false, false, false, false},
		"no agent's role":               {claims{"context_kind": "workspace"}, []string{"qits:other"}, false, false, false, false},
		"the system":                    {claims{"context_kind": "workspace"}, []string{"qits:agent", "qits:system"}, false, false, true, false},
		"of a project":                  {claims{"context_kind": "project-agent", "project": one}, agent, false, false, false, false},
		"of every project":              {claims{"context_kind": "project-agent", "project": "*"}, agent, false, false, false, false},
		"of an empty list":              {claims{"context_kind": "project-agent", "project": []string{}}, agent, false, false, false, false},
		"a desk of a project":           {claims{"context_kind": "desk-session", "project": one}, full, false, false, false, false},
		"a blank project":               {claims{"context_kind": "project-agent", "project": " "}, agent, true, true, true, false},
		"itself twice":                  {claims{"context_kind": "project-agent", "agent": one, "agent_id": strings.ToUpper(one)}, agent, true, true, true, false},
		"two agents":                    {claims{"context_kind": "project-agent", "agent": one, "agent_id": two}, agent, false, false, false, false},
		"two agents, one no text":       {claims{"context_kind": "workspace", "agent": 1, "agent_id": two}, agent, false, false, false, false},
		"two agents of a desk session":  {claims{"context_kind": "desk-session", "agent": one, "agent_id": two}, full, false, false, false, false},
		"a blank agent":                 {claims{"context_kind": "workspace", "agent": " ", "agent_id": two}, agent, true, false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := idp.Validator().Middleware(c.roles...)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				ctx := r.Context()
				got := [4]bool{desk.AgentWithoutProject(ctx), desk.StandingWithoutProject(ctx), desk.ReadsConversations(ctx), desk.HoldsPlatformWaits(ctx)}
				if want := [4]bool{c.agent, c.standing, c.reads, c.own}; got != want {
					t.Errorf("%v, want %v", got, want)
				}
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.Header.Set("Authorization", "Bearer "+idp.MintWith(t, c.claims, c.roles...))
			w := httptest.NewRecorder()
			if h.ServeHTTP(w, r); w.Code != http.StatusOK {
				t.Errorf("%d", w.Code)
			}
		})
	}
	if ctx := context.Background(); desk.AgentWithoutProject(ctx) || desk.StandingWithoutProject(ctx) || desk.ReadsConversations(ctx) || desk.HoldsPlatformWaits(ctx) {
		t.Error("a caller without claims is one")
	}
}
