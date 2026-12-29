package agents_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

const (
	kindWork      = "work"
	kindAdhoc     = "adhoc"
	kindDeveloper = "developer"
	kindDesk      = "desk"
	kindUIBuilder = "ui-builder"
	kindRoom      = "room"
)

// claims is an env whose tokens are minted by the service's own client, at an idp that keeps the bodies.
type claims struct {
	*env
	mu     sync.Mutex
	bodies []string
}

func newClaims(t *testing.T, prepare ...func(*agents.Service)) *claims {
	c := &claims{}
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			c.bodies = append(c.bodies, string(raw))
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"tokenId":"tok-%d","token":"v","subject":"s-%[1]d"}`, len(c.bodies))
		}
	}))
	t.Cleanup(idp.Close)
	c.env = newEnvWith(t, func(s *agents.Service) {
		adhocProject(s)
		s.Tokens = &lifecycle.TokenClient{IdpURL: idp.URL + "/idp", HTTP: idp.Client()}
		for _, p := range prepare {
			p(s)
		}
	})
	return c
}

func (c *claims) asked() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.bodies)
}

// renewed is the body that a renewal of the agent's token asks with.
func (c *claims) renewed(id uuid.UUID) (string, error) {
	c.t.Helper()
	before := len(c.asked())
	_, err := c.svc.RenewToken(c.t.Context(), id, true, "alice")
	c.idle()
	got := c.asked()[before:]
	if err != nil || len(got) != 1 {
		if len(got) != 0 {
			c.t.Fatalf("asked with %q: %v", got, err)
		}
		return "", err
	}
	return got[0], nil
}

// everyKind is one agent or two of each kind, stopped and with a token.
func (c *claims) everyKind() map[uuid.UUID]string {
	c.t.Helper()
	c.knowsNodes()
	admin := uuid.MustParse(c.adhoc("owl").AgentID)
	kinds := map[uuid.UUID]string{
		uuid.MustParse(c.dispatch("w-plain", "go").Agent.AgentID): kindWork,
		admin:                                  kindAdhoc,
		uuid.MustParse(c.adhoc("fox").AgentID): kindAdhoc,
		c.insertStanding().ID:                  kindDeveloper,
		c.projectAgent("desk", "project.work", "desk-delivery", projectID, ""):           kindDesk,
		c.projectAgent("session", "project.work", "desk-session", projectID, ""):         kindDesk,
		c.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, ""): kindUIBuilder,
		c.projectAgent("refinement-nodes-12", "epic.chat", "refinement", "8", nodesItem): kindRoom,
		c.projectAgent("without-context", "project.ui-builder", "named-agent", "", ""):   kindUIBuilder,
		c.projectAgent("refinement-qits-9", "epic.chat", "refinement", "7", "qits-9"):    kindRoom,
	}
	c.exec(`update agent_worktree set admin_agent = true where id = $1`, admin)
	c.exec(`update agent_worktree set token_context = nullif(token_context, '')`)
	c.exec(`update agent_worktree set run_state = 'STOPPED', commissioned_token_id = 'held-' || id, commissioned_token = 'v', commissioned_token_subject = 's'`)
	return kinds
}

// Every kind's renewed token omits the project claim unconditionally, even with no qits-toggles client.
func TestEveryRenewedTokenOmitsProjectClaim(t *testing.T) {
	c := newClaims(t)
	for id, kind := range c.everyKind() {
		got, err := c.renewed(id)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(got), &body); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		named := body["claims"].(map[string]any)
		if _, has := named["project"]; has || strings.Contains(got, `"project":`) {
			t.Errorf("%s: minted with project claim: %s", kind, got)
		}
	}
}

// Where the UUID is not the token's context, a renewal does without qits-projects.
// Where the UUID is the token's context too, it still asks.
func TestATokenWithoutTheClaimIsRenewedWithoutQitsProjects(t *testing.T) {
	c := newClaims(t)
	kinds := c.everyKind()
	c.repos.ProjectsDown = true
	c.projects.set(func(f *fakeProjects) { f.slugsDown, f.down = true, true })
	for id, kind := range kinds {
		body, err := c.renewed(id)
		if noContext := c.agentRow(id).TokenContext == nil && c.agentRow(id).TokenKind != nil; noContext != (err != nil) {
			t.Errorf("%s: %q %v", kind, body, err)
		}
		if err == nil && strings.Contains(body, `"project":`) {
			t.Errorf("%s: minted with project claim: %s", kind, body)
		}
		if err == nil && kind == kindRoom && !strings.Contains(body, `"entity":"`+deref(c.agentRow(id).TokenEntity)+`"`) {
			t.Errorf("the room's item is not named: %s", body)
		}
	}
}

// The same for the first token of an agent.
func TestAFirstTokenWithoutTheClaimNeedsNoQitsProjects(t *testing.T) {
	c := newClaims(t)
	c.knowsNodes()
	c.repos.ProjectsDown = true
	id := c.dispatch("w-first", "go").Agent.AgentID
	if got := c.asked(); len(got) != 1 || strings.Contains(got[0], `"project":`) || c.row(id).CommissionedTokenID == nil {
		t.Errorf("minted with %q", got)
	}
	// A room whose item's project cannot be told, and one that names no item.
	c.projects.set(func(f *fakeProjects) { f.slugsDown = true })
	room := c.projectAgent("refinement-nodes-12", "epic.chat", "refinement", "8", "nodes-12")
	nobodys := c.projectAgent("refinement-of-nothing", "epic.chat", "refinement", "9", "no item")
	c.pass()
	c.up(*c.agentRow(room).WorkspaceID)
	c.pass()
	if got := c.asked()[1:]; len(got) != 1 || !strings.Contains(got[0], `"entity":"nodes-12"`) || strings.Contains(got[0], `"project":`) {
		t.Errorf("the rooms are minted with %q", got)
	}
	if c.agentRow(room).CommissionedTokenID == nil || c.agentRow(nobodys).CommissionedTokenID != nil {
		t.Error("the room of an item has no token, or that of none has one")
	}
}

func TestAStandingAgentsFirstTokenWithoutTheClaim(t *testing.T) {
	c := newClaims(t)
	a := c.insertStanding()
	c.projects.set(func(f *fakeProjects) { f.slugsDown = true })
	c.pass()
	c.up(*c.agentRow(a.ID).WorkspaceID)
	c.pass()
	if got := c.asked(); len(got) != 1 || strings.Contains(got[0], `"project":`) || !strings.Contains(got[0], `"contextId":"qits-developer"`) {
		t.Errorf("minted with %q", got)
	}
}
