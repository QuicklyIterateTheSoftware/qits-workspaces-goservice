package agents_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A repository is named by its UUID or by its project and name, and a row may lack the UUIDs (qits-4935).
// Whatever says it and however the row was written, it is the same agent: none is started again, retired
// or made twice, and no token is new.

// byName is the repository repoID as a request without its UUID names it.
const byName = "qits/invoices"

// forms are the rows as each version writes them.
var forms = map[string]string{
	"the version before, without a name": `update agent_worktree set repository_project = null, repository_name = null;
		update workspace set repository_project = null, repository_name = null`,
	"this version": `update agent_worktree set repository_project = 'qits', repository_name = 'invoices';
		update workspace set repository_project = 'qits', repository_name = 'invoices'`,
	"the version after, without UUIDs": `update workspace set repository_id = null, repository_project = 'qits', repository_name = 'invoices';
		update agent_worktree set repository_id = null, repository_project = 'qits', repository_name = 'invoices',
			work_id = null, project_id = null, token_entity = null,
			token_context = case when token_kind = 'refinement' then token_context end;
		update standing_agent_claim set entity_id = null`,
}

// ids are the agents, the slots and the tokens: what a second start or a second agent would change.
func (e *env) ids() string {
	e.t.Helper()
	var out string
	if err := e.db.QueryRow(context.Background(), `select (select string_agg(concat_ws('|', id, state, run_state, commissioned_token_id, command_id, session_id, workspace_id, started_at), E'\n' order by id) from agent_worktree)
		|| E'\n' || (select string_agg(concat_ws('|', id, status, lease_id), E'\n' order by id) from workspace)`).Scan(&out); err != nil {
		e.t.Fatal(err)
	}
	return out + fmt.Sprintf("\n%d starts, stopped %v, deleted %v, revoked %v", len(e.daemon.starts()), e.life.stops, e.tokens.deletedIDs(), e.tokens.revokedIDs())
}

func TestAStatementByEitherFormKeepsEveryRow(t *testing.T) {
	statement := func(repository string) agents.ProjectAgents {
		desk, room := wantDesk(), wantRoom()
		desk.Token.Context, room.Token.Entity = "qits", "qits-9"
		return agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repository, Agents: []agents.ProjectAgent{desk, room}}
	}
	for form, sql := range forms {
		for _, first := range []string{repoID, byName} {
			t.Run(form+", made by "+first, func(t *testing.T) {
				e := newEnv(t)
				e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
				say := func(repository string) {
					t.Helper()
					if _, err := e.svc.WantProjectAgents(t.Context(), projectID, statement(repository)); err != nil {
						t.Fatalf("%s: %v", repository, err)
					}
					e.pass()
				}
				say(first)
				slot, err := e.q.FindProjectSlot(t.Context(), store.FindProjectSlotParams{RepositoryID: repoID})
				if err != nil {
					t.Fatal(err)
				}
				e.up(slot.ID)
				e.pass()
				for _, a := range e.rows() {
					if !strings.Contains(a, "|RUNNING|") {
						t.Fatalf("not up: %s", a)
					}
				}
				e.exec(sql)
				before, minted := e.ids(), len(e.tokens.projectAsks)
				for _, repository := range []string{repoID, byName, repoID} {
					say(repository)
					if after := e.ids(); after != before || len(e.tokens.projectAsks) != minted {
						t.Errorf("said by %s, %d tokens minted:\n%s\nbefore:\n%s", repository, len(e.tokens.projectAsks)-minted, after, before)
					}
				}
				// None wanted any more: the one slot is found and stopped, by either form.
				empty := statement(byName)
				empty.Agents = nil
				if _, err := e.svc.WantProjectAgents(t.Context(), projectID, empty); err != nil || !slices.Contains(e.life.stops, slot.ID) {
					t.Errorf("the slot %d is not stopped: %v, %v", slot.ID, e.life.stops, err)
				}
			})
		}
	}
}

