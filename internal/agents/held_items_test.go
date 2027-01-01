package agents_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A dispatched agent holds further items, of any project (qits-5430).

const ownItem = "01a250f3-0000-7000-8000-0000000e5347" // qits-5347

var (
	ownRefs    = []string{"refs/heads/ticket/qits-5347", "refs/heads/ticket/qits-5347-*"}
	ledgerRefs = []string{"refs/heads/ticket/ledger-7", "refs/heads/ticket/ledger-7-*"}
	bothRefs   = slices.Concat(ownRefs, ledgerRefs)
)

// knowsHeldItems: qits-projects knows qits-5347 and ledger-7.
func (e *env) knowsHeldItems() {
	e.projects.set(func(f *fakeProjects) {
		f.byEither = true
		f.items["qits-5347"] = agents.WorkItem{ID: ownItem, QualifiedID: "qits-5347", ProjectID: projectID, ProjectSlug: "qits", Status: "IMPLEMENTING"}
		f.items["ledger-7"] = agents.WorkItem{ID: ledgerItem, QualifiedID: "ledger-7", ProjectID: ledgerID, ProjectSlug: "ledger", Status: "IMPLEMENTING"}
	})
}

// dispatched is the agent of qits-5347 with its token, STOPPED, so what it is told stays in its row.
func dispatched(t *testing.T) (*env, store.AgentWorktree) {
	t.Helper()
	e := newEnv(t)
	e.knowsHeldItems()
	id := e.dispatch("qits-5347", "go").Agent.AgentID
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.RunState, a.PendingText = apigen.AgentRunStateStopped.String(), nil
	})
	return e, e.row(id)
}

func workWho(a store.AgentWorktree) who { return who{"qits-5347", "AGENT", a.ID.String()} }

// tokenRefs are the Git refs qits-idp was given last for the agent's token.
func (e *env) tokenRefs(a store.AgentWorktree) []string {
	e.tokens.mu.Lock()
	defer e.tokens.mu.Unlock()
	if synced, ok := e.tokens.minted[deref(e.row(a.ID.String()).CommissionedTokenID)]; ok {
		return synced
	}
	return e.tokens.minted[a.ID.String()]
}

func (e *env) wantRefs(what string, a store.AgentWorktree, want []string) {
	e.t.Helper()
	if got := e.tokenRefs(a); !slices.Equal(got, want) {
		e.t.Errorf("%s: the token's refs are %v, want %v", what, got, want)
	}
}

func (e *env) wantTold(what string, a store.AgentWorktree, want string) {
	e.t.Helper()
	if want != "" {
		want = notify.WrapNotification(want)
	}
	if got := e.taken(a); got != want {
		e.t.Errorf("%s: the agent was told %q, want %q", what, got, want)
	}
}

// ledgerBecomes sends the EntityTransitioned of ledger-7.
func (e *env) ledgerBecomes(status, before string) {
	e.t.Helper()
	e.ofLedger(agents.NameEntityTransitioned, map[string]any{"entities": []any{map[string]any{"entityId": ledgerItem, "qualifiedId": "ledger-7",
		"status": status, "statusBefore": before}}})
}

func heldLedger(a store.AgentWorktree, status string) agents.WorkItem {
	return agents.WorkItem{ID: ledgerItem, QualifiedID: "ledger-7", ProjectID: ledgerID, ProjectSlug: "ledger", Status: status, Archetype: "TICKET",
		Title: "Do", Assignee: ptr("qits-5347"), AssigneeType: ptr("AGENT"), AssigneeID: ptr(a.ID.String())}
}

func (e *env) atProjects(a store.AgentWorktree, items ...agents.WorkItem) {
	own := heldLedger(a, "IMPLEMENTING")
	own.ID, own.QualifiedID, own.ProjectID, own.ProjectSlug = ownItem, "qits-5347", projectID, "qits"
	e.projects.set(func(f *fakeProjects) {
		f.held = map[string][]agents.WorkItem{a.ID.String(): append([]agents.WorkItem{own}, items...)}
	})
}

