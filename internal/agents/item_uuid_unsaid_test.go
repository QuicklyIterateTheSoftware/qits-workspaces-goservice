package agents_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// qits-projects need not say the UUID of an item (qits-4935). A row has both ids of its item or either one,
// an answer says both or the qualified id alone, and an event or a request names it by either: it is the
// same agent. None is made twice, started, stopped or given another token.

// rowForms are the ids of the item in the rows of its agents, sessions and claims.
var rowForms = map[string]string{
	"both ids": `update agent_worktree set work_qualified_id = 'qits-100' where kind = 'WORK';
		update agent_worktree set token_entity_qualified_id = 'qits-9' where token_kind = 'refinement'`,
	"the UUID alone": `update agent_worktree set work_qualified_id = null, token_entity_qualified_id = null;
		update standing_agent_claim set qualified_id = entity_id`,
	"the qualified id alone": `update agent_worktree set work_qualified_id = 'qits-100', work_id = null where kind = 'WORK';
		update agent_worktree set token_entity_qualified_id = 'qits-9', token_entity = null where token_kind = 'refinement';
		update standing_agent_claim set entity_id = null`,
	"the qualified id in the UUID's place": `update agent_worktree set work_qualified_id = 'qits-100', work_id = 'qits-100' where kind = 'WORK'`,
}

// eachForm runs a test for every form of the rows and of the answers.
func eachForm(t *testing.T, test func(t *testing.T, rows string, unsaid bool)) {
	for form, sql := range rowForms {
		for _, unsaid := range []bool{false, true} {
			t.Run(fmt.Sprintf("rows with %s, the UUID answered: %v", form, !unsaid), func(t *testing.T) { test(t, sql, unsaid) })
		}
	}
}

func TestADispatchMeetsTheItemsAgentInEveryForm(t *testing.T) {
	eachForm(t, func(t *testing.T, rows string, unsaid bool) {
		e := newEnv(t)
		e.knowsEventItems()
		e.projects.set(func(f *fakeProjects) { f.items[eventItem] = f.items["qits-100"] })
		dispatch := func(ref string) (agents.Dispatch, error) {
			d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/qits-100", WorkID: ref})
			e.pass()
			return d, err
		}
		made, err := dispatch(eventItem)
		if err != nil {
			t.Fatal(err)
		}
		e.up(*e.row(made.Agent.AgentID).WorkspaceID)
		e.pass()
		e.exec(rows)
		e.projects.set(func(f *fakeProjects) { f.byEither, f.noUUIDs = true, unsaid })
		before := e.ids()
		for _, ref := range []string{"qits-100", eventItem} {
			if d, err := dispatch(ref); err != nil || d.Fresh || d.Agent.AgentID != made.Agent.AgentID {
				t.Errorf("by %s: fresh %v, %v", ref, d.Fresh, err)
			}
			if d, err := e.svc.DeliverToWork(t.Context(), ref, "hello", false); err != nil || deref(d.AgentID) != made.Agent.AgentID {
				t.Errorf("by %s: delivered to %q, %v", ref, deref(d.AgentID), err)
			}
			if list, err := e.svc.Referencing(t.Context(), []string{ref}); err != nil || len(list) != 1 {
				t.Errorf("by %s: %d agents of the item, %v", ref, len(list), err)
			}
			if after := e.ids(); after != before {
				t.Errorf("by %s:\n%s\nbefore:\n%s", ref, after, before)
			}
		}
		// Another project's item of the same number has its own.
		if d, err := e.svc.DeliverToWork(t.Context(), "other-100", "hello", false); err != nil || d.AgentID != nil {
			t.Errorf("other-100: %+v, %v", d, err)
		}
		// Away, a dispatch finds the agent or is refused.
		e.projects.set(func(f *fakeProjects) { f.down = true })
		for _, ref := range []string{"qits-100", eventItem} {
			if d, err := dispatch(ref); d.Fresh || err != nil && !refusedWith(err, http.StatusServiceUnavailable) {
				t.Errorf("away, by %s: fresh %v, %v", ref, d.Fresh, err)
			}
		}
		if after := e.ids(); after != before {
			t.Errorf("after:\n%s\nbefore:\n%s", after, before)
		}
	})
}

