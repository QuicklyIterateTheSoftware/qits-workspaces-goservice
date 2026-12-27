package agents_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Who holds a work item is told by the agent's id (qits-5034).

const developerSubject = "tok-project-agent-qits-developer"

// developer is an ACTIVE standing agent "developer" with a token.
func (e *env) developer() store.AgentWorktree {
	e.t.Helper()
	a := e.insertStanding()
	a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken = ptr("tok-dev"), ptr(developerSubject), ptr("secret")
	if _, err := e.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) renewed(a store.AgentWorktree) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), "update agent_worktree set commissioned_token_subject = 'tok-renewed' where id = $1", a.ID); err != nil {
		e.t.Fatal(err)
	}
}

// held are the items the agent has an open claim on.
func (e *env) held(agent uuid.UUID) []string {
	e.t.Helper()
	claims, err := e.q.ListOpenStandingClaimsByAgent(context.Background(), agent)
	if err != nil {
		e.t.Fatal(err)
	}
	out := []string{}
	for _, c := range claims {
		out = append(out, *c.EntityID)
	}
	slices.Sort(out)
	return out
}

// who is a holder as qits-projects writes it; "" is null.
type who struct{ name, typ, id string }

func (w who) fields(name, typ, id string) map[string]any {
	null := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	return map[string]any{name: null(w.name), typ: null(w.typ), id: null(w.id)}
}

// quietEnv is an env whose service runs no standing pass: the test runs them.
func quietEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, func(s *agents.Service) { s.Projects = nil })
}