func TestADispatchedAgentHoldsAFurtherItem(t *testing.T) {
	e, a := dispatched(t)
	e.wantRefs("dispatched", a, ownRefs)

	e.ledgerMoves(who{}, workWho(a))
	e.wantTold("assigned", a, "(Alice has assigned ledger-7 to you)")
	e.wantRefs("assigned", a, bothRefs)

	e.ofLedger(agents.NameEntityCommented)
	e.wantTold("a comment", a, "(Alice just commented on ledger-7)")
	need := map[string]any{"entityId": eventNeed, "number": 50, "qualifiedId": "ledger-50", "neededBy": []string{ledgerItem}, "neededByQualifiedIds": []string{"ledger-7"}}
	e.ofLedger(agents.NameEntityBlockChanged, need, map[string]any{"blocked": true})
	e.wantTold("a need blocked", a, "(ledger-50, which ledger-7 needs, was blocked by Alice)")
	e.ofLedger(agents.NameEntityBlockChanged, map[string]any{"blocked": true})
	e.wantTold("itself blocked, which no holder is told", a, "")

	// Its branch, in a repository of either project, and the agent's own branch in the other project.
	for _, project := range []string{"ledger", "qits"} {
		e.delivered(map[string]any{"projectSlug": project, "branch": "ticket/ledger-7", "step": "FAILED", "failure": "CI", "foldSha": "f" + project})
		e.wantTold("a branch of "+project, a, "fyi: your ticket/ledger-7 failed its build in invoices-service-rr-7")
	}
	e.delivered(map[string]any{"projectSlug": "ledger", "branch": "ticket/qits-5347", "step": "FAILED", "failure": "CI", "foldSha": "own"})
	e.wantTold("its own branch in the other project", a, "fyi: your ticket/qits-5347 failed its build in invoices-service-rr-7")

	e.ledgerBecomes("DONE", "VERIFIED")
	e.wantRefs("closed", a, ownRefs)
	e.ledgerBecomes("VERIFIED", "DONE")
	e.wantRefs("open again", a, bothRefs)

	e.taken(a)
	e.ledgerMoves(workWho(a), toBob)
	e.wantTold("taken over", a, "(Alice has assigned ledger-7 to bob"+stopWorking)
	e.wantRefs("taken over", a, ownRefs)
}