// The first dispatch while qits-projects is away names the item by its qualified id: the next by the UUID,
// before the background pass, finds its agent.
func TestADispatchMadeWhileQitsProjectsIsAwayIsFoundByTheOtherID(t *testing.T) {
	for _, unsaid := range []bool{false, true} {
		e := newEnv(t)
		e.knowsEventItems()
		e.projects.set(func(f *fakeProjects) {
			f.items[eventItem], f.down, f.byEither, f.noUUIDs = f.items["qits-100"], true, true, unsaid
		})
		first, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/qits-100", WorkID: "qits-100"})
		if err != nil || !first.Fresh {
			t.Fatalf("%+v %v", first, err)
		}
		for _, ref := range []string{"qits-100", eventItem} {
			if d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/qits-100", WorkID: ref}); d.Fresh ||
				err != nil && !refusedWith(err, http.StatusServiceUnavailable) {
				t.Errorf("away, by %s: fresh %v, %v", ref, d.Fresh, err)
			}
		}
		e.projects.set(func(f *fakeProjects) { f.down = false })
		for _, ref := range []string{eventItem, "qits-100"} {
			if d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/qits-100", WorkID: ref}); err != nil ||
				d.Fresh || d.Agent.AgentID != first.Agent.AgentID {
				t.Errorf("unsaid %v, by %s: fresh %v, %v", unsaid, ref, d.Fresh, err)
			}
		}
		e.idle()
	}
}

func TestAStatementKeepsTheRefinementSessionInEveryForm(t *testing.T) {
	eachForm(t, func(t *testing.T, rows string, unsaid bool) {
		e := newEnv(t)
		e.projects.set(func(f *fakeProjects) {
			f.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID, ProjectSlug: "qits"}
		})
		up, _ := e.wantedUp(wantDesk(), wantRoom())
		e.exec(rows)
		e.projects.set(func(f *fakeProjects) { f.byEither, f.noUUIDs = true, unsaid })
		before, minted := e.ids(), len(e.tokens.projectAsks)
		held := deref(e.row(up["refinement-qits-9"].AgentID).TokenEntity)
		for _, ref := range []string{"qits-9", roomItem, "QITS-9"} {
			room := wantRoom()
			room.Token.Entity = ref
			e.want(wantDesk(), room)
			e.pass()
			if after := e.ids(); after != before || len(e.tokens.projectAsks) != minted {
				t.Errorf("by %s, %d tokens minted:\n%s\nbefore:\n%s", ref, len(e.tokens.projectAsks)-minted, after, before)
			}
			// The UUID a row has stays, for the version before.
			if now := deref(e.row(up["refinement-qits-9"].AgentID).TokenEntity); held != "" && now != held {
				t.Errorf("by %s: the session's item is %q, was %q", ref, now, held)
			}
		}
		// What cannot be told is refused, and changes nothing.
		e.projects.set(func(f *fakeProjects) { f.down = true })
		for _, ref := range []string{"qits-9", roomItem} {
			room := wantRoom()
			room.Token.Entity = ref
			_, err := e.svc.WantProjectAgents(t.Context(), projectID, agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID,
				Agents: []agents.ProjectAgent{wantDesk(), room}})
			if err != nil && !refusedWith(err, http.StatusServiceUnavailable) {
				t.Errorf("away, by %s: %v", ref, err)
			}
		}
		e.pass()
		if after := e.ids(); after != before {
			t.Errorf("after:\n%s\nbefore:\n%s", after, before)
		}
	})
}