// moves sends EntityAssigned events of one item to the listener.
func (e *env) moves() func(from, to who) {
	var standing eventstream.Listener
	for _, l := range e.svc.Listeners() {
		if l.ConsumerID == agents.StandingAgentsID {
			standing = l
		}
	}
	at, n := time.Now().Truncate(time.Microsecond), 0
	return func(from, to who) {
		e.t.Helper()
		n++
		at = at.Add(time.Second)
		body := map[string]any{"entityId": "01a250f3-0000-7000-8000-0000000e0001", "projectId": projectID, "projectSlug": "qits", "number": 100, "qualifiedId": "qits-100",
			"archetype": "TICKET", "title": "Do thing", "changedBy": "alice", "changedByName": "Alice", "assignedAt": at}
		for k, v := range from.fields("previousAssignee", "previousAssigneeType", "previousAssigneeId") {
			body[k] = v
		}
		for k, v := range to.fields("assignee", "assigneeType", "assigneeId") {
			body[k] = v
		}
		raw, _ := json.Marshal(body)
		if err := standing.Handle(context.Background(), nil, eventstream.Frame{ID: fmt.Sprintf("ev-%d", n), Name: agents.NameEntityAssigned,
			OccurredAt: at, Payload: string(raw)}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestAnAssignmentMatchesTheAgentByItsID(t *testing.T) {
	e := quietEnv(t)
	dev := e.developer()
	move := e.moves()
	agent := who{"developer", "AGENT", dev.ID.String()}
	nobody := who{}
	expect := func(what string, held bool) {
		t.Helper()
		if got := e.held(dev.ID); (len(got) == 1) != held {
			t.Fatalf("%s: the agent holds %v, want held %v", what, got, held)
		}
	}
	last := nobody
	to := func(what string, next who, held bool) {
		t.Helper()
		move(last, next)
		last = next
		expect(what, held)
	}
	to("the agent", agent, true)
	if a, _ := e.q.GetAgent(context.Background(), dev.ID); !strings.Contains(deref(a.PendingText), "(Alice has assigned qits-100 to you)") {
		t.Fatalf("the agent was told %q", deref(a.PendingText))
	}
	to("a user of the same name", who{"developer", "USER", uuid.NewString()}, false)
	to("a user with the agent's id", who{"developer", "USER", dev.ID.String()}, false)
	to("another agent of the same name", who{"developer", "AGENT", uuid.NewString()}, false)
	to("a type without an id", who{"developer", "AGENT", ""}, false)
	to("the id in capitals, another name", who{"dev", "AGENT", strings.ToUpper(dev.ID.String())}, true)
	to("nobody", nobody, false)

	// Without a type and an id the name or the token's subject decides.
	to("the name alone", who{name: "Developer"}, true)
	to("another name alone", who{name: "tester"}, false)
	to("the token's subject alone", who{name: developerSubject}, true)
	to("the name of a user, after the old one", who{"developer", "USER", uuid.NewString()}, false)

	// A new token changes nothing.
	to("the agent again", agent, true)
	e.renewed(dev)
	to("the agent after its renewal", agent, true)
	to("a user after the renewal", who{"alice", "USER", uuid.NewString()}, false)
	to("the agent once more", agent, true)
}

// A successor has the name of an agent that is gone, and none of its items.
func TestASuccessorDoesNotHoldItsPredecessorsItems(t *testing.T) {
	e := quietEnv(t)
	ctx := context.Background()
	old := e.developer()
	if _, err := e.db.Exec(ctx, "update agent_worktree set state = 'REMOVED' where id = $1", old.ID); err != nil {
		t.Fatal(err)
	}
	next := e.insertStanding()
	move := e.moves()
	was, is := who{"developer", "AGENT", old.ID.String()}, who{"developer", "AGENT", next.ID.String()}
	move(who{}, was)
	if got := e.held(next.ID); len(got) != 0 {
		t.Fatalf("the successor holds %v", got)
	}
	move(was, is)
	if got := e.held(next.ID); len(got) != 1 {
		t.Fatalf("the successor holds %v", got)
	}
	// A late event about the predecessor takes nothing from it.
	move(was, who{"alice", "USER", uuid.NewString()})
	if got := e.held(next.ID); len(got) != 1 {
		t.Fatalf("the successor holds %v", got)
	}
}

// A comment and a block reach who holds the item by id, and not a user's namesake.
func TestCommentsAndBlocksFollowTheHolderByID(t *testing.T) {
	e := quietEnv(t)
	ctx := context.Background()
	dev := e.developer()
	move := e.moves()
	n := 0
	told := func() string {
		t.Helper()
		if _, err := e.db.Exec(ctx, "update agent_worktree set pending_text = null where id = $1", dev.ID); err != nil {
			t.Fatal(err)
		}
		n++
		if err := e.svc.OnStandingEntityCommented(ctx, fmt.Sprintf("ev-c-%d", n), agents.EntityCommentedEvent{EntityID: "01a250f3-0000-7000-8000-0000000e0001",
			ProjectID: projectID, QualifiedID: "qits-100", Author: "bob", ChangedBy: ptr("bob")}); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.OnStandingEntityBlockChanged(ctx, fmt.Sprintf("ev-b-%d", n), agents.EntityBlockChangedEvent{EntityID: "01a250f3-0000-7000-8000-0000000d0001",
			ProjectID: projectID, QualifiedID: "qits-50", Blocked: true, ChangedBy: ptr("bob"), NeededBy: []string{"01a250f3-0000-7000-8000-0000000e0001"}}); err != nil {
			t.Fatal(err)
		}
		a, err := e.q.GetAgent(ctx, dev.ID)
		if err != nil {
			t.Fatal(err)
		}
		return deref(a.PendingText)
	}
	user, agent := who{"developer", "USER", uuid.NewString()}, who{"developer", "AGENT", dev.ID.String()}
	move(who{}, user)
	if got := told(); got != "" {
		t.Fatalf("a user's item told the agent %q", got)
	}
	move(user, agent)
	e.renewed(dev)
	if got := told(); !strings.Contains(got, "commented on qits-100") || !strings.Contains(got, "qits-50, which qits-100 needs, was blocked") {
		t.Fatalf("the agent was told %q", got)
	}
}

// heldItem is a work item of the fake qits-projects.
type heldItem struct {
	id string
	who
}

// workServer lists items as qits-projects does; before = the one from before
// the ids, which has none and ignores assigneeId.
func workServer(t *testing.T, before bool, items *[]heldItem) (*agents.ProjectsClient, *[]string) {
	t.Helper()
	asked := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		*asked = append(*asked, r.URL.RawQuery)
		out := []map[string]any{}
		for _, i := range *items {
			if q.Has("assignee") && q.Get("assignee") != i.name || !before && q.Has("assigneeId") && q.Get("assigneeId") != i.who.id {
				continue
			}
			row := map[string]any{"id": i.id, "qualifiedId": i.id, "archetype": "TICKET", "status": "IMPLEMENTING", "assignee": i.name}
			if !before {
				for k, v := range i.fields("assignee", "assigneeType", "assigneeId") {
					row[k] = v
				}
			}
			out = append(out, row)
		}
		if n, err := strconv.Atoi(q.Get("limit")); err == nil && len(out) > n {
			out = out[:n]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entities": out})
	}))
	t.Cleanup(srv.Close)
	return &agents.ProjectsClient{URL: srv.URL}, asked
}

func listed(t *testing.T, c *agents.ProjectsClient, agent uuid.UUID) []string {
	t.Helper()
	items, err := c.ListAssignedWork(t.Context(), "qits", agent, "developer")
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, w := range items {
		out = append(out, w.ID)
	}
	return out
}

func TestTheAssignedWorkIsReadByIDAndByNamesAlone(t *testing.T) {
	agent := uuid.New()
	items := []heldItem{
		{"by-id", who{"developer", "AGENT", agent.String()}},
		{"by-id-other-name", who{"dev", "AGENT", agent.String()}},
		{"name-alone", who{name: "developer"}},
		{"user", who{"developer", "USER", uuid.NewString()}},
		{"predecessor", who{"developer", "AGENT", uuid.NewString()}},
		{"tester", who{name: "tester"}},
		{"nobody", who{}},
	}
	c, _ := workServer(t, false, &items)
	if got := listed(t, c, agent); !slices.Equal(got, []string{"by-id", "by-id-other-name", "name-alone"}) {
		t.Errorf("listed %v", got)
	}

	held, err := c.ListHeldWork(t.Context(), agent)
	if err != nil || len(held) != 2 || held[0].ID != "by-id" || held[1].ID != "by-id-other-name" {
		t.Errorf("held by its id alone: %+v %v", held, err)
	}

	// The qits-projects from before the ids tells names only, and everybody's items for an id.
	c, _ = workServer(t, true, &items)
	if got := listed(t, c, agent); !slices.Equal(got, []string{"by-id", "name-alone", "user", "predecessor"}) {
		t.Errorf("listed %v by the old one", got)
	}

	if held, err := c.ListHeldWork(t.Context(), agent); err != nil || len(held) != 0 {
		t.Errorf("the old one tells nobody by an id, yet: %+v %v", held, err)
	}

	// The lists are read without a limit, so more items than a limited answer holds are all read.
	items = nil
	for i := range 201 {
		items = append(items, heldItem{fmt.Sprintf("item-%d", i), who{"dev", "AGENT", agent.String()}})
	}
	c, asked := workServer(t, false, &items)
	if got := listed(t, c, agent); len(got) != 201 {
		t.Errorf("listed %d of 201", len(got))
	}
	for _, q := range *asked {
		if strings.Contains(q, "limit") {
			t.Errorf("a list was asked for with a limit: %s", q)
		}
	}
}

// Either read failing is an error: the claims on what it leaves out would be released.
func TestHalfReadAssignedWorkIsAnError(t *testing.T) {
	for _, broken := range []string{"assignee", "assigneeId"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has(broken) {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"entities":[]}`))
		}))
		if got, err := (&agents.ProjectsClient{URL: srv.URL}).ListAssignedWork(t.Context(), "qits", uuid.New(), "developer"); err == nil {
			t.Errorf("without the answer for %s: %v", broken, got)
		}
		srv.Close()
	}
}

func TestAStandingPassSettlesTheClaimsByID(t *testing.T) {
	for _, before := range []bool{false, true} {
		t.Run(fmt.Sprintf("before the ids %v", before), func(t *testing.T) {
			e := quietEnv(t)
			dev := e.developer()
			items := []heldItem{
				{"mine", who{"developer", "AGENT", dev.ID.String()}},
				{"name-alone", who{name: "developer"}},
				{"tester", who{"tester", "AGENT", uuid.NewString()}},
			}
			if !before {
				items = append(items, heldItem{"user", who{"developer", "USER", uuid.NewString()}},
					heldItem{"predecessor", who{"developer", "AGENT", uuid.NewString()}})
			}
			client, _ := workServer(t, before, &items)
			svc := e.process(&assignedByClient{&standingProjects{fakeProjects: e.projects, repos: qitsRepos(),
				projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}}}, client})
			pass := func(what string, want ...string) {
				t.Helper()
				svc.ReconcileStandingAgents(context.Background())
				if got := e.held(dev.ID); !slices.Equal(got, want) {
					t.Fatalf("%s: the agent holds %v, want %v", what, got, want)
				}
			}
			pass("the first pass", "mine", "name-alone")
			e.renewed(dev)
			pass("a new token", "mine", "name-alone")
			if before {
				return
			}
			// The name turns out to be a user's.
			items[1].who = who{"developer", "USER", uuid.NewString()}
			pass("a name that got a user's id", "mine")
		})
	}
}

// assignedByClient reads the assigned work with the real client.
type assignedByClient struct {
	*standingProjects
	client *agents.ProjectsClient
}

func (p *assignedByClient) ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]agents.WorkItem, error) {
	return p.client.ListAssignedWork(ctx, project, agentID, name)
}

func qitsRepos() map[string][]lifecycle.Repository {
	return map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}}}
}
