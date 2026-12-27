package agents_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Agents, claims and waits are found by the readable ids (qits-4935). What the version before wrote, and
// what qits-projects says by either id, is the same agent: nothing is started again and no token is new.

// exec changes rows as another version of the service would.
func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// rows are every agent's row, as text, without what a pass touches by itself.
func (e *env) rows() []string {
	e.t.Helper()
	r, err := e.db.Query(context.Background(), `select concat_ws('|', id, kind, state, run_state, work_id, project_id, project_slug, agent_name, token_kind,
		token_context, token_entity, commissioned_token_id, command_id, session_id, workspace_id, started_at) from agent_worktree order by id`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	var out []string
	for r.Next() {
		var s string
		if err := r.Scan(&s); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestNoStatementOfTheSameAgentsStartsOneAgain(t *testing.T) {
	kinds := func(project, item string) []agents.ProjectAgent {
		session, delivery, named, room := wantDesk(), wantDesk(), wantDesk(), wantRoom()
		session.Token.Context, delivery.Token.Context, named.Token.Context, room.Token.Entity = project, project, project, item
		delivery.Name, delivery.Token.Kind = "desk-2", "desk-delivery"
		named.Name, named.Token.Kind = "critic", "named-agent"
		return []agents.ProjectAgent{session, delivery, named, room}
	}
	for name, lost := range map[string]string{
		"the rows of the version before":  "",
		"rows without a readable id":      `update agent_worktree set token_entity_qualified_id = null`,
		"rows without the project's UUID": `update agent_worktree set project_id = null, token_entity_qualified_id = null`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
			up, _ := e.wantedUp(kinds(projectID, roomItem)...)
			if len(up) != 4 {
				t.Fatalf("up are %+v", up)
			}
			if lost == "" { // the background pass of the version before
				e.exec(`update agent_worktree set token_entity_qualified_id = 'qits-9' where token_entity is not null`)
			} else {
				e.exec(lost)
			}
			minted, starts := len(e.tokens.projectAsks), len(e.daemon.starts())
			say := func(who string, list []agents.ProjectAgent) {
				t.Helper()
				e.want(list...)
				e.pass()
				if len(e.tokens.projectAsks) != minted || len(e.tokens.deletedIDs()) != 0 || len(e.daemon.starts()) != starts || len(e.life.stops) != 0 {
					t.Errorf("%s: %d tokens minted, %v deleted, %d starts, slots %v stopped", who, len(e.tokens.projectAsks)-minted,
						e.tokens.deletedIDs(), len(e.daemon.starts())-starts, e.life.stops)
				}
			}
			say("qits-projects of today", kinds(projectID, roomItem))
			before := e.rows()
			say("one that sends readable ids", kinds("qits", "qits-9"))
			say("in capitals", kinds("QITS", " QITS-9 "))
			say("today's again, after a rollback", kinds(projectID, strings.ToUpper(roomItem)))
			if after := e.rows(); !slices.Equal(before, after) {
				t.Errorf("the rows are\n%s\nbefore\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
			}
			e.projects.down = true
			say("while qits-projects is away", kinds("qits", "qits-9"))
			// Another item is another token, by either id.
			e.projects.down = false
			const next = "01a250f3-0000-7000-8000-00000000000a"
			e.projects.items["qits-10"] = agents.WorkItem{ID: next, QualifiedID: "qits-10", ProjectID: projectID}
			e.want(kinds("qits", "qits-10")...)
			room := e.row(up["refinement-qits-9"].AgentID)
			if deref(room.TokenEntity) != next || deref(room.TokenEntityQualifiedID) != "qits-10" || len(e.tokens.deletedIDs()) != 1 {
				t.Errorf("another item: %q %q, tokens %v deleted", deref(room.TokenEntity), deref(room.TokenEntityQualifiedID), e.tokens.deletedIDs())
			}
		})
	}
}

// Project agents are found by the slug, so a statement with another project's slug would remove that one's.
func TestAStatementWithAnotherProjectsSlugIsRefused(t *testing.T) {
	e := newEnv(t)
	e.want(wantDesk())
	theirs, err := e.q.InsertProjectAgent(t.Context(), store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "other",
		ProjectSlug: ptr("ledger"), AgentName: ptr("desk"), Surface: ptr("s"), TokenKind: ptr("desk-session"), TokenContext: ptr("x"),
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateStopped.String(), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"ledger", "elsewhere"} {
		_, err := e.svc.WantProjectAgents(t.Context(), projectID, agents.ProjectAgents{ProjectSlug: slug, RepositoryID: repoID})
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusBadRequest {
			t.Errorf("%s: %v", slug, err)
		}
	}
	mine, err := e.svc.ProjectAgentsOf(t.Context(), projectID)
	if err != nil || len(mine) != 1 || e.row(theirs.ID.String()).State != apigen.AgentStateActive.String() {
		t.Errorf("left are %+v %v, and theirs is %s", mine, err, e.row(theirs.ID.String()).State)
	}
}

// A standing agent is the declared one by its project's slug, with the project's UUID in its row or without:
// neither it nor a claim in either form is new, retired or released.
func TestTheReconcileKeepsAStandingAgentAndItsClaims(t *testing.T) {
	for name, id := range map[string]any{"with the UUID": projectID, "without it": nil} {
		t.Run(name, func(t *testing.T) {
			sp := &standingProjects{fakeProjects: newProjects(),
				projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
				repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}},
				assigned: map[string][]agents.WorkItem{"qits:developer": {
					{ID: eventItem, QualifiedID: "qits-100", Status: "IMPLEMENTING", Archetype: "TICKET"},
					{ID: eventNeed, QualifiedID: "qits-50", Status: "IMPLEMENTING", Archetype: "TICKET"}}}}
			e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
			dev := e.onlyStandingOr(func() store.AgentWorktree { return e.developer() })
			e.exec(`update agent_worktree set project_id = $2 where id = $1`, dev.ID, id)
			e.svc.ReconcileStandingAgents(t.Context())
			e.idle()
			token := deref(e.row(dev.ID.String()).CommissionedTokenID)
			claims := func() (out []string) {
				open, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), dev.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range open {
					out = append(out, c.ID.String())
				}
				slices.Sort(out)
				return out
			}
			before := claims()
			if len(before) != 2 {
				t.Fatalf("%d claims", len(before))
			}
			e.exec(`update standing_agent_claim set qualified_id = entity_id where entity_id = $1`, eventNeed) // made without one
			e.svc.ReconcileStandingAgents(t.Context())
			e.idle()
			if a := e.onlyStanding(); a.ID != dev.ID || deref(a.CommissionedTokenID) != token || token == "" || deref(a.ProjectSlug) != "qits" {
				t.Errorf("the agent is %s with token %q, slug %q; was %s with %q", a.ID, deref(a.CommissionedTokenID), deref(a.ProjectSlug), dev.ID, token)
			}
			if after := claims(); !slices.Equal(before, after) {
				t.Errorf("the claims are %v, were %v", after, before)
			}
			// Closed at qits-projects, both are released; the other is not touched when only one is.
			sp.mu.Lock()
			sp.assigned["qits:developer"][1].Status = "DONE"
			sp.mu.Unlock()
			e.svc.ReconcileStandingAgents(t.Context())
			if got := e.held(dev.ID); !slices.Equal(got, []string{eventItem}) {
				t.Errorf("held are %v", got)
			}
		})
	}
}