// The events of the item it was dispatched on, or of one below it, make no claim and give no notice here.
func TestTheOwnItemIsNoFurtherOne(t *testing.T) {
	e, a := dispatched(t)
	own := map[string]any{"entityId": ownItem, "projectId": projectID, "projectSlug": "qits", "number": 5347, "qualifiedId": "qits-5347"}
	quiet := func(what string) {
		t.Helper()
		e.wantTold(what, a, "")
		e.wantRefs(what, a, ownRefs)
		if got := e.held(a.ID); len(got) != 0 {
			t.Errorf("%s: a claim on %v", what, got)
		}
	}
	e.ofLedger(agents.NameEntityAssigned, own, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	quiet("assigned")
	byUUID := map[string]any{"qualifiedId": ""}
	e.ofLedger(agents.NameEntityAssigned, own, byUUID, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	quiet("assigned by the UUID alone")
	e.ofLedger(agents.NameEntityCommented, own) // qits-projects tells the agent itself, by the item
	quiet("commented on")
	e.ofLedger(agents.NameEntityBlockChanged, own, map[string]any{"blocked": true})
	quiet("blocked")
	e.atProjects(a)
	e.svc.ReconcileStandingAgents(t.Context())
	quiet("a pass")

	// A further item that needs the own one does not make its moves a notice either.
	e.ledgerMoves(who{}, workWho(a))
	e.taken(a)
	needed := map[string]any{"neededBy": []string{ledgerItem}, "neededByQualifiedIds": []string{"ledger-7"}}
	e.ofLedger(agents.NameEntityBlockChanged, own, needed, map[string]any{"blocked": true})
	e.wantTold("blocked, and needed", a, "")
	e.ofLedger(agents.NameEntityCommented, own, needed)
	e.wantTold("commented on, and needed", a, "")

	// Taken away: told once, and the refs stay as they are today.
	e.ofLedger(agents.NameEntityAssigned, own, workWho(a).fields("previousAssignee", "previousAssigneeType", "previousAssigneeId"),
		toBob.fields("assignee", "assigneeType", "assigneeId"))
	e.wantTold("taken over", a, "(Alice has assigned qits-5347 to bob"+stopWorking)
	e.wantRefs("taken over", a, bothRefs)
}

func TestAPassSettlesTheFurtherItemsOfADispatchedAgent(t *testing.T) {
	e, a := dispatched(t)
	pass := func() { t.Helper(); e.svc.ReconcileStandingAgents(t.Context()); e.idle() }

	e.atProjects(a, heldLedger(a, "IMPLEMENTING"))
	pass()
	e.wantTold("a missed assignment", a, "(Somebody has assigned ledger-7 to you)")
	e.wantRefs("a missed assignment", a, bothRefs)
	e.ledgerMoves(who{}, workWho(a)) // the event is late, not lost
	pass()
	e.wantTold("said already", a, "")

	// An outage of qits-projects takes nothing.
	e.projects.set(func(f *fakeProjects) { f.held, f.workErr = nil, errors.New("qits-projects did not answer") })
	pass()
	e.wantRefs("qits-projects away", a, bothRefs)
	if len(e.held(a.ID)) != 1 {
		t.Error("an outage released the claim")
	}
	e.projects.set(func(f *fakeProjects) { f.workErr = nil })

	// One of qits-idp leaves the token as it is, and a later pass tries again.
	e.atProjects(a, heldLedger(a, "DONE"))
	e.tokens.mu.Lock()
	e.tokens.fail = true
	e.tokens.mu.Unlock()
	pass()
	e.wantRefs("qits-idp away", a, bothRefs)
	e.tokens.mu.Lock()
	e.tokens.fail = false
	e.tokens.mu.Unlock()
	pass()
	e.wantRefs("closed", a, ownRefs)

	e.atProjects(a, heldLedger(a, "IMPLEMENTING"))
	pass()
	e.wantRefs("open again", a, bothRefs)
	e.atProjects(a)
	pass()
	e.wantRefs("a missed reassignment", a, ownRefs)
}

func TestEveryTokenOfADispatchedAgentHasTheRefsOfItsItems(t *testing.T) {
	e, a := dispatched(t)
	e.ledgerMoves(who{}, workWho(a))
	minted := func(what string) {
		t.Helper()
		e.tokens.mu.Lock()
		got := e.tokens.minted[a.ID.String()]
		e.tokens.mu.Unlock()
		if !slices.Equal(got, bothRefs) {
			t.Errorf("%s: minted with %v", what, got)
		}
	}
	// The row's refs are from before the claim, as when qits-idp did not take the new ones.
	stale := ptr(`["refs/heads/ticket/qits-5347","refs/heads/ticket/qits-5347-*"]`)
	e.tokens.set(func(f *fakeTokens) { f.minted = map[string][]string{} })
	e.setAgent(a.ID.String(), func(a *store.AgentWorktree) { a.GitRefs = stale })
	if _, err := e.svc.RenewToken(t.Context(), a.ID, true, "alice"); err != nil {
		t.Fatal(err)
	}
	minted("a renewal")
	e.tokens.set(func(f *fakeTokens) {
		if got, again := f.minted[deref(e.row(a.ID.String()).CommissionedTokenID)]; again {
			t.Errorf("the new token was given its refs again: %v", got)
		}
	})

	// The start mints for an agent without a token.
	id := a.ID.String()
	e.tokens.set(func(f *fakeTokens) { f.minted = map[string][]string{} })
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.CommissionedTokenID, a.CommissionedToken, a.CommissionedTokenSubject = nil, nil, nil
		a.GitRefs, a.RunState = stale, apigen.AgentRunStateRunning.String()
	})
	e.up(*e.row(id).WorkspaceID)
	e.pass()
	minted("a mint")
	if e.startRequest(id).Env["QITS_TOKEN"] == "" {
		t.Error("started without its token")
	}
	e.ledgerMoves(workWho(a), toBob)
	e.wantRefs("taken over", a, ownRefs)
}

