package agents_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// goals is a running ad-hoc agent, fox, that holds items.
type goals struct {
	*env
	h    *harness
	id   string
	held []agents.WorkItem
	n    int
}

func newGoals(t *testing.T, change ...func(*config.Agents)) *goals {
	t.Helper()
	e := newAdhocEnv(t, append([]func(*config.Agents){func(a *config.Agents) { a.GoalSettle = 0 }}, change...)...)
	g := &goals{env: e, h: &harness{seen: map[string]bool{}}, id: e.runningAdhoc("fox").AgentID}
	e.daemon.on(g.h.answer)
	g.on("Stop")
	return g
}

// on is a hook of the agent's harness: Stop ends its turn, UserPromptSubmit begins one.
func (g *goals) on(hook string) {
	g.t.Helper()
	state := apigen.AgentActivityStateBusy.String()
	if hook == "Stop" {
		state = apigen.AgentActivityStateIdle.String()
	}
	r := g.row(g.id)
	g.svc.Listener().DaemonFrame(*r.WorkspaceID, daemonproto.AgentActivity{CommandID: deref2(r.CommandID), SessionID: ptr("session-1"),
		State: &state, HookEvent: &hook, At: time.Now().UnixMilli(), AgentID: &g.id, AwaitingInput: ptr(hook == "Stop")})
	g.idle()
}

func item(id, status string) agents.WorkItem {
	return agents.WorkItem{QualifiedID: id, Status: status, Archetype: "TICKET", Title: "T " + id}
}

// holds sets what the agent holds: its claims, and what qits-projects lists.
func (g *goals) holds(items ...agents.WorkItem) {
	g.t.Helper()
	for _, w := range items {
		if !slices.ContainsFunc(g.held, func(o agents.WorkItem) bool { return o.QualifiedID == w.QualifiedID }) {
			g.claim(g.id, w.QualifiedID)
		}
	}
	g.held = items
	g.projects.set(func(f *fakeProjects) { f.assigned = map[string][]agents.WorkItem{deref(g.row(g.id).AgentName): items} })
}

func (g *goals) claim(agentID, qid string) {
	g.t.Helper()
	if _, err := g.q.InsertStandingClaim(context.Background(), store.InsertStandingClaimParams{ID: uuid.Must(uuid.NewV7()),
		AgentID: uuid.MustParse(agentID), QualifiedID: qid, Archetype: "TICKET", Title: qid, ClaimedBy: ptr("a"),
		ClaimedAt: time.Now().Add(-time.Hour).Truncate(time.Microsecond)}); err != nil {
		g.t.Fatal(err)
	}
}

// moved is the event that the item came to status now.
func (g *goals) moved(qid, status string) agents.EntityTransitionedEvent {
	at := time.Now()
	return agents.EntityTransitionedEvent{TransitionedAt: &at, Entities: []agents.EntityTransitionedEntity{
		{QualifiedID: qid, Status: status, StatusBefore: ptr("X"), ChangedBy: g.row(g.id).CommissionedTokenSubject}}}
}

func (g *goals) hears(events ...agents.EntityTransitionedEvent) {
	g.t.Helper()
	for _, ev := range events {
		g.n++
		if err := g.svc.OnStandingEntityTransitioned(context.Background(), fmt.Sprintf("ev-%d", g.n), ev, time.Now()); err != nil {
			g.t.Fatal(err)
		}
	}
	g.pass()
	g.pass()
}

// goals are the texts typed as a goal; every text in said is one message.
func (g *goals) goals() []string {
	g.h.mu.Lock()
	defer g.h.mu.Unlock()
	var out []string
	seen := map[any]bool{}
	for _, c := range g.h.asked {
		if c.body["goal"] == true && !seen[c.body["messageId"]] {
			seen[c.body["messageId"]] = true
			out = append(out, fmt.Sprint(c.body["text"]))
		}
	}
	return out
}

func (g *goals) want(n int, has ...string) string {
	g.t.Helper()
	all := g.goals()
	if len(all) != n || len(g.h.said()) < n {
		g.t.Fatalf("%d goals, want %d: %q", len(all), n, all)
	}
	if n == 0 {
		return ""
	}
	last := all[n-1]
	for _, h := range has {
		if not, ok := strings.CutPrefix(h, "!"); ok == strings.Contains(last, strings.TrimPrefix(h, "!")) {
			g.t.Fatalf("the goal has %q: %v (%q)", h, !ok, not+" in "+last)
		}
	}
	return last
}