// While a room's row has the UUID alone and that cannot be asked for, the statement says nothing of whether
// the item is another one.
func TestASessionWhoseItemCannotBeComparedIsNoNewOne(t *testing.T) {
	for form, by := range map[string]string{"the UUID alone": "qits-9", "the qualified id alone": roomItem} {
		t.Run(form, func(t *testing.T) {
			e := newEnvWith(t, func(s *agents.Service) { s.Projects = oneAway{s.Projects, roomItem} })
			e.projects.set(func(f *fakeProjects) {
				f.items["qits-9"], f.byEither, f.noUUIDs = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}, true, true
			})
			e.wantedUp(wantRoom())
			e.exec(rowForms[form])
			before := e.ids()
			room := wantRoom()
			room.Token.Entity = by
			_, err := e.svc.WantProjectAgents(t.Context(), projectID, agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID, Agents: []agents.ProjectAgent{room}})
			if !refusedWith(err, http.StatusServiceUnavailable) || e.ids() != before {
				t.Errorf("%v\n%s\nbefore:\n%s", err, e.ids(), before)
			}
		})
	}
}

// oneAway is a qits-projects that cannot answer one ref.
type oneAway struct {
	agents.Projects
	ref string
}

func (o oneAway) WorkItem(ctx context.Context, ref string) (agents.WorkItem, bool, error) {
	if ref == o.ref {
		return agents.WorkItem{}, false, errors.New("qits-projects did not answer")
	}
	return o.Projects.WorkItem(ctx, ref)
}

// A new session's token names the item by its UUID, which qits-projects compares. Without it no token is asked
// for and the session does not start; it does once the UUID is said.
func TestARefinementSessionWithoutItsItemsUUIDDoesNotStart(t *testing.T) {
	e := newEnv(t)
	e.projects.set(func(f *fakeProjects) {
		f.items["qits-9"], f.byEither, f.noUUIDs = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}, true, true
	})
	room := wantRoom()
	room.Token.Entity = "qits-9"
	got, _ := e.wantedUp(wantDesk(), room)
	starts := func() (n int) {
		for _, s := range e.daemon.starts() {
			if strings.Contains(fmt.Sprint(s.body), got["refinement-qits-9"].AgentID) {
				n++
			}
		}
		return n
	}
	view := e.want(wantDesk(), room)["refinement-qits-9"]
	if !strings.Contains(deref(view.StartRefusal), "does not say the UUID") || view.TokenSubject != nil || starts() != 0 {
		t.Errorf("the session: %q, token %q, %d starts", deref(view.StartRefusal), deref(view.TokenSubject), starts())
	}
	for _, ask := range e.tokens.projectAsks {
		if ask[0] == "refinement" {
			t.Errorf("a token was asked for with %q", ask)
		}
	}
	if desk := e.want(wantDesk(), room)["desk"]; desk.TokenSubject == nil || desk.StartRefusal != nil {
		t.Errorf("the desk is held up: %+v", desk)
	}
	e.projects.set(func(f *fakeProjects) { f.noUUIDs = false })
	e.pass()
	view = e.want(wantDesk(), room)["refinement-qits-9"]
	if view.StartRefusal != nil || starts() != 1 {
		t.Errorf("the session: %q, %d starts", deref(view.StartRefusal), starts())
	}
	if last := e.tokens.projectAsks[len(e.tokens.projectAsks)-1]; !slices.Equal(last, []string{"refinement", "7", projectID, roomItem}) {
		t.Errorf("its token was asked for with %q", last)
	}
}

func TestTheReconcileKeepsTheClaimsInEveryForm(t *testing.T) {
	eachForm(t, func(t *testing.T, rows string, unsaid bool) {
		item := agents.WorkItem{ID: eventItem, QualifiedID: "qits-100", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits"}
		sp := &standingProjects{fakeProjects: newProjects(),
			projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
			repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}},
			assigned: map[string][]agents.WorkItem{"qits:developer": {item}}}
		sp.items["qits-100"] = item
		e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
		e.svc.ReconcileStandingAgents(t.Context())
		e.pass()
		e.exec(rows)
		before, dev := e.ids(), e.onlyStanding().ID
		state := func() (out string) {
			if err := e.db.QueryRow(t.Context(), `select string_agg(concat_ws('|', id, released_at), ',') from standing_agent_claim`).Scan(&out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		claims := state()
		assign := func(status string) {
			item.Status = status
			said := item
			if unsaid {
				said.ID = ""
			}
			sp.set(func(f *fakeProjects) { f.byEither, f.noUUIDs = true, unsaid })
			sp.mu.Lock()
			sp.assigned["qits:developer"] = []agents.WorkItem{said}
			sp.mu.Unlock()
			e.svc.ReconcileStandingAgents(t.Context())
			e.pass()
		}
		assign("IMPLEMENTING")
		assign("IMPLEMENTING")
		if after := state(); after != claims || strings.Contains(claims, ",") {
			t.Errorf("the claims are %s, were %s", after, claims)
		}
		if after := e.ids(); after != before {
			t.Errorf("after:\n%s\nbefore:\n%s", after, before)
		}
		assign("DONE")
		if open, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), dev); err != nil || len(open) != 0 {
			t.Errorf("a done item leaves %d open claims, %v", len(open), err)
		}
	})
}