func TestWorkGitRefs(t *testing.T) {
	now := func(refs ...string) []string { return refs }
	open := store.StandingAgentClaim{QualifiedID: "ledger-7", Archetype: "TICKET"}
	released := open
	released.ReleasedAt = ptr(open.ClaimedAt)
	own := released
	own.QualifiedID = "qits-5347"
	for name, c := range map[string]struct {
		now    []string
		claims []store.StandingAgentClaim
		want   []string
	}{
		"no claims":                          {ownRefs, nil, ownRefs},
		"no refs at all":                     {nil, nil, nil},
		"an open one":                        {ownRefs, []store.StandingAgentClaim{open}, bothRefs},
		"there already":                      {bothRefs, []store.StandingAgentClaim{open}, bothRefs},
		"a released one":                     {bothRefs, []store.StandingAgentClaim{released}, ownRefs},
		"released and open again":            {bothRefs, []store.StandingAgentClaim{released, open}, bothRefs},
		"a ref no claim explains stays":      {now("refs/heads/task/x"), []store.StandingAgentClaim{released}, now("refs/heads/task/x")},
		"a claim on its own branch released": {ownRefs, []store.StandingAgentClaim{own}, ownRefs},
	} {
		if got := agents.WorkGitRefs(c.now, "ticket/qits-5347", c.claims); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// puts are the project lists the daemon was asked to make worktrees for.
func (e *env) puts(id string) [][]any {
	var out [][]any
	for _, c := range e.daemon.callsTo(http.MethodPut, "agent-worktrees/"+id+"/projects") {
		list, _ := c.body["projects"].([]any)
		out = append(out, list)
	}
	return out
}

func (e *env) wantPuts(what, id string, want ...[]any) {
	e.t.Helper()
	e.idle()
	if got := e.puts(id); !reflect.DeepEqual(got, want) {
		e.t.Errorf("%s: the daemon was asked for %v, want %v", what, got, want)
	}
}

// hearNow is hear for a test that is inside a pass, or holds the daemon: it does not wait until all is idle.
func (e *env) hearNow(name string, bodies ...map[string]any) error {
	body := map[string]any{}
	for _, b := range bodies {
		maps.Copy(body, b)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	for _, l := range e.svc.Listeners() {
		if l.ConsumerID == agents.StandingAgentsID {
			return l.Handle(context.Background(), nil, eventstream.Frame{ID: uuid.NewString(), Name: name, OccurredAt: time.Now(), Payload: string(raw)})
		}
	}
	return errors.New("no listener")
}

// onPut answers the PUT of the projects, and any other call as ever.
func (e *env) onPut(answer func(c call) (*daemonhost.Answer, error)) {
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.method == http.MethodPut {
			return answer(c)
		}
		return nil, nil
	})
}

func TestTheDaemonIsToldTheOtherProjects(t *testing.T) {
	e := newEnv(t)
	e.knowsHeldItems()
	id, slot := e.placed("qits-5347", "go")
	a := e.row(id)
	if got := e.startRequest(id).Projects; len(got) != 0 {
		t.Errorf("the start names %v for an item of the workspace's own project", got)
	}
	e.onPut(func(c call) (*daemonhost.Answer, error) {
		return answer(200, `{"worktrees":[{"projectSlug":"ledger","directory":"/workspace/agents/`+id+`/ledger-ledger"}]}`), nil
	})
	of := func(qid string) map[string]any {
		return map[string]any{"entityId": uuid.NewString(), "qualifiedId": qid}
	}
	assign := func(item map[string]any) {
		t.Helper()
		e.ofLedger(agents.NameEntityAssigned, item, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	}
	assign(map[string]any{"entityId": uuid.NewString(), "qualifiedId": "qits-6", "projectId": projectID, "projectSlug": "qits"})
	e.wantPuts("an item of its own project", id)
	assign(nil)
	e.wantPuts("an item of another project", id, []any{"ledger"})
	assign(of("ledger-8"))
	e.wantPuts("a second one of that project", id, []any{"ledger"})

	// Each start names them all, once and sorted.
	assign(of("a-b-3"))
	e.svc.Forget(a.ID)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"a-b", "ledger"}) {
		t.Errorf("the start names %v", got)
	}
	e.wantPuts("what the start named", id)

	// An item that is assigned while the daemon starts the agent is asked for afterwards.
	e.svc.Forget(a.ID)
	e.daemon.forget()
	var once sync.Once
	e.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.row == slot {
			once.Do(func() {
				if err := e.hearNow(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "public-9", "projectSlug": "public",
					"number": 9, "archetype": "TICKET", "title": "x"}, workWho(a).fields("assignee", "assigneeType", "assigneeId")); err != nil {
					t.Error(err)
				}
			})
		}
		return nil, nil
	})
	e.pass()
	e.wantPuts("during the start", id, []any{"a-b", "ledger", "public"})
}

func TestAnItemOfAnotherProjectThanTheWorkspacesIsNamedToo(t *testing.T) {
	e := newEnv(t)
	e.knowsHeldItems()
	id, _ := e.placed("ledger-7", "go") // in a checkout of qits
	if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"ledger"}) {
		t.Errorf("the start names %v", got)
	}
}

