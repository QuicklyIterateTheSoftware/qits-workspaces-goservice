package agents_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// claims is an env whose tokens are minted by the service's own client, at an idp that keeps the bodies.
type claims struct {
	*env
	mu     sync.Mutex
	on     string // the kind whose tokens name no project
	bodies []string
}

func newClaims(t *testing.T) *claims {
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
		s.WithoutProject = func(_ context.Context, kind string) bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return kind == c.on
		}
	})
	return c
}

func (c *claims) turn(on string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.on = on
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
		uuid.MustParse(c.dispatch("w-plain", "go").Agent.AgentID): lifecycle.TokenWork,
		admin:                                  lifecycle.TokenAdhoc,
		uuid.MustParse(c.adhoc("fox").AgentID): lifecycle.TokenAdhoc,
		c.insertStanding().ID:                  lifecycle.TokenDeveloper,
		c.projectAgent("desk", "project.work", "desk-delivery", projectID, ""):           lifecycle.TokenDesk,
		c.projectAgent("session", "project.work", "desk-session", projectID, ""):         lifecycle.TokenDesk,
		c.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, ""): lifecycle.TokenUIBuilder,
		c.projectAgent("refinement-nodes-12", "epic.chat", "refinement", "8", nodesItem): lifecycle.TokenRoom,
		c.projectAgent("without-context", "project.ui-builder", "named-agent", "", ""):   lifecycle.TokenUIBuilder,
		c.projectAgent("refinement-qits-9", "epic.chat", "refinement", "7", "qits-9"):    lifecycle.TokenRoom,
	}
	c.exec(`update agent_worktree set admin_agent = true where id = $1`, admin)
	c.exec(`update agent_worktree set token_context = nullif(token_context, '')`)
	c.exec(`update agent_worktree set run_state = 'STOPPED', commissioned_token_id = 'held-' || id, commissioned_token = 'v', commissioned_token_subject = 's'`)
	return kinds
}

func withoutTheClaim(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	named := out["claims"].(map[string]any)
	if _, has := named["project"]; !has {
		t.Fatalf("no project before: %s", body)
	}
	delete(named, "project")
	return out
}

// The kind decides alone: the tokens of the one kind lack the claim project and nothing else, and those of
// every other kind are asked for byte for byte as before. Off again, all are.
func TestTheKindAloneDecidesTheClaim(t *testing.T) {
	c := newClaims(t)
	kinds := c.everyKind()
	first := map[uuid.UUID]string{}
	for id := range kinds {
		body, err := c.renewed(id)
		if err != nil {
			t.Fatalf("%s: %v", kinds[id], err)
		}
		first[id] = body
	}
	seen := slices.Collect(maps.Values(kinds))
	slices.Sort(seen)
	for _, on := range slices.Compact(seen) {
		c.turn(on)
		for id, kind := range kinds {
			got, err := c.renewed(id)
			if err != nil {
				t.Fatalf("%s with %s on: %v", kind, on, err)
			}
			if kind != on {
				if got != first[id] {
					t.Errorf("%s with %s on: %s, was %s", kind, on, got, first[id])
				}
				continue
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(got), &body); err != nil || strings.Contains(got, `"project":`) || !reflect.DeepEqual(body, withoutTheClaim(t, first[id])) {
				t.Errorf("%s: %s, was %s", kind, got, first[id])
			}
		}
	}
	c.turn("")
	for id, kind := range kinds {
		if got, err := c.renewed(id); err != nil || got != first[id] {
			t.Errorf("%s, off again: %s (%v), was %s", kind, got, err, first[id])
		}
	}
}

// Where the claim alone needed the project's UUID, a renewal does without qits-projects. Where the UUID is
// the token's context too, it still asks; and an off kind does as before.
func TestATokenWithoutTheClaimIsRenewedWithoutQitsProjects(t *testing.T) {
	c := newClaims(t)
	kinds := c.everyKind()
	c.exec(`update agent_worktree set project_id = null`) // else a row says it
	c.repos.ProjectsDown = true
	c.projects.set(func(f *fakeProjects) { f.slugsDown, f.down = true, true })
	for id, kind := range kinds {
		c.turn("")
		if body, err := c.renewed(id); err == nil {
			t.Errorf("%s, off: minted with %s", kind, body)
		}
		c.turn(kind)
		body, err := c.renewed(id)
		if noContext := c.agentRow(id).TokenContext == nil && c.agentRow(id).TokenKind != nil; noContext != (err != nil) {
			t.Errorf("%s: %q %v", kind, body, err)
		}
		if err == nil && kind == lifecycle.TokenRoom && !strings.Contains(body, `"entity":"`+deref(c.agentRow(id).TokenEntity)+`"`) {
			t.Errorf("the room's item is not named: %s", body)
		}
	}
}

// The same for the first token of an agent.
func TestAFirstTokenWithoutTheClaimNeedsNoQitsProjects(t *testing.T) {
	c := newClaims(t)
	c.knowsNodes()
	c.repos.ProjectsDown = true
	c.turn(lifecycle.TokenWork)
	id := c.dispatch("w-first", "go").Agent.AgentID
	if got := c.asked(); len(got) != 1 || strings.Contains(got[0], `"project":`) || c.row(id).CommissionedTokenID == nil {
		t.Errorf("minted with %q", got)
	}
	c.turn(lifecycle.TokenRoom)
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
	c.exec(`update agent_worktree set project_id = null where id = $1`, a.ID)
	c.projects.set(func(f *fakeProjects) { f.slugsDown = true })
	c.turn(lifecycle.TokenDeveloper)
	c.pass()
	c.up(*c.agentRow(a.ID).WorkspaceID)
	c.pass()
	if got := c.asked(); len(got) != 1 || strings.Contains(got[0], `"project":`) || !strings.Contains(got[0], `"contextId":"qits-developer"`) {
		t.Errorf("minted with %q", got)
	}
}