// A project agent whose row has no UUID gets the token it had: its claims name the project's UUID, and the
// item by its qualified id.
func TestATokenOfARowWithoutUUIDsNamesTheSame(t *testing.T) {
	e := newEnv(t)
	e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
	e.wantedUp(wantDesk(), wantRoom())
	first := slices.Clone(e.tokens.projectAsks)
	for _, ask := range first {
		if ask[0] == "refinement" {
			ask[3] = "qits-9" // the statement named it by the UUID alone
		}
	}
	e.exec(`update agent_worktree set token_entity_qualified_id = 'qits-9' where token_kind = 'refinement'`)
	e.exec(forms["the version after, without UUIDs"])
	for _, a := range e.rows() {
		if _, err := e.svc.RenewToken(t.Context(), uuid.MustParse(a[:36]), true, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	if again := e.tokens.projectAsks[len(first):]; !sameAsks(first, again) {
		t.Errorf("minted again with %v, first with %v", again, first)
	}
}

func sameAsks(a, b [][]string) bool {
	key := func(in [][]string) (out []string) {
		for _, x := range in {
			out = append(out, strings.Join(x, " "))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(key(a), key(b))
}

func TestADispatchByEitherFormFindsEveryRow(t *testing.T) {
	for form, sql := range forms {
		for _, first := range []string{repoID, byName} {
			t.Run(form+", made by "+first, func(t *testing.T) {
				e := newEnv(t)
				e.knowsEventItems()
				e.projects.items[eventItem] = e.projects.items["qits-100"]
				dispatch := func(repository string) (agents.Dispatch, error) {
					d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: repository, WrapperBranch: "ticket/qits-100",
						WorkID: eventItem, EntityID: ptr("qits-100")})
					e.pass()
					return d, err
				}
				made, err := dispatch(first)
				if err != nil {
					t.Fatal(err)
				}
				e.up(*e.row(made.Agent.AgentID).WorkspaceID)
				e.pass()
				e.exec(sql)
				before := e.ids()
				for _, repository := range []string{repoID, byName, repoID} {
					if d, err := dispatch(repository); err != nil || d.Fresh || d.Agent.AgentID != made.Agent.AgentID {
						t.Errorf("by %s: %+v, %v", repository, d, err)
					}
					if after := e.ids(); after != before {
						t.Errorf("by %s:\n%s\nbefore:\n%s", repository, after, before)
					}
				}
				if _, err := dispatch("other"); !refusedWith(err, http.StatusConflict) {
					t.Errorf("another repository: %v", err)
				}
				// While qits-projects is away it makes no second agent, though only the UUID is said.
				e.projects.mu.Lock()
				e.projects.down = true
				e.projects.mu.Unlock()
				d, err := e.svc.Dispatch(t.Context(), agents.Request{RepositoryID: byName, WrapperBranch: "ticket/qits-100", WorkID: eventItem})
				if d.Fresh || (err != nil && !refusedWith(err, http.StatusServiceUnavailable)) {
					t.Errorf("while qits-projects is away: %+v, %v", d, err)
				}
				if n := len(e.rows()); n != 1 {
					t.Errorf("%d agents", n)
				}
			})
		}
	}
}

func refusedWith(err error, status int) bool {
	r, ok := lifecycle.AsRefusal(err)
	return ok && r.Status == status
}

func TestTheReconcileKeepsAStandingAgentInEveryForm(t *testing.T) {
	for form, sql := range forms {
		t.Run(form, func(t *testing.T) {
			sp := &standingProjects{fakeProjects: newProjects(),
				projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}},
				repos:    map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}},
				assigned: map[string][]agents.WorkItem{"qits:developer": {
					{ID: eventItem, QualifiedID: "qits-100", Status: "IMPLEMENTING", Archetype: "TICKET"}}}}
			e := newEnvWith(t, func(s *agents.Service) { s.Projects = sp })
			e.svc.ReconcileStandingAgents(t.Context())
			e.pass()
			e.exec(strings.ReplaceAll(sql, "invoices", "qits-qits"))
			before := e.ids()
			for range 2 {
				e.svc.ReconcileStandingAgents(t.Context())
				e.pass()
			}
			if after := e.ids(); after != before {
				t.Errorf("after:\n%s\nbefore:\n%s", after, before)
			}
			if a := e.onlyStanding(); a.State != apigen.AgentStateActive.String() {
				t.Errorf("the agent is %s", a.State)
			}
			var claims int
			if err := e.db.QueryRow(t.Context(), "select count(*) from standing_agent_claim where released_at is null").Scan(&claims); err != nil || claims != 1 {
				t.Errorf("%d open claims, %v", claims, err)
			}
			var all int
			if err := e.db.QueryRow(t.Context(), "select count(*) from standing_agent_claim").Scan(&all); err != nil || all != 1 {
				t.Errorf("%d claims, %v", all, err)
			}
		})
	}
}