// Whatever becomes of the PUT, the assignment stands, and nobody asks in a loop.
func TestAFailedPutOfTheProjectsFailsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		answer *daemonhost.Answer
		err    error
		again  bool // asked again for the next item
	}{
		"an older daemon":                {answer(405, `{"message":"Method not allowed"}`), nil, false},
		"one without the endpoint":       {answer(404, `{"message":"No such endpoint"}`), nil, false},
		"one that does not know it":      {answer(404, `{"code":"NO_SUCH_AGENT","message":"No such agent"}`), nil, true},
		"one that fails":                 {answer(500, `{}`), nil, true},
		"one that goes":                  {nil, errors.New("the tunnel broke"), true},
		"one that could not make it":     {answer(200, `{"worktrees":[]}`), nil, true},
		"one that answers something odd": {answer(200, `[`), nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.knowsHeldItems()
			id, slot := e.placed("qits-5347", "go")
			a := e.row(id)
			release := make(chan struct{})
			e.onPut(func(call) (*daemonhost.Answer, error) { <-release; return c.answer, c.err })
			// The handler answers while the daemon still works.
			if err := e.hearNow(agents.NameEntityAssigned, map[string]any{"entityId": ledgerItem, "qualifiedId": "ledger-7", "projectSlug": "ledger", "number": 7,
				"archetype": "TICKET", "title": "x"}, workWho(a).fields("assignee", "assigneeType", "assigneeId")); err != nil {
				t.Fatal(err)
			}
			close(release)
			e.wantPuts("assigned", id, []any{"ledger"})
			e.wantRefs("assigned", a, bothRefs)
			e.pass()
			e.pass()
			e.wantPuts("two passes later", id, []any{"ledger"})

			e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "ledger-8"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
			want := [][]any{{"ledger"}}
			if c.again {
				want = append(want, []any{"ledger"})
			}
			e.wantPuts("the next item", id, want...)

			if !c.again { // a new daemon is asked again
				e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
				e.idle()
				e.pass()
				if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"ledger"}) {
					t.Errorf("the start after a new connection names %v", got)
				}
				e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "public-9"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
				e.wantPuts("a new daemon", id, []any{"ledger"}, []any{"ledger", "public"})
			}
		})
	}
}

func TestAPushIsRecordedInItsProject(t *testing.T) {
	e := newEnvWith(t, func(s *agents.Service) {
		s.Projects = reposByProject{s.Projects, map[string][]lifecycle.Repository{
			"qits":   {{ID: "qits-shared", Name: "shared", ProjectSlug: "qits"}},
			"ledger": {{ID: "ledger-shared", Name: "shared", ProjectSlug: "ledger"}, {Name: "ledger-ledger"}, {ID: "ledger-invoices", Name: "invoices"}},
		}}
	})
	e.knowsHeldItems()
	id, slot := e.placed("qits-5347", "go")
	for i, c := range []struct {
		project    *string
		repository string
		want       string
	}{
		{nil, "invoices", repoID},
		{nil, "shared", "qits-shared"},
		{ptr("qits"), "shared", "qits-shared"},
		{ptr("qits"), "invoices", repoID},
		{ptr("ledger"), "shared", "ledger-shared"},
		{ptr("ledger"), "ledger-ledger", "ledger/ledger-ledger"},
		{ptr("ledger"), "invoices", "ledger-invoices"}, // the name of the agent's own repository
		{ptr("ledger"), "unknown", ""},
		{ptr("nowhere"), "shared", ""},
	} {
		branch := "ticket/qits-5347-" + string(rune('a'+i))
		e.sent(slot, daemonproto.AgentBranchPushed{AgentID: &id, Repository: &c.repository, Branch: &branch, SHA: ptr("abc"), ProjectSlug: c.project})
		kept, err := e.q.ListAgentBranches(t.Context(), uuid.MustParse(id))
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, b := range kept {
			if b.Branch == branch {
				got = b.Repository().Key()
			}
		}
		if got != c.want {
			t.Errorf("%s of %s was recorded in %q, want %q", c.repository, deref(c.project), got, c.want)
		}
	}
}

// reposByProject lists each project's own repositories.
type reposByProject struct {
	agents.Projects
	of map[string][]lifecycle.Repository
}

func (p reposByProject) Repositories(_ context.Context, project string) ([]lifecycle.Repository, error) {
	return p.of[project], nil
}

func TestARefusedPushNamesAnotherProject(t *testing.T) {
	e, a := dispatched(t)
	slot := *a.WorkspaceID
	send := func(project *string) string {
		t.Helper()
		m := refusedPush(a.ID.String(), "ticket/ledger-7", "cafebabe")
		m.ProjectSlug = project
		e.sent(slot, m)
		return e.taken(a)
	}
	if got := send(nil); !strings.Contains(got, "in invoices at cafebabe") {
		t.Errorf("without a project: %q", got)
	}
	if got := send(ptr("qits")); got != "" {
		t.Errorf("its own project, said again by a newer daemon: %q", got)
	}
	if got := send(ptr("ledger")); !strings.Contains(got, "in invoices of the project ledger at cafebabe") {
		t.Errorf("the namesake of another project: %q", got)
	}
	if got := send(ptr("ledger")); got != "" {
		t.Errorf("said twice: %q", got)
	}
}

