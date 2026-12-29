package waits_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

func with(body map[string]any, key string, value any) map[string]any {
	body[key] = value
	return body
}

// An agent's wait carries the item it names, by either id, on both APIs (qits-5106).
func TestAnAgentsWaitCarriesTheItemItNames(t *testing.T) {
	s := startAPI(t)
	agent := uuid.New()
	s.agent(t, agent, lifecycletest.RepoID, "tok-mine")
	me := s.bearer(t, "tok-mine", map[string]any{"agent": agent.String()}, "qits:agent")
	own := "/workspaces/api/agents/" + agent.String() + "/waits"
	ticket, task := item(s, lifecycletest.ProjectID, "TICKET"), item(s, lifecycletest.ProjectID, "TASK")
	foreign := item(s, uuid.NewString(), "TICKET")
	s.repos.ProjectsDown = true // the slugs are enough (qits-4950)
	for _, path := range []string{own, anyWaits} {
		for given, named := range map[string]string{ticket.QualifiedID: ticket.QualifiedID, " " + ticket.ID + " ": ticket.QualifiedID,
			task.QualifiedID: task.QualifiedID, foreign.QualifiedID: foreign.QualifiedID} {
			r := s.do(t, http.MethodPost, path, me, with(aWait(), "work", given))
			want(t, r, 201)
			if b := r.json(t); b["work"] != named || b["agentId"] != agent.String() {
				t.Errorf("%s: %s", path, r.body)
			}
		}
		// Without the option the answer is what it was: it has no such field, and there is no default.
		for _, body := range []map[string]any{aWait(), with(aWait(), "work", " "), with(aWait(), "work", nil)} {
			r := s.do(t, http.MethodPost, path, me, body)
			want(t, r, 201)
			if _, has := r.json(t)["work"]; has {
				t.Errorf("%s: %s", path, r.body)
			}
			want(t, s.do(t, http.MethodDelete, path+"/"+r.json(t)["id"].(string), me, nil), 200)
		}
		for work, status := range map[string]int{"qits-999999": 404, uuid.NewString(): 404} {
			r := s.do(t, http.MethodPost, path, me, with(aWait(), "work", work))
			want(t, r, status)
			contains(t, r.message(t), work)
			if _, err := uuid.Parse(work); err != nil {
				want(t, s.do(t, http.MethodGet, path+"?work="+work, me, nil), status)
			}
		}
		for query, n := range map[string]int{"?work=" + ticket.QualifiedID: 2, "?work=" + ticket.ID: 2, "?work=" + task.QualifiedID: 1,
			"?work=" + ticket.QualifiedID + "&state=CANCELLED": 0, "?work=" + foreign.QualifiedID: 1, "?state=OPEN": 4} {
			l := s.do(t, http.MethodGet, path+query, me, nil).waits(t)
			if len(l) != n {
				t.Errorf("%s%s: want %d: %v", path, query, n, l)
			}
			for _, w := range l {
				if w.(map[string]any)["work"] == nil {
					t.Errorf("%s%s: %v", path, query, w)
				}
			}
		}
		s.exec(t, "delete from agent_wait")
	}
	// qits-projects is away: said, and nothing declared.
	s.svc.WorkItems = awayItems{}
	for _, path := range []string{own, anyWaits} {
		r := s.do(t, http.MethodPost, path, me, with(aWait(), "work", ticket.QualifiedID))
		want(t, r, 503)
		contains(t, r.message(t), "cannot be read now")
		want(t, s.do(t, http.MethodPost, path, me, aWait()), 201)
	}
	if l := s.do(t, http.MethodGet, own, me, nil); len(l.waits(t)) != 2 {
		t.Errorf("%s", l.body)
	}
}

type awayItems struct{}

func (awayItems) FindWorkItem(context.Context, string) (waits.WorkItem, bool, error) {
	return waits.WorkItem{}, false, errors.New("away")
}