// An assigned item without its UUID is claimed by its qualified id, and one that cannot be compared with the
// claims there are releases none.
func TestAnAssignedItemWithoutItsUUIDIsClaimed(t *testing.T) {
	item := agents.WorkItem{QualifiedID: "qits-100", Status: "IMPLEMENTING", Archetype: "TICKET", ProjectSlug: "qits"}
	sp := &standingProjects{fakeProjects: newProjects(),
		projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
		repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}},
		assigned: map[string][]agents.WorkItem{"qits:developer": {item}}}
	e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
	e.svc.ReconcileStandingAgents(t.Context())
	e.pass()
	dev := e.onlyStanding().ID
	open := func() []store.StandingAgentClaim {
		t.Helper()
		got, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), dev)
		if err != nil || len(got) != 1 {
			t.Fatalf("%d claims, %v", len(got), err)
		}
		return got
	}
	if c := open()[0]; c.EntityID != nil || c.QualifiedID != "qits-100" {
		t.Errorf("the claim is %v %q", deref(c.EntityID), c.QualifiedID)
	}
	e.exec(`update standing_agent_claim set entity_id = $1, qualified_id = $1`, eventItem)
	sp.set(func(f *fakeProjects) { f.down = true })
	e.svc.ReconcileStandingAgents(t.Context())
	open()
}

func TestTheEventsOfAnItemReachItsHolderInEveryForm(t *testing.T) {
	says := map[string]map[string]any{
		"by both ids":                   {"entityId": eventItem, "qualifiedId": "qits-100", "projectId": projectID, "projectSlug": "qits"},
		"by its UUID alone":             {"entityId": eventItem, "projectId": projectID},
		"by its qualified id alone":     {"qualifiedId": "qits-100", "projectSlug": "qits"},
		"by its qualified id as the id": {"entityId": "qits-100", "projectId": "qits"},
	}
	eachForm(t, func(t *testing.T, rows string, unsaid bool) {
		for told, say := range says {
			t.Run(told, func(t *testing.T) {
				e, id, dev := holding(t)
				e.knowsEventItems()
				dispatched, _ := e.stoppedAgent(eventItem)
				hear := func(consumer, name, event string, bodies ...map[string]any) {
					t.Helper()
					if err := e.hear(consumer, name, event, bodies...); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
				}
				assigned := map[string]any{"archetype": "TICKET", "title": "x", "number": 100}
				hear(agents.StandingAgentsID, agents.NameEntityAssigned, "ev-1", says["by both ids"], assigned, dev.fields("assignee", "assigneeType", "assigneeId"))
				e.exec(rows)
				e.projects.set(func(f *fakeProjects) { f.byEither, f.noUUIDs = true, unsaid })
				before := e.ids()
				claims := func(what string, open int) {
					t.Helper()
					got, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), uuid.MustParse(id))
					if err != nil || len(got) != open {
						t.Errorf("%s: %d open claims, %v", what, len(got), err)
					}
				}
				hear(agents.StandingAgentsID, agents.NameEntityAssigned, "ev-2", say, assigned, dev.fields("assignee", "assigneeType", "assigneeId"))
				claims("assigned again", 1)
				hear(agents.DeskMentionsID, agents.NameEntityCommented, "ev-3", say, map[string]any{"mentions": []string{"desk"}})
				if e.row(dispatched).DeskAskedAt == nil {
					t.Error("the dispatched agent is not stamped")
				}
				moved := map[string]any{"status": "DONE", "statusBefore": "VERIFIED", "number": 100}
				for k, v := range say {
					moved[k] = v
				}
				hear(agents.StandingAgentsID, agents.NameEntityTransitioned, "ev-4", map[string]any{"entities": []any{moved}})
				claims("done", 0)
				if after := e.ids(); after != before {
					t.Errorf("after:\n%s\nbefore:\n%s", after, before)
				}
			})
		}
	})
}