// An ad-hoc agent keeps what its items gave it, and its daemon learns the other projects.
func TestAnAdhocAgentsDaemonIsToldTheOtherProjects(t *testing.T) {
	e := newAdhocEnv(t)
	e.knowsHeldItems()
	a := e.runningAdhoc("fox")
	row := e.row(a.AgentID)
	if got := e.startRequest(a.AgentID).Projects; len(got) != 0 {
		t.Errorf("without an item the start names %v", got)
	}
	e.ledgerMoves(who{}, byID(row))
	e.wantPuts("assigned", a.AgentID, []any{"ledger"})
	own := []string{"refs/heads/external/fox", "refs/heads/external/fox-*"}
	e.wantRefs("assigned", row, slices.Concat(own, ledgerRefs))
	e.projects.set(func(f *fakeProjects) { f.workErr = errors.New("qits-projects did not answer") })
	e.svc.ReconcileStandingAgents(t.Context())
	e.wantRefs("qits-projects away", row, slices.Concat(own, ledgerRefs))

	if _, err := e.svc.RenewToken(t.Context(), row.ID, true, "alice"); err != nil {
		t.Fatal(err)
	}
	e.sent(a.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &a.AgentID, CommandID: row.CommandID})
	e.wantRefs("renewed", row, slices.Concat(own, ledgerRefs))
	if _, err := e.svc.StartAdhoc(t.Context(), agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	if got := e.startRequest(a.AgentID).Projects; !slices.Equal(got, []string{"ledger"}) {
		t.Errorf("the next start names %v", got)
	}
}

// A project's own agent, such as the desk, has no items here: nothing of it changes, whatever it is assigned.
func TestTheDeskIsLeftAlone(t *testing.T) {
	e := newEnv(t)
	e.knowsHeldItems()
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	e.up(*e.agentRow(desk).WorkspaceID)
	e.pass()
	before := e.agentRow(desk)
	if !e.svc.IsStarted(desk) || deref(before.CommissionedToken) == "" {
		t.Fatal("the desk did not start with its token")
	}
	e.exec(`insert into standing_agent_claim (id, agent_id, entity_id, qualified_id, archetype, title, claimed_at)
		values ($1, $2, $3, 'ledger-7', 'TICKET', 'Do', now())`, uuid.New(), desk, ledgerItem)
	turns := len(e.daemon.turns())
	e.ledgerMoves(who{}, byID(before))
	e.ofLedger(agents.NameEntityCommented)
	e.svc.ReconcileStandingAgents(t.Context())
	e.idle()
	after := e.agentRow(desk)
	if deref(after.CommissionedTokenID) != deref(before.CommissionedTokenID) || deref(after.GitRefs) != deref(before.GitRefs) || deref(after.PendingText) != deref(before.PendingText) {
		t.Errorf("the desk changed: %+v", after)
	}
	e.tokens.set(func(f *fakeTokens) {
		if refs, ok := f.minted[deref(before.CommissionedTokenID)]; ok {
			t.Errorf("its token was given the refs %v", refs)
		}
	})
	if got := len(e.daemon.turns()); got != turns {
		t.Errorf("it was told something: %v", e.daemon.turns()[turns:])
	}
	e.svc.Forget(desk)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(desk.String()).Projects; len(got) != 0 {
		t.Errorf("its start names %v", got)
	}
	e.wantPuts("the desk", desk.String())
}

// syncBuffer is a goroutine-safe bytes.Buffer for capturing slog output in race tests.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMissingProjectsNoOtherProjectsLogsOnceAndStopsUntilReconnect(t *testing.T) {
	var logs syncBuffer
	e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
	e.knowsHeldItems()
	id, slot := e.placed("qits-5347", "go")
	a := e.row(id)
	e.onPut(func(call) (*daemonhost.Answer, error) {
		return answer(200, `{"worktrees":[],"missing":[{"projectSlug":"ledger","code":"NO_OTHER_PROJECTS","reason":"this workspace has no checkouts of other projects"}]}`), nil
	})
	assign := func(qid string) {
		t.Helper()
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": qid}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	}
	assign("ledger-7")
	e.wantPuts("first item", id, []any{"ledger"})
	out := logs.String()
	if strings.Count(out, "the workspace has no checkouts of other projects; it is not asked again") != 1 {
		t.Errorf("expected exactly one INFO log, got:\n%s", out)
	}
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "this workspace has no checkouts of other projects") {
		t.Errorf("expected INFO with daemon reason, got:\n%s", out)
	}
	if strings.Contains(out, "an agent has no worktree yet") {
		t.Errorf("unexpected fallback WARN:\n%s", out)
	}

	// Further items in the same or another project do not ask again or log again.
	assign("ledger-8")
	assign("public-1")
	e.wantPuts("more items on same connection", id, []any{"ledger"})

	// A start on the same connection omits projects.
	e.svc.Forget(a.ID)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(id).Projects; len(got) != 0 {
		t.Errorf("start on same connection named %v, want empty", got)
	}

	// Reconnecting clears the permanent state so the daemon is asked again.
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.svc.Forget(a.ID)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"ledger", "public"}) {
		t.Errorf("start after reconnect named %v, want [ledger public]", got)
	}
	assign("nodes-1")
	e.wantPuts("after reconnect", id, []any{"ledger", "nodes", "public"})
}