// Two moves at the same time, one of them the agent's own, give one goal with both items.
func TestAGoalNamesEveryItemThatWaits(t *testing.T) {
	g := newGoals(t)
	reserved, condition, blocked, waiting := item("qits-5", "READY_FOR_DEV"), item("qits-6", "READY_FOR_DEV"), item("qits-7", "READY_FOR_DEV"), item("qits-8", "READY_FOR_DEV")
	reserved.Tags, condition.Tags = []string{"RESERVED_FOR_HUMAN"}, []string{"CONDITION"}
	blocked.Blocked, blocked.BlockSource = ptr(true), ptr("EXPLICIT")
	waiting.Blocked, waiting.BlockSource = ptr(true), ptr("AGENT_WAITING")
	feature := item("qits-9", "READY_FOR_DEV")
	feature.Archetype = "FEATURE"
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "READY_FOR_DEV"), item("qits-3", "IMPLEMENTED"), item("qits-4", "IMPLEMENTING"),
		reserved, condition, blocked, waiting, feature, item("qits-10", "REFINED"), item("qits-11", "VERIFYING"), item("qits-12", "VERIFIED"))
	g.hears(g.moved("qits-2", "READY_FOR_DEV"), g.moved("qits-3", "IMPLEMENTED"))
	text := g.want(1, "qits-1 (refine), qits-2 (implement), qits-3 (verify, by a subagent that did not implement it), qits-8 (implement).",
		"!qits-4", "!qits-5", "!qits-6", "!qits-7", "!qits-9", "!qits-10", "!qits-11", "!qits-12", "!need that is not met")
	if strings.ContainsAny(text, "\n<>") || len(text) > 4000 {
		t.Fatalf("not one plain line: %q", text)
	}
}

func TestAGoalIsSentOncePerState(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "IMPLEMENTED"))
	ev := g.moved("qits-2", "IMPLEMENTED")
	g.hears(ev)
	g.want(1, "qits-1 (refine)", "qits-2 (verify")

	// The same event again, one that changes nothing, and a new service.
	g.hears(ev, ev)
	again := g.moved("qits-1", "REPORTED")
	past := time.Now().Add(-time.Hour)
	again.TransitionedAt = &past
	g.hears(again)
	g.want(1)

	// Another item: what still waits is named again, but refining only once.
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "IMPLEMENTED"), item("qits-3", "READY_FOR_DEV"))
	g.hears(g.moved("qits-3", "READY_FOR_DEV"))
	g.want(2, "!qits-1", "qits-2 (verify", "qits-3 (implement)")

	// Started: they wait for nothing, and the agent gets no turn.
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "VERIFYING"), item("qits-3", "IMPLEMENTING"))
	g.hears(g.moved("qits-2", "VERIFYING"), g.moved("qits-3", "IMPLEMENTING"))
	g.want(2)

	// Back in the same state after another one: that is news.
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "IMPLEMENTED"), item("qits-3", "IMPLEMENTING"))
	g.hears(g.moved("qits-2", "IMPLEMENTED"))
	g.want(3, "qits-2 (verify", "!qits-3")

	// Both moves between two passes: the status is the one it was told of, but not the same one.
	g.hears(g.moved("qits-2", "VERIFYING"), g.moved("qits-2", "IMPLEMENTED"))
	g.want(4, "qits-2 (verify")
}

