package agents_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

const sessionNamePath = "/" + daemonhost.VerbSessionName

// holds gives the agent named fox these items, by its id.
func (e *env) holds(a agents.AdhocAgent, items ...agents.WorkItem) {
	e.projects.mu.Lock()
	defer e.projects.mu.Unlock()
	held := []agents.WorkItem{}
	for _, i := range items {
		i.Assignee, i.AssigneeType, i.AssigneeID = ptr(a.Name), ptr("AGENT"), ptr(a.AgentID)
		held = append(held, i)
	}
	e.projects.assigned[a.Name] = held
}

// workFails has qits-projects fail to list the assigned work, until it is told nil.
func (e *env) workFails(err error) {
	e.projects.mu.Lock()
	defer e.projects.mu.Unlock()
	e.projects.workErr = err
}

func workItem(n, status string) agents.WorkItem {
	return agents.WorkItem{ID: "00000000-0000-4000-8000-000000000" + n, QualifiedID: "qits-" + n, Status: status,
		Archetype: "TICKET", ProjectID: projectID, Title: "Item " + n}
}

func (e *env) assigned(i agents.WorkItem, from, to *agents.AdhocAgent) {
	e.t.Helper()
	now := time.Now()
	ev := agents.EntityAssignedEvent{EntityID: i.ID, ProjectID: projectID, QualifiedID: i.QualifiedID, Archetype: i.Archetype,
		Title: i.Title, Status: i.Status, AssignedAt: &now}
	if from != nil {
		ev.PreviousAssignee, ev.PreviousAssigneeType, ev.PreviousAssigneeID = ptr(from.Name), ptr("AGENT"), ptr(from.AgentID)
	}
	if to != nil {
		ev.Assignee, ev.AssigneeType, ev.AssigneeID = ptr(to.Name), ptr("AGENT"), ptr(to.AgentID)
	}
	if err := e.svc.OnStandingEntityAssigned(context.Background(), uuid.NewString(), ev, now); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
}

func (e *env) transitioned(i agents.WorkItem, before string) {
	e.t.Helper()
	now := time.Now()
	ev := agents.EntityTransitionedEvent{TransitionedAt: &now, Entities: []agents.EntityTransitionedEntity{{EntityID: i.ID,
		QualifiedID: i.QualifiedID, Status: i.Status, StatusBefore: &before}}}
	if err := e.svc.OnStandingEntityTransitioned(context.Background(), uuid.NewString(), ev, now); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
}

// namesTold checks the names the daemon was told outside a start.
func (e *env) namesTold(want ...string) {
	e.t.Helper()
	var got []string
	for _, c := range e.daemon.callsTo(http.MethodPost, sessionNamePath) {
		got = append(got, c.body["name"].(string))
	}
	if !slices.Equal(got, want) {
		e.t.Fatalf("told %q, want %q", got, want)
	}
}

func TestTheSessionNameFollowsTheWork(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	if got := e.daemon.starts()[0].body["sessionName"]; got != "fox" {
		t.Fatalf("started as %v", got)
	}
	e.namesTold() // the start said it

	one, two, three := workItem("201", "READY"), workItem("202", "READY"), workItem("203", "READY")
	e.holds(a, one)
	e.assigned(one, nil, &a)
	e.namesTold("0/1 fox")
	e.holds(a, one, two, three)
	e.assigned(two, nil, &a)
	e.assigned(three, nil, &a)
	e.namesTold("0/1 fox", "0/3 fox") // the same name is not told twice

	one.Status = "VERIFIED" // the claim stays open
	e.holds(a, one, two, three)
	e.transitioned(one, "IMPLEMENTED")
	two.Status = "DONE"
	e.holds(a, one, two, three)
	e.transitioned(two, "VERIFIED")
	three.Status = "DROPPED"
	e.holds(a, one, two, three)
	e.transitioned(three, "READY")
	want := []string{"0/1 fox", "0/3 fox", "1/3 fox", "2/3 fox", "3/3 fox"}
	e.namesTold(want...)
	if got := e.row(a.AgentID).SessionName; got == nil || *got != "3/3 fox" {
		t.Fatalf("kept %v", got)
	}
	id, listed := uuid.MustParse(a.AgentID), []agents.Agent(nil)
	got, err := e.svc.Get(context.Background(), id)
	if err == nil {
		listed, err = e.svc.List(context.Background(), nil, nil, nil, "")
	}
	if err != nil || got.SessionName != "3/3 fox" || len(listed) != 1 || listed[0].SessionName != got.SessionName {
		t.Fatalf("answered %q %+v %v", got.SessionName, listed, err)
	}

	// Reopened, its claim released before; then taken away.
	one.Status = "READY"
	two.Status = "READY"
	e.holds(a, one, two, three)
	e.transitioned(two, "DONE")
	e.holds(a, one, three)
	e.assigned(two, &a, nil)
	e.holds(a)
	e.assigned(one, &a, nil)
	want = append(want, "1/3 fox", "1/2 fox", "fox")
	e.namesTold(want...)
	if n := len(e.daemon.starts()); n != 1 {
		t.Fatalf("%d starts", n)
	}
}