func TestMissingProjectsPerProjectSkipsOnlyThatProject(t *testing.T) {
	var logs syncBuffer
	e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
	e.knowsHeldItems()
	id, slot := e.placed("qits-5347", "go")
	a := e.row(id)
	e.onPut(func(c call) (*daemonhost.Answer, error) {
		list, _ := c.body["projects"].([]any)
		var worktrees []map[string]string
		var missing []map[string]string
		for _, raw := range list {
			p, _ := raw.(string)
			if p == "ledger" {
				missing = append(missing, map[string]string{
					"projectSlug": "ledger",
					"code":        "NO_CHECKOUT",
					"reason":      "this workspace has no checkout of project ledger",
				})
			} else {
				worktrees = append(worktrees, map[string]string{
					"projectSlug": p,
					"directory":   "/workspace/agents/" + id + "/" + p + "-" + p,
				})
			}
		}
		if worktrees == nil {
			worktrees = []map[string]string{}
		}
		raw, _ := json.Marshal(map[string]any{"worktrees": worktrees, "missing": missing})
		return answer(200, string(raw)), nil
	})
	assign := func(qid string) {
		t.Helper()
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": qid}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	}
	assign("ledger-7")
	e.wantPuts("missing checkout", id, []any{"ledger"})
	out := logs.String()
	if strings.Count(out, "the workspace cannot make a worktree for a project; it is not asked for it again") != 1 ||
		!strings.Contains(out, "project=ledger") || !strings.Contains(out, "code=NO_CHECKOUT") ||
		!strings.Contains(out, "this workspace has no checkout of project ledger") {
		t.Errorf("expected single WARN with project/code/reason, got:\n%s", out)
	}

	// Another item in ledger is skipped; an item in public is asked without ledger.
	assign("ledger-8")
	e.wantPuts("second ledger item", id, []any{"ledger"})
	assign("public-1")
	e.wantPuts("public item", id, []any{"ledger"}, []any{"public"})
	// Another item in public is already in worktreesIn; an item in nodes asks for nodes (and keeps public).
	assign("public-2")
	e.wantPuts("second public item", id, []any{"ledger"}, []any{"public"})
	assign("nodes-1")
	e.wantPuts("nodes item", id, []any{"ledger"}, []any{"public"}, []any{"nodes", "public"})

	// A start before reconnect skips ledger and asks for nodes and public.
	e.svc.Forget(a.ID)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"nodes", "public"}) {
		t.Errorf("start before reconnect named %v, want [nodes public]", got)
	}

	// Reconnecting clears noProject so ledger is asked again.
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.svc.Forget(a.ID)
	e.daemon.forget()
	e.pass()
	if got := e.startRequest(id).Projects; !slices.Equal(got, []string{"ledger", "nodes", "public"}) {
		t.Errorf("start after reconnect named %v, want [ledger nodes public]", got)
	}
}

func TestMissingProjectsTransientLogsReasonAndRetries(t *testing.T) {
	for _, code := range []string{"MAKING", "FAILED"} {
		t.Run(code, func(t *testing.T) {
			var logs syncBuffer
			e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
			e.knowsHeldItems()
			id, _ := e.placed("qits-5347", "go")
			a := e.row(id)
			reason := "still being made"
			if code == "FAILED" {
				reason = "git worktree add failed: lock exists"
			}
			succeed := false
			e.onPut(func(call) (*daemonhost.Answer, error) {
				if succeed {
					return answer(200, `{"worktrees":[{"projectSlug":"ledger","directory":"/workspace/agents/`+id+`/ledger-ledger"}]}`), nil
				}
				return answer(200, `{"worktrees":[],"missing":[{"projectSlug":"ledger","code":"`+code+`","reason":"`+reason+`"}]}`), nil
			})
			assign := func(qid string) {
				t.Helper()
				e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": qid}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
			}
			assign("ledger-7")
			e.wantPuts("first attempt", id, []any{"ledger"})
			out := logs.String()
			if !strings.Contains(out, "code="+code) || !strings.Contains(out, reason) {
				t.Errorf("expected WARN with code and reason, got:\n%s", out)
			}
			// Transient misses retry on the next item.
			succeed = true
			assign("ledger-8")
			e.wantPuts("retry", id, []any{"ledger"}, []any{"ledger"})
			// Once created, later items stop asking.
			assign("ledger-9")
			e.wantPuts("after success", id, []any{"ledger"}, []any{"ledger"})
		})
	}
}

