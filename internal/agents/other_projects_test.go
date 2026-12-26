package agents_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent holds items of any project (qits-5428).

const (
	ledgerID   = "00000000-0000-4000-8000-0000000000ff"
	ledgerItem = "01a250f3-0000-7000-8000-0000000f0007" // ledger-7
)

// standingOf is an ACTIVE standing agent of the project, STOPPED, so what it is told stays in its row.
func (e *env) standingOf(project, slug, name string) store.AgentWorktree {
	e.t.Helper()
	now := time.Now().Truncate(time.Microsecond)
	a, err := e.q.InsertStandingAgent(context.Background(), store.InsertStandingAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID,
		ProjectID: &project, ProjectSlug: &slug, AgentName: &name, Surface: ptr(agents.DefaultStandingSurface), Description: ptr("x"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now})
	if err != nil {
		e.t.Fatal(err)
	}
	a.RunState = apigen.AgentRunStateStopped.String()
	id := a.ID.String()
	a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken = ptr("tok-"+id), ptr("subject-"+id), ptr("secret")
	if _, err := e.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		e.t.Fatal(err)
	}
	return a
}

// taken is what the agent was told since the last call.
func (e *env) taken(a store.AgentWorktree) string {
	e.t.Helper()
	got := deref(e.row(a.ID.String()).PendingText)
	e.exec(`update agent_worktree set pending_text = null where id = $1`, a.ID)
	return got
}

func byID(a store.AgentWorktree) who { return who{deref(a.AgentName), "AGENT", a.ID.String()} }

// ofLedger sends an event of ledger-7, or of what more says.
func (e *env) ofLedger(name string, more ...map[string]any) {
	e.t.Helper()
	body := []map[string]any{{"entityId": ledgerItem, "projectId": ledgerID, "projectSlug": "ledger", "number": 7, "qualifiedId": "ledger-7",
		"archetype": "TICKET", "title": "Do", "status": "IMPLEMENTING", "changedBy": "alice", "changedByName": "Alice", "author": "alice", "authorName": "Alice"}}
	if err := e.hear(agents.StandingAgentsID, name, uuid.NewString(), append(body, more...)...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) ledgerMoves(from, to who) {
	e.t.Helper()
	e.ofLedger(agents.NameEntityAssigned, from.fields("previousAssignee", "previousAssigneeType", "previousAssigneeId"),
		to.fields("assignee", "assigneeType", "assigneeId"))
}

func TestAnAgentHoldsAnItemOfAnotherProject(t *testing.T) {
	e := quietEnv(t)
	dev, theirs := e.standingOf(projectID, "qits", "developer"), e.standingOf(ledgerID, "ledger", "developer")
	refs := func(want ...string) {
		t.Helper()
		if got := e.tokens.minted[*dev.CommissionedTokenID]; !slices.Equal(got, want) {
			t.Errorf("the token's refs are %v, want %v", got, want)
		}
	}
	told := func(what, want string) {
		t.Helper()
		if got := e.taken(dev); want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s: the agent was told %q, want %q", what, got, want)
		}
		if got := e.taken(theirs); got != "" {
			t.Errorf("%s: the namesake was told %q", what, got)
		}
	}

	e.ledgerMoves(who{}, byID(dev))
	told("assigned", "(Alice has assigned ledger-7 to you)")
	refs("refs/heads/ticket/ledger-7", "refs/heads/ticket/ledger-7-*")
	if got := e.held(theirs.ID); len(got) != 0 {
		t.Errorf("the namesake holds %v", got)
	}

	e.ofLedger(agents.NameEntityCommented)
	told("a comment", "(Alice just commented on ledger-7)")
	need := map[string]any{"entityId": eventNeed, "number": 50, "qualifiedId": "ledger-50", "neededBy": []string{ledgerItem}, "neededByQualifiedIds": []string{"ledger-7"}}
	e.ofLedger(agents.NameEntityBlockChanged, need, map[string]any{"blocked": true})
	told("a need blocked", "(ledger-50, which ledger-7 needs, was blocked by Alice)")
	e.ofLedger(agents.NameEntityAssigned, need, who{"bob", "USER", uuid.NewString()}.fields("assignee", "assigneeType", "assigneeId"))
	told("a need assigned", "(ledger-50, which ledger-7 needs, was assigned to bob by Alice)")

	// Its branch, in a repository of either project.
	for _, project := range []string{"ledger", "qits"} {
		e.delivered(map[string]any{"projectSlug": project, "branch": "ticket/ledger-7", "step": "FAILED", "failure": "CI", "foldSha": "f" + project})
		told("a branch of "+project, "fyi: your ticket/ledger-7 failed")
	}

	moved := func(status, before string) {
		t.Helper()
		e.ofLedger(agents.NameEntityTransitioned, map[string]any{"entities": []any{map[string]any{"entityId": ledgerItem, "qualifiedId": "ledger-7",
			"status": status, "statusBefore": before}}})
	}
	moved("DONE", "VERIFIED")
	refs()
	moved("VERIFIED", "DONE")
	refs("refs/heads/ticket/ledger-7", "refs/heads/ticket/ledger-7-*")

	e.taken(dev)
	e.ledgerMoves(byID(dev), who{"bob", "USER", uuid.NewString()})
	told("taken over", "(Alice has assigned ledger-7 to bob: stop working on it")
	refs()
}