// A standing agent whose row names no project is nobody's to retire, and no second one is made beside it.
func TestAStandingAgentWithoutASlugIsKept(t *testing.T) {
	sp := &standingProjects{fakeProjects: newProjects(),
		projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
		repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}}}
	e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
	dev := e.onlyStandingOr(func() store.AgentWorktree { return e.developer() })
	e.exec(`update agent_worktree set project_slug = null, project_id = $2 where id = $1`, dev.ID, projectID)
	e.svc.ReconcileStandingAgents(t.Context())
	e.idle()
	if a := e.onlyStanding(); a.ID != dev.ID || a.State != apigen.AgentStateActive.String() {
		t.Errorf("the agent is %s %s, was %s", a.ID, a.State, dev.ID)
	}
}

// onlyStandingOr is the standing agent the service's own first pass made, or the one made here.
func (e *env) onlyStandingOr(make func() store.AgentWorktree) store.AgentWorktree {
	e.t.Helper()
	active, err := e.q.ListActiveStandingAgents(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	if len(active) == 1 {
		return active[0]
	}
	return make()
}

// A second dispatch finds the item's agent whether its row has the qualified id or not, and whichever id
// it had when it was made; and it makes no agent of an item of another project with the same number.
func TestASecondDispatchFindsARowWithoutAReadableID(t *testing.T) {
	for name, qualified := range map[string]any{"filled": "qits-100", "null": nil} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.knowsEventItems()
			e.projects.mu.Lock()
			e.projects.items[eventItem] = e.projects.items["qits-100"]
			e.projects.mu.Unlock()
			dispatch := func() agents.Dispatch {
				t.Helper()
				d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/qits-100", WorkID: eventItem})
				if err != nil {
					t.Fatal(err)
				}
				e.idle()
				return d
			}
			first := dispatch()
			id := first.Agent.AgentID
			e.exec(`update agent_worktree set work_qualified_id = $1`, qualified)
			for _, away := range []bool{false, true} {
				e.projects.mu.Lock()
				e.projects.down = away
				e.projects.mu.Unlock()
				if again := dispatch(); again.Fresh || again.Agent.AgentID != id {
					t.Errorf("away %v: a second agent: %+v", away, again.Agent)
				}
			}
			e.projects.mu.Lock()
			e.projects.down = false
			e.projects.mu.Unlock()
			// The delivery and the marks by either id reach it, and by the other project's item nobody.
			for _, ref := range []string{eventItem, "qits-100", "QITS-100"} {
				if d, err := e.svc.DeliverToWork(t.Context(), ref, "hello", false); err != nil || deref(d.AgentID) != id {
					t.Errorf("%s: delivered to %q, %v", ref, deref(d.AgentID), err)
				}
				if m, err := e.svc.MarkBlocked(t.Context(), ref, true, nil, nil); err != nil || deref(m.AgentID) != id {
					t.Errorf("%s: marked %q, %v", ref, deref(m.AgentID), err)
				}
			}
			if d, err := e.svc.DeliverToWork(t.Context(), "other-100", "hello", false); err != nil || d.AgentID != nil {
				t.Errorf("other-100: %+v, %v", d, err)
			}
			// Removed, it is found as such, and a new dispatch makes the item's next agent.
			if _, err := e.svc.Discard(t.Context(), uuid.MustParse(id), true, "alice"); err != nil {
				t.Fatal(err)
			}
			if next := dispatch(); !next.Fresh || next.Agent.AgentID == id {
				t.Errorf("after the discard: %+v", next.Agent)
			}
			list, err := e.svc.Referencing(t.Context(), []string{"qits-100", "other-100"})
			if err != nil || len(list) != 2 {
				t.Errorf("the item's agents: %d, %v", len(list), err)
			}
		})
	}
}