func TestAnUnmetNeedIsNamedOnce(t *testing.T) {
	g := newGoals(t)
	w := item("qits-1", "READY_FOR_DEV")
	w.Needs = []agents.Need{{QualifiedID: ptr("qits-7"), Status: "VERIFIED"}, {QualifiedID: ptr("qits-8"), Status: "DONE", Met: true},
		{Title: "Branch ticket/nodes-32 in nodes/nodes-control-goservice", Status: "LIVE"}}
	g.holds(w)
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(1, "qits-1 (needs qits-7 at VERIFIED and Branch ticket/nodes-32 in nodes/nodes-control-goservice)", "give the item back", "!qits-8", "!(implement)")

	g.holds(w, item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-2", "IMPLEMENTED"))
	g.want(2, "qits-2 (verify", "!qits-1")

	// The needed item moves, and its event names whoever needs it.
	w.Needs = nil
	g.holds(w, item("qits-2", "VERIFYING"))
	ev := g.moved("qits-7", "VERIFIED")
	ev.Entities[0].NeededByQualifiedIDs = []string{"qits-1"}
	g.hears(ev)
	g.want(3, "qits-1 (implement)", "!not met")
}

// A notice and a goal are messages of their own, in either order, and a working agent gets no goal.
func TestAGoalGoesOutAlone(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.on("UserPromptSubmit")
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(0)
	deliver := func(text string) {
		t.Helper()
		if _, err := g.svc.Deliver(context.Background(), uuid.MustParse(g.id), text, false, ""); err != nil {
			t.Fatal(err)
		}
	}

	// A notice is on its way when the turn ends: it goes first.
	g.h.set(func(h *harness) { h.state = "HELD" })
	deliver("before")
	g.on("Stop")
	g.pass()
	g.want(0)
	g.h.set(func(h *harness) { h.state = "" })
	g.pass()
	g.pass()
	text := g.want(1)
	if said := g.h.said(); !slices.Equal(said, []string{"before", text}) {
		t.Fatalf("said %q", said)
	}

	// The goal is held by the daemon, and a notice comes: it goes out after it.
	g.h.set(func(h *harness) { h.state = "HELD" })
	g.holds(item("qits-1", "IMPLEMENTED"))
	g.hears(g.moved("qits-1", "IMPLEMENTED"))
	deliver("after")
	g.pass()
	g.h.set(func(h *harness) { h.state = "" })
	g.pass()
	g.pass()
	second := g.want(2, "!after")
	if said := g.h.said(); !slices.Equal(said, []string{"before", text, second, "after"}) || g.row(g.id).PendingText != nil {
		t.Fatalf("said %q", said)
	}
}

func TestAnAssignedItemIsInTheGoal(t *testing.T) {
	g := newGoals(t)
	g.projects.set(func(f *fakeProjects) {
		f.items["qits-1"] = agents.WorkItem{ID: "01a250f3-0000-7000-8000-0000000e0001", QualifiedID: "qits-1", ProjectID: projectID, ProjectSlug: "qits"}
		f.assigned = map[string][]agents.WorkItem{deref(g.row(g.id).AgentName): {item("qits-1", "READY_FOR_DEV")}}
	})
	at := time.Now()
	if err := g.svc.OnStandingEntityAssigned(context.Background(), "as-1", agents.EntityAssignedEvent{QualifiedID: "qits-1", ProjectSlug: "qits",
		ProjectID: projectID, Archetype: "TICKET", Status: "READY_FOR_DEV", Assignee: g.row(g.id).AgentName, AssigneeType: ptr("AGENT"),
		AssigneeID: &g.id, ChangedBy: g.row(g.id).CommissionedTokenSubject, AssignedAt: &at}, at); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.pass()
	g.want(1, "qits-1 (implement)")
}

// The dispatch tells its agent the phases, and the desk and the UI builder hold no items: none gets a goal,
// whatever claims it may have.
func TestWhoGetsNoGoal(t *testing.T) {
	g := newGoals(t)
	dispatched, _ := g.placed("w-1", "go")
	g.claim(dispatched, "qits-1")
	g.claim(g.projectAgent("desk", "project.work", "desk-delivery", projectID, "").String(), "qits-2")
	g.claim(g.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "").String(), "qits-3")
	g.hears(g.moved("qits-1", "READY_FOR_DEV"), g.moved("qits-2", "READY_FOR_DEV"), g.moved("qits-3", "READY_FOR_DEV"))
	due, err := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(time.Hour))
	if err != nil || len(due) != 0 {
		t.Fatalf("%+v %v", due, err)
	}
	g.want(0)
}

func TestGoalsCanBeTurnedOff(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.Goals = false })
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(0)
}

// Moves within the settle time wait for it, and items that cannot be read are asked for again later.
func TestAGoalWaitsForTheBurstAndForTheItems(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.GoalSettle = time.Hour })
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(0)
	if due, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(2*time.Hour)); len(due) != 1 {
		t.Fatalf("%+v", due)
	}

	g = newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.projects.set(func(f *fakeProjects) { f.workErr = errors.New("away") })
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.projects.set(func(f *fakeProjects) { f.workErr = nil })
	g.pass()
	g.want(0)
	if due, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(time.Minute)); len(due) != 1 {
		t.Fatalf("%+v", due)
	}
}

// Many items stay below the length a harness takes, and none is taken as told that is not named.
func TestAGoalOfManyItems(t *testing.T) {
	g := newGoals(t)
	var many []agents.WorkItem
	for i := range 90 {
		many = append(many, item(fmt.Sprintf("qits-%d", 5000+i), "IMPLEMENTED"))
	}
	g.holds(many...)
	g.hears(g.moved("qits-5000", "IMPLEMENTED"))
	if text := g.want(1, "qits-5000", "!qits-5089", "more items than are named"); len(text) > 4000 {
		t.Fatalf("%d characters", len(text))
	}
}
