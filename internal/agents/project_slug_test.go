package agents_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// project_slug says who declared an agent, and nothing it may do (qits-5404).

// Two agents alike but for project_slug get the same token: the same Git refs, kind and items. Only what names
// the declaring project differs: the contextId of a standing agent and of a named one without a context of its
// own, and, where its kind still has it, the claim project.
func TestTheDeclaringProjectDecidesNoRight(t *testing.T) {
	c := newClaims(t)
	kinds := c.everyKind()
	for id := range kinds {
		if a := c.agentRow(id); a.AgentName != nil && a.TokenKind == nil { // it holds an item of either project
			for qualified, item := range map[string]string{"qits-9": roomItem, "ledger-7": ledgerItem} {
				if _, err := c.q.InsertStandingClaim(t.Context(), store.InsertStandingClaimParams{ID: uuid.New(), AgentID: id, EntityID: &item,
					QualifiedID: qualified, Archetype: "TICKET", Title: "x", ClaimedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	token := func(id uuid.UUID, slug string) (all map[string]any, project, contextID any) {
		t.Helper()
		c.exec(`update agent_worktree set project_slug = $2 where id = $1`, id, slug)
		raw, err := c.renewed(id)
		if err != nil {
			t.Fatalf("%s of %s: %v", kinds[id], slug, err)
		}
		if err := json.Unmarshal([]byte(raw), &all); err != nil {
			t.Fatal(err)
		}
		named := all["claims"].(map[string]any)
		project, contextID = named["project"], all["contextId"]
		delete(named, "project")
		delete(all, "contextId")
		return all, project, contextID
	}
	for id, kind := range kinds {
		for _, claimless := range []bool{false, true} {
			if c.turn(""); claimless {
				c.turn(kind)
			}
			ours, project, contextID := token(id, "qits")
			theirs, theirProject, theirContextID := token(id, "ledger")
			if !reflect.DeepEqual(ours, theirs) {
				t.Errorf("%s: declared by ledger %v, by qits %v", kind, theirs, ours)
			}
			a := c.agentRow(id)
			if kind == lifecycle.TokenDeveloper {
				if contextID != "qits-developer" || theirContextID != "ledger-developer" {
					t.Errorf("the standing agent's contexts are %v and %v", contextID, theirContextID)
				}
			} else if named := a.TokenKind != nil && a.TokenContext == nil; named != (contextID != theirContextID) {
				t.Errorf("%s: the contexts are %v and %v", kind, contextID, theirContextID)
			}
			if raw, _ := json.Marshal(ours); (kind == lifecycle.TokenDeveloper || kind == lifecycle.TokenAdhoc) && !strings.Contains(string(raw), "ticket/ledger-7") {
				t.Errorf("%s: the refs lack its item's: %s", kind, raw)
			}
			switch {
			case claimless && (project != nil || theirProject != nil):
				t.Errorf("%s: without the claim it says %v and %v", kind, project, theirProject)
			case !claimless && project != projectID && kind != lifecycle.TokenRoom:
				t.Errorf("%s: the project is %v", kind, project)
			case !claimless && kind == lifecycle.TokenDeveloper && theirProject != ledgerID:
				t.Errorf("the standing agent's project is %v", theirProject)
			}
		}
	}
}

// coldProjects tells a project's ids as the client of a new process does whose qits-projects does not answer.
type coldProjects struct {
	*fakeProjects
	client *agents.ProjectsClient
	cold   atomic.Bool
}

func (p *coldProjects) ProjectSlug(ctx context.Context, id string) (string, error) {
	if p.cold.Load() {
		return p.client.ProjectSlug(ctx, id)
	}
	return p.fakeProjects.ProjectSlug(ctx, id)
}

func (p *coldProjects) ProjectID(ctx context.Context, slug string) (string, bool, error) {
	if p.cold.Load() {
		return p.client.ProjectID(ctx, slug)
	}
	return p.fakeProjects.ProjectID(ctx, slug)
}

// A process that starts while qits-projects is away knows a project's two ids from the row of its desk or of a
// named agent: tokens are renewed as before, agents are listed and made, with no UUID in any other column. Without such a row
// a token with the claim waits for qits-projects, and one without it does not.
func TestAProcessStartedWhileQitsProjectsIsAwayKnowsTheProject(t *testing.T) {
	away := httptest.NewServer(http.NotFoundHandler())
	away.Close()
	for name, desk := range map[string]bool{"a project with a desk": true, "one without": false} {
		t.Run(name, func(t *testing.T) {
			var p *coldProjects
			c := newClaims(t, func(s *agents.Service) {
				p = &coldProjects{fakeProjects: s.Projects.(*fakeProjects), client: &agents.ProjectsClient{URL: away.URL, Rows: store.New(s.DB)}}
				s.Projects = p
			})
			kinds, first := c.everyKind(), map[uuid.UUID]string{}
			for id := range kinds {
				first[id], _ = c.renewed(id)
			}
			c.exec(`update agent_worktree set project_id = null`)
			if !desk {
				c.exec(`update agent_worktree set token_context = 'x' where kind = 'PROJECT' and token_kind <> 'refinement'`)
			}
			p.cold.Store(true)
			for id, kind := range kinds {
				if kind == lifecycle.TokenRoom {
					continue // its project is its item's, which only qits-projects tells
				}
				if a := c.agentRow(id); !desk && a.TokenKind != nil {
					continue // it is what the project lacks here
				}
				c.turn("")
				needsRow := kind == lifecycle.TokenDeveloper // the others' project is their repository's
				if got, err := c.renewed(id); (desk || !needsRow) && got != first[id] || !desk && needsRow && err == nil {
					t.Errorf("%s: %q %v, was %q", kind, got, err, first[id])
				}
				c.turn(kind)
				if _, err := c.renewed(id); err != nil {
					t.Errorf("%s, without the claim: %v", kind, err)
				}
			}
			list, err := c.svc.List(t.Context(), nil, nil, nil, projectID)
			if err != nil || (len(list) > 0) != desk {
				t.Errorf("listed by the UUID: %d %v", len(list), err)
			}
			if list, err = c.svc.List(t.Context(), nil, nil, nil, "qits"); err != nil || len(list) == 0 {
				t.Errorf("listed by the slug: %d %v", len(list), err)
			}
		})
	}
}

// A new agent's row keeps the project's UUID for the version before, and is made without it while nobody tells it.
func TestAnAgentIsMadeWithoutItsProjectsUUID(t *testing.T) {
	for _, down := range []bool{false, true} {
		sp := &standingProjects{fakeProjects: newProjects(),
			projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
			repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}}}
		sp.slugsDown = down
		e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
		e.svc.ReconcileStandingAgents(t.Context())
		e.idle()
		want := projectID
		if down {
			want = ""
		}
		if a := e.onlyStanding(); deref(a.ProjectSlug) != "qits" || e.projectIDOf(a.ID) != want {
			t.Errorf("down %v: of %q with the UUID %q", down, deref(a.ProjectSlug), e.projectIDOf(a.ID))
		}
	}
}