// A name alone is an agent of the item's project.
func TestANameAloneIsOfTheItemsProject(t *testing.T) {
	e := quietEnv(t)
	dev, theirs := e.standingOf(projectID, "qits", "developer"), e.standingOf(ledgerID, "ledger", "developer")
	holds := func(what string, a, b int) {
		t.Helper()
		if got, other := e.held(dev.ID), e.held(theirs.ID); len(got) != a || len(other) != b {
			t.Fatalf("%s: they hold %v and %v", what, got, other)
		}
	}
	alone := who{name: "developer"}
	e.ledgerMoves(who{}, alone)
	holds("the name alone", 0, 1)
	e.ledgerMoves(alone, byID(dev))
	holds("then the other project's agent", 1, 0)
	e.taken(dev)
	e.ledgerMoves(byID(dev), alone)
	holds("and the name alone again", 0, 1)
	if got := e.taken(dev); !strings.Contains(got, "stop working on it") {
		t.Errorf("the agent that lost it was told %q", got)
	}
}

func TestWhomAMentionReaches(t *testing.T) {
	doors := map[string]func(e *env, name string){
		"a comment": func(e *env, name string) {
			e.ofLedger(agents.NameEntityCommented, map[string]any{"mentions": []string{name}, "entityId": eventNeed, "qualifiedId": "ledger-8",
				"rootEntityId": ledgerItem, "rootQualifiedId": "ledger-7"})
		},
		"a review thread": func(e *env, name string) {
			e.commented(map[string]any{"projectSlug": "ledger", "commentId": uuid.NewString(), "mentions": []string{name},
				"anchorBranches": []any{map[string]any{"branch": "ticket/ledger-7", "workQualifiedId": "ledger-7"}}})
		},
	}
	for door, mention := range doors {
		t.Run(door, func(t *testing.T) {
			e := newEnvWith(t, func(s *agents.Service) {})
			e.projects.set(func(f *fakeProjects) {
				f.items["ledger-7"] = agents.WorkItem{ID: ledgerItem, QualifiedID: "ledger-7", ProjectID: ledgerID, ProjectSlug: "ledger"}
			})
			public := uuid.NewString()
			all := map[string]store.AgentWorktree{
				"qits developer": e.standingOf(projectID, "qits", "developer"), "ledger developer": e.standingOf(ledgerID, "ledger", "developer"),
				"qits tester": e.standingOf(projectID, "qits", "tester"), "public tester": e.standingOf(public, "public", "tester"),
				"qits writer": e.standingOf(projectID, "qits", "writer")}
			reaches := func(what, name string, want ...string) {
				t.Helper()
				mention(e, name)
				got := []string{}
				for n, a := range all {
					if e.taken(a) != "" {
						got = append(got, n)
					}
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s: @%s reached %v, want %v", what, name, got, want)
				}
			}
			reaches("nobody holds it", "developer", "ledger developer")
			reaches("two elsewhere have the name", "tester")
			reaches("the one of the name", "Writer", "qits writer")
			reaches("nobody's name", "nobody")
			holds := func(name string) {
				t.Helper()
				if _, err := e.q.InsertStandingClaim(t.Context(), store.InsertStandingClaimParams{ID: uuid.New(), AgentID: all[name].ID, EntityID: ptr(ledgerItem),
					QualifiedID: "ledger-7", Archetype: "TICKET", Title: "x", ClaimedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			holds("qits developer")
			reaches("one elsewhere holds it", "developer", "ledger developer", "qits developer")
			if door == "a comment" {
				return // who holds the root hears of every comment
			}
			holds("qits tester")
			reaches("one of the two elsewhere holds it", "tester", "qits tester")
		})
	}
}

// Who filed an item hears that it is blocked, in whatever project it is.
func TestAFilerHearsOfItsItemInAnotherProject(t *testing.T) {
	e := quietEnv(t)
	dev := e.standingOf(projectID, "qits", "developer")
	e.ofLedger(agents.NameEntityBlockChanged, map[string]any{"blocked": true, "createdBy": *dev.CommissionedTokenSubject})
	if got := e.taken(dev); !strings.Contains(got, "(ledger-7, which you filed, was blocked by Alice)") {
		t.Errorf("told %q", got)
	}
}

// An event that says no readable id builds none from the agent's project.
func TestAnItemIsNamedByItsOwnProject(t *testing.T) {
	e := quietEnv(t)
	dev := e.standingOf(projectID, "qits", "developer")
	assigned := func(more map[string]any) {
		t.Helper()
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"qualifiedId": ""}, more, byID(dev).fields("assignee", "assigneeType", "assigneeId"))
	}
	assigned(map[string]any{"projectSlug": ""})
	if got := e.held(dev.ID); len(got) != 0 {
		t.Errorf("a claim was made on %v without its readable id", got)
	}
	assigned(nil)
	claims, err := e.q.ListOpenStandingClaimsByAgent(t.Context(), dev.ID)
	if err != nil || len(claims) != 1 || claims[0].QualifiedID != "ledger-7" {
		t.Errorf("the claims %+v %v", claims, err)
	}
}

// A pass keeps the claims on items of every project, and releases none by an answer that is not whole.
func TestAPassSettlesTheItemsOfEveryProject(t *testing.T) {
	e := quietEnv(t)
	dev := e.standingOf(projectID, "qits", "developer")
	var answer http.HandlerFunc
	whole := `{"entities":[{"id":"` + ledgerItem + `","qualifiedId":"ledger-7","projectSlug":"ledger","archetype":"EPIC","status":"IMPLEMENTING","assignee":"developer","assigneeType":"AGENT","assigneeId":"` + dev.ID.String() + `"}]}`
	says := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/projects/api/work" && r.URL.Query().Get("assigneeId") == dev.ID.String():
			answer(w, r)
		case r.URL.Path == "/projects/api/projects/qits/work" && r.URL.Query().Get("assignee") == "developer":
			_, _ = io.WriteString(w, `{"entities":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	svc := e.process(&assignedByClient{&standingProjects{fakeProjects: e.projects, repos: qitsRepos(),
		projects: []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "x"}}}}},
		&agents.ProjectsClient{URL: srv.URL}})
	pass := func(what string, a http.HandlerFunc, want ...string) {
		t.Helper()
		answer = a
		svc.ReconcileStandingAgents(t.Context())
		if got := e.held(dev.ID); !slices.Equal(got, want) {
			t.Fatalf("%s: the agent holds %v, want %v", what, got, want)
		}
	}
	pass("the first pass", says(200, whole), ledgerItem)
	if got := e.tokens.minted[*dev.CommissionedTokenID]; !slices.Equal(got, []string{"refs/heads/epic/ledger-7", "refs/heads/epic/ledger-7-*"}) {
		t.Errorf("refs %v", got)
	}
	pass("404", says(404, `{}`), ledgerItem)
	pass("405", says(405, ""), ledgerItem)
	pass("500", says(500, ""), ledgerItem)
	pass("cut", says(200, whole[:len(whole)-3]), ledgerItem)
	pass("no entities", says(200, `{}`), ledgerItem)
	pass("too large", says(200, whole+strings.Repeat(" ", 4<<20)), ledgerItem)

	// A claim an event opens while the list is read is not in that list, and stays.
	during := uuid.NewString()
	pass("a claim opened meanwhile", func(w http.ResponseWriter, r *http.Request) {
		if _, err := e.q.InsertStandingClaim(context.Background(), store.InsertStandingClaimParams{ID: uuid.New(), AgentID: dev.ID, EntityID: &during,
			QualifiedID: "ledger-9", Archetype: "TICKET", Title: "x", ClaimedAt: time.Now()}); err != nil {
			t.Error(err)
		}
		says(200, `{"entities":[]}`)(w, r)
	}, during)
	pass("nothing held", says(200, `{"entities":[]}`))
}

func TestAnAnswerThatIsTooLargeSaysSo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"entities":[]}`+strings.Repeat(" ", 4<<20))
	}))
	defer srv.Close()
	_, err := (&agents.ProjectsClient{URL: srv.URL}).ListAssignedWork(t.Context(), "qits", uuid.New(), "developer")
	if err == nil || !strings.Contains(err.Error(), "refused for its size") {
		t.Error(err)
	}
}