// With every row's readable id filled, an event that names its items by them reaches the holders and the
// dispatched agent while qits-projects cannot be asked (qits-4935).
func TestTheEventsOfHeldItemsNeedNoLookup(t *testing.T) {
	e, id, dev := holding(t)
	e.knowsEventItems()
	dispatched, _ := e.stoppedAgent(eventItem)
	e.exec(`update agent_worktree set work_qualified_id = 'qits-100' where id = $1`, uuid.MustParse(dispatched))
	hear := func(consumer, name, event string, bodies ...map[string]any) {
		t.Helper()
		if err := e.hear(consumer, name, event, bodies...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	say := itemForms["by its qualified id alone"]
	hear(agents.StandingAgentsID, agents.NameEntityAssigned, "ev-1", say("", "qits-100", false), map[string]any{"archetype": "TICKET", "title": "x"},
		dev.fields("assignee", "assigneeType", "assigneeId"))
	e.projects.mu.Lock()
	e.projects.down = true
	e.projects.mu.Unlock()
	hear(agents.StandingAgentsID, agents.NameEntityCommented, "ev-2", say("", "qits-100", false), map[string]any{"author": "alice"})
	hear(agents.StandingAgentsID, agents.NameEntityBlockChanged, "ev-3", say("", "qits-50", true), map[string]any{"blocked": true})
	for _, want := range []string{"just commented on qits-100", "(qits-50, which qits-100 needs, was blocked"} {
		if got := deref(e.row(id).PendingText); !strings.Contains(got, want) {
			t.Errorf("told %q, want %q", got, want)
		}
	}
	hear(agents.DeskMentionsID, agents.NameEntityCommented, "ev-4", say("", "qits-100", false), map[string]any{"mentions": []string{"desk"}})
	if e.row(dispatched).DeskAskedAt == nil {
		t.Error("the dispatched agent is not stamped")
	}
	moved := say("", "qits-100", false)
	moved["status"], moved["statusBefore"] = "DONE", "VERIFIED"
	hear(agents.StandingAgentsID, agents.NameEntityTransitioned, "ev-5", map[string]any{"entities": []any{moved}})
	if got := e.held(uuid.MustParse(id)); len(got) != 0 {
		t.Errorf("held are %v", got)
	}
}