// A claim an event makes has the item's UUID where the event or qits-projects says it.
func TestAClaimOfAnItemWithoutItsUUIDIsMade(t *testing.T) {
	e, id, dev := holding(t)
	e.knowsEventItems()
	e.projects.set(func(f *fakeProjects) { f.noUUIDs = true })
	if err := e.hear(agents.StandingAgentsID, agents.NameEntityAssigned, "ev-1", map[string]any{"qualifiedId": "qits-100", "projectSlug": "qits"},
		dev.fields("assignee", "assigneeType", "assigneeId")); err != nil {
		t.Fatal(err)
	}
	got, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), uuid.MustParse(id))
	if err != nil || len(got) != 1 || got[0].EntityID != nil || got[0].QualifiedID != "qits-100" {
		t.Errorf("the claims are %+v, %v", got, err)
	}
}

// An ad-hoc agent is made for an item without its UUID, and its start names the item.
func TestAnAdhocAgentOfAnItemWithoutItsUUID(t *testing.T) {
	e := newAdhocEnv(t)
	e.projects.set(func(f *fakeProjects) { f.noUUIDs = true })
	a := e.adhoc("fox", func(r *agents.AdhocRequest) { r.WorkID = adhocItem.QualifiedID })
	row := e.row(a.AgentID)
	if deref(row.EntityID) != adhocItem.QualifiedID || deref(row.TicketID) != adhocItem.QualifiedID {
		t.Errorf("the item is %q, the ticket %q", deref(row.EntityID), deref(row.TicketID))
	}
	// So does the start of one that was made for none and holds the item.
	e.projects.set(func(f *fakeProjects) {
		f.assigned["owl"] = []agents.WorkItem{{QualifiedID: "qits-101", ProjectSlug: "qits", Status: "IMPLEMENTING", Archetype: "TICKET"}}
	})
	owl := e.adhoc("owl")
	e.up(*e.row(owl.AgentID).WorkspaceID)
	e.pass()
	if got := e.startRequest(owl.AgentID); got.WorkID != "qits-101" || deref(got.EntityID) != "qits-101" {
		t.Errorf("started for %q, %q", got.WorkID, deref(got.EntityID))
	}
}

// The items an agent holds are read by its id and by its name; one in both lists is one item, by the
// qualified id where the UUID is missing.
func TestTheAssignedWorkIsWholeWithoutUUIDs(t *testing.T) {
	agent := uuid.New()
	of := func(id, qualified, assigneeID string) string {
		if id != "" {
			id = `"id":"` + id + `",`
		}
		if assigneeID != "" {
			assigneeID = `,"assigneeType":"AGENT","assigneeId":"` + assigneeID + `"`
		}
		return `{` + id + `"qualifiedId":"` + qualified + `","status":"IMPLEMENTING","assignee":"developer"` + assigneeID + `}`
	}
	for _, id := range []string{"", eventItem} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			list := []string{of(id, "qits-100", agent.String())}
			if r.URL.Query().Has("assignee") {
				list = append(list, of("", "qits-50", ""))
			}
			_, _ = w.Write([]byte(`{"entities":[` + strings.Join(list, ",") + `]}`))
		}))
		got, err := (&agents.ProjectsClient{URL: srv.URL}).ListAssignedWork(t.Context(), "qits", agent, "developer")
		srv.Close()
		if err != nil || len(got) != 2 || got[0].QualifiedID != "qits-100" || got[0].ID != id || got[1].QualifiedID != "qits-50" {
			t.Errorf("held are %+v, %v", got, err)
		}
	}
}