func TestStartReturningMissingNotesPermanentAndTransient(t *testing.T) {
	startConnected := func(e *env, workID string) (string, int64) {
		t.Helper()
		d := e.dispatch(workID, "go")
		slot := *d.Agent.WorkspaceRowID
		e.up(slot)
		e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
		e.pass()
		return d.Agent.AgentID, slot
	}

	t.Run("NO_OTHER_PROJECTS", func(t *testing.T) {
		var logs syncBuffer
		e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
		e.knowsHeldItems()
		e.daemon.on(func(c call) (*daemonhost.Answer, error) {
			if c.method == http.MethodPost && c.path == daemonhost.AgentWorktrees {
				return answer(200, `{"commandId":"cmd-1","sessionId":"sess-1","launched":true,"resumed":false,"missing":[{"projectSlug":"ledger","code":"NO_OTHER_PROJECTS","reason":"this workspace has no checkouts of other projects"}]}`), nil
			}
			return nil, nil
		})
		id, _ := startConnected(e, "ledger-7")
		a := e.row(id)
		out := logs.String()
		if strings.Count(out, "the workspace has no checkouts of other projects; it is not asked again") != 1 {
			t.Errorf("expected single INFO from start, got:\n%s", out)
		}
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "public-1"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
		e.wantPuts("after start NO_OTHER_PROJECTS", id)
	})

	t.Run("NO_CHECKOUT", func(t *testing.T) {
		var logs syncBuffer
		e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
		e.knowsHeldItems()
		e.daemon.on(func(c call) (*daemonhost.Answer, error) {
			if c.method == http.MethodPost && c.path == daemonhost.AgentWorktrees {
				return answer(200, `{"commandId":"cmd-1","sessionId":"sess-1","launched":true,"resumed":false,"missing":[{"projectSlug":"ledger","code":"NO_CHECKOUT","reason":"this workspace has no checkout of project ledger"}]}`), nil
			}
			if c.method == http.MethodPut {
				return answer(200, `{"worktrees":[{"projectSlug":"public","directory":"/workspace/agents/x/public-public"}]}`), nil
			}
			return nil, nil
		})
		id, _ := startConnected(e, "ledger-7")
		a := e.row(id)
		if !strings.Contains(logs.String(), "code=NO_CHECKOUT") {
			t.Errorf("expected NO_CHECKOUT warning from start, got:\n%s", logs.String())
		}
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "ledger-8"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
		e.wantPuts("second ledger item", id)
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "public-1"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
		e.wantPuts("other project still asked", id, []any{"public"})
	})

	t.Run("MAKING", func(t *testing.T) {
		var logs syncBuffer
		e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
		e.knowsHeldItems()
		e.daemon.on(func(c call) (*daemonhost.Answer, error) {
			if c.method == http.MethodPost && c.path == daemonhost.AgentWorktrees {
				return answer(200, `{"commandId":"cmd-1","sessionId":"sess-1","launched":true,"resumed":false,"missing":[{"projectSlug":"ledger","code":"MAKING","reason":"still being made"}]}`), nil
			}
			if c.method == http.MethodPut {
				return answer(200, `{"worktrees":[{"projectSlug":"ledger","directory":"/workspace/agents/x/ledger-ledger"}]}`), nil
			}
			return nil, nil
		})
		id, _ := startConnected(e, "ledger-7")
		a := e.row(id)
		if !strings.Contains(logs.String(), "code=MAKING") || !strings.Contains(logs.String(), "still being made") {
			t.Errorf("expected MAKING warning from start, got:\n%s", logs.String())
		}
		// Later item retries PUT because MAKING is transient.
		e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "ledger-8"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
		e.wantPuts("retry after start MAKING", id, []any{"ledger"})
	})
}

func TestOlderDaemonOmittingMissingKeepsFallbackWarning(t *testing.T) {
	var logs syncBuffer
	e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&logs, nil)) })
	e.knowsHeldItems()
	id, _ := e.placed("qits-5347", "go")
	a := e.row(id)
	e.onPut(func(call) (*daemonhost.Answer, error) {
		return answer(200, `{"worktrees":[]}`), nil
	})
	e.ofLedger(agents.NameEntityAssigned, map[string]any{"entityId": uuid.NewString(), "qualifiedId": "ledger-7"}, workWho(a).fields("assignee", "assigneeType", "assigneeId"))
	e.wantPuts("older daemon", id, []any{"ledger"})
	if !strings.Contains(logs.String(), "an agent has no worktree yet in some projects of its items; its daemon still makes it, or says why not") {
		t.Errorf("expected fallback WARN for older daemon, got:\n%s", logs.String())
	}
}