// A desk's wait has no item, and says so instead of leaving it out.
func TestADesksWaitTakesNoItem(t *testing.T) {
	s := startAPI(t)
	project := lifecycletest.ProjectID
	ticket := item(s, project, "TICKET")
	desk := s.bearer(t, "desk", map[string]any{"project": project, "context_kind": "desk-session"}, "qits:desk-admin")
	for _, r := range []answer{
		s.do(t, http.MethodPost, deskWaits(project), desk, with(aWait(), "work", ticket.QualifiedID)),
		s.do(t, http.MethodPost, anyWaits, desk, with(aWait(), "work", ticket.QualifiedID)),
		s.do(t, http.MethodGet, anyWaits+"?work="+ticket.QualifiedID, desk, nil),
	} {
		want(t, r, 400)
		contains(t, r.message(t), "leave out `work`")
	}
	want(t, s.do(t, http.MethodPost, deskWaits(project), desk, with(aWait(), "work", "")), 201)
	if l := s.do(t, http.MethodGet, anyWaits, desk, nil); len(l.waits(t)) != 1 {
		t.Errorf("%s", l.body)
	}
}

// The token of a project's long-running agent names no agent. Its list is of the waits it declared as
// an agent, in its container, and as the project's agent, over the MCP server; it may cancel each.
func TestALongRunningAgentSeesAllItsWaits(t *testing.T) {
	s := startAPI(t)
	project := lifecycletest.ProjectID
	now := time.Now()
	row, err := s.q.InsertStandingAgent(t.Context(), store.InsertStandingAgentParams{ID: uuid.New(), RepositoryID: lifecycletest.RepoID,
		ProjectSlug: ptr("billing"), AgentName: ptr("developer"), Surface: ptr("project.agent"),
		Description: ptr("dev"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", row.ID, developer)
	ticket, task, foreign := item(s, project, "TICKET"), item(s, project, "TASK"), item(s, uuid.NewString(), "TICKET")
	me, own := asProjectAgent(t, s, developer, project), "/workspaces/api/agents/"+row.ID.String()+"/waits"

	first := s.do(t, http.MethodPost, own, me, with(aWait(), "work", ticket.QualifiedID))
	want(t, first, 201)
	second := s.do(t, http.MethodPost, anyWaits, me, paWait(ticket.QualifiedID))
	want(t, second, 201)
	if second.json(t)["agentId"] != nil {
		t.Errorf("the holder of a new wait changed: %s", second.body)
	}
	third := s.do(t, http.MethodPost, own, me, with(aWait(), "work", task.QualifiedID))
	want(t, third, 201)
	for query, ids := range map[string][]answer{"": {third, second, first}, "?work=" + ticket.QualifiedID: {second, first},
		"?work=" + ticket.ID: {second, first}, "?work=" + task.QualifiedID: {third}} {
		l := s.do(t, http.MethodGet, anyWaits+query, me, nil).waits(t)
		if len(l) != len(ids) {
			t.Fatalf("%s: want %d: %v", query, len(ids), l)
		}
		for i, w := range l {
			if w.(map[string]any)["id"] != ids[i].json(t)["id"] || w.(map[string]any)["work"] == nil {
				t.Errorf("%s: %d is %v", query, i, w)
			}
		}
	}
	if l := s.do(t, http.MethodGet, anyWaits+"?work="+foreign.QualifiedID, me, nil); len(l.waits(t)) != 0 {
		t.Errorf("%s", l.body)
	}
	// Another project agent, and one of a token that no agent holds, see none of them.
	other := asProjectAgent(t, s, "tok-project-agent-qits-other", project)
	if l := s.do(t, http.MethodGet, anyWaits, other, nil); len(l.waits(t)) != 0 {
		t.Errorf("%s", l.body)
	}
	for _, w := range []answer{first, second, third} {
		path := anyWaits + "/" + w.json(t)["id"].(string)
		want(t, s.do(t, http.MethodDelete, path, other, nil), 404)
		r := s.do(t, http.MethodDelete, path, me, nil)
		want(t, r, 200)
		if r.json(t)["state"] != apigen.AgentWaitStateCancelled.String() {
			t.Errorf("%s", r.body)
		}
	}
	// Its own agents' API is still the agent's alone.
	if l := s.do(t, http.MethodGet, own, me, nil); len(l.waits(t)) != 2 {
		t.Errorf("%s", l.body)
	}
}

// An agent's wait that names no item is held for the one it is on, on both APIs (qits-5109).
func TestAnAgentsWaitIsHeldForTheItemItIsOn(t *testing.T) {
	s := startAPI(t)
	agent := uuid.New()
	s.agent(t, agent, lifecycletest.RepoID, "tok-mine")
	me := s.bearer(t, "tok-mine", map[string]any{"agent": agent.String()}, "qits:agent")
	mine := waits.WorkItem{ID: uuid.NewString(), QualifiedID: "qits-7", Archetype: "TICKET", ProjectID: lifecycletest.ProjectID, ProjectSlug: "billing"}
	s.items.add(mine)
	s.items.add(waits.WorkItem{ID: uuid.NewString(), QualifiedID: "other-7", Archetype: "TICKET", ProjectID: uuid.NewString(), ProjectSlug: "other"})
	named := item(s, lifecycletest.ProjectID, "TASK")
	branch := func(name string) map[string]any { return map[string]any{"branch": name} }
	reaches := func(id string) map[string]any {
		return map[string]any{"selection": map[string]any{"event": "EntityTransitioned", "when": []any{[]any{
			map[string]any{"path": "entities[].entityId", "op": "exact", "value": id},
			map[string]any{"path": "entities[].status", "op": "exact", "value": "DONE"}}}}}
	}
	declare := func(path string, body map[string]any, work any) {
		t.Helper()
		r := s.do(t, http.MethodPost, path, me, body)
		want(t, r, 201)
		if got := r.json(t)["work"]; got != work {
			t.Errorf("%s %v is held for %v, want %v", path, body, got, work)
		}
		s.exec(t, "delete from agent_wait")
	}
	comments := func(id string) map[string]any {
		return map[string]any{"selection": map[string]any{"event": "EntityCommented", "when": []any{[]any{
			map[string]any{"path": "entityId", "op": "exact", "value": id}}}}}
	}
	onItem := map[string]any{"workItem": "qits-7", "statuses": []string{"DONE"}}
	own := "/workspaces/api/agents/" + agent.String() + "/waits"
	declare(anyWaits, onItem, "qits-7")
	for _, path := range []string{own, anyWaits} {
		for _, body := range []map[string]any{branch("ticket/qits-7"), branch(" epic/qits-7-web "), reaches("qits-7"), reaches(mine.ID), comments("qits-7")} {
			declare(path, body, "qits-7")
		}
		for _, body := range []map[string]any{branch("ticket/other-7"), reaches("other-7")} { // of another project (qits-5428)
			declare(path, body, "other-7")
		}
		declare(path, with(branch("ticket/qits-7"), "work", named.QualifiedID), named.QualifiedID)
		for _, body := range []map[string]any{branch("ticket/qits-8"), branch("feature/qits-7"),
			reaches("qits-8"), {"releaseRequest": "qits-rr-7"}, {"timeout": "PT1H"}} {
			declare(path, body, nil)
		}
	}
	project := lifecycletest.ProjectID
	desk := s.bearer(t, "desk", map[string]any{"project": project, "context_kind": "desk-session"}, "qits:desk-admin")
	r := s.do(t, http.MethodPost, anyWaits, desk, branch("ticket/qits-7"))
	want(t, r, 201)
	if r.json(t)["work"] != nil {
		t.Errorf("the desk's: %s", r.body)
	}
	s.svc.WorkItems = awayItems{}
	for _, path := range []string{own, anyWaits} {
		declare(path, branch("ticket/qits-7"), nil)
	}
}