func TestAnItemHeldByNameAloneIsNotCounted(t *testing.T) {
	e := newAdhocEnv(t)
	e.projects.assigned["fox"] = []agents.WorkItem{adhocItem}
	e.runningAdhoc("fox")
	if got := e.daemon.starts()[0].body["sessionName"]; got != "fox" {
		t.Fatalf("started as %v", got)
	}
}

func TestAStartCarriesTheKeptName(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	one := workItem("201", "READY")
	e.holds(a, one)
	e.assigned(one, nil, &a)
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	// A stopped agent's name goes on, and no daemon hears it. qits-projects is away at the start.
	one.Status = "DONE"
	e.holds(a, one)
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	e.namesTold("0/1 fox")
	e.workFails(errors.New("away"))
	if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	starts := e.daemon.starts()
	if len(starts) != 2 || starts[1].body["sessionName"] != "1/1 fox" {
		t.Fatalf("starts %+v", starts)
	}
	e.pass()
	e.namesTold("0/1 fox")
}

func TestAFailedReadIsMadeGood(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	e.workFails(errors.New("away"))
	a := e.runningAdhoc("fox")
	if got, ok := e.daemon.starts()[0].body["sessionName"]; ok {
		t.Fatalf("started as %v", got)
	}
	one := workItem("201", "READY")
	e.holds(a, one)
	e.assigned(one, nil, &a)
	e.namesTold()
	e.workFails(nil)
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	e.pass()
	e.namesTold("0/1 fox")
}

func TestStandingReconcileReplacesTicketTitledSessionName(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("")
	if a.DisplayName != "Ad hoc 1" {
		t.Fatalf("displayName %q", a.DisplayName)
	}
	one, two := workItem("201", "DONE"), workItem("202", "IMPLEMENTING")
	e.holds(a, one, two)
	e.exec(`update agent_worktree set session_name = $2 where id = $1`, a.AgentID, "1/2 qits-202 Item 202")
	if got := e.row(a.AgentID).SessionName; got == nil || *got != "1/2 qits-202 Item 202" {
		t.Fatalf("seeded %v", got)
	}

	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	e.pass()

	if got := e.row(a.AgentID).SessionName; got == nil || *got != "1/2 Ad hoc 1" {
		t.Fatalf("reconciled row %v, want 1/2 Ad hoc 1", got)
	}
	if got, err := e.svc.Get(ctx, uuid.MustParse(a.AgentID)); err != nil || got.SessionName != "1/2 Ad hoc 1" {
		t.Fatalf("answered %q %v, want 1/2 Ad hoc 1", got.SessionName, err)
	}
	e.namesTold("1/2 Ad hoc 1")
}

func TestADaemonIsToldAgainOnlyWhenItMust(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	// says has the daemon answer a session name so from now on.
	says := func(name *daemonhostAnswer, err error) {
		e.idle()
		e.daemon.on(func(c call) (*daemonhostAnswer, error) {
			switch c.path {
			case daemonhost.AgentPath(uuid.MustParse(a.AgentID), daemonhost.VerbSessionName):
				return name, err
			case daemonhost.AgentPath(uuid.MustParse(a.AgentID), ""):
				return answer(200, `{"harnessRunning":true,"commandId":"c","sessionId":"s"}`), nil
			}
			return nil, nil
		})
	}
	told := func() int { return len(e.daemon.callsTo(http.MethodPost, sessionNamePath)) }
	passes := func(what string, n, want int) {
		t.Helper()
		before := told()
		for range n {
			e.pass()
		}
		if got := told() - before; got != want {
			t.Fatalf("%s: told %d times in %d passes, want %d", what, got, n, want)
		}
	}
	says(nil, errors.New("reset"))
	one := workItem("201", "READY")
	e.holds(a, one)
	e.assigned(one, nil, &a)
	passes("no answer", 2, 2)
	says(answer(500, `{}`), nil)
	passes("a server error", 2, 2)
	says(answer(404, `{"message":"No such endpoint"}`), nil)
	passes("a daemon from before the call", 3, 1)
	if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateRunning.String() || row.StartRefusal != nil {
		t.Fatalf("row %+v", row)
	}
	says(answer(200, `{"name":"0/1 fox"}`), nil)
	passes("nothing new", 2, 0)
	before := told()
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: a.Workspace.ID})
	e.idle()
	e.pass()
	e.pass()
	if got := told() - before; got != 1 {
		t.Fatalf("told %d times on a new connection", got)
	}
}
