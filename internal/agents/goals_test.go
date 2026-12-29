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
	at   map[string]string // when an item last changed
	n    int
}

func newGoals(t *testing.T, change ...func(*config.Agents)) *goals {
	t.Helper()
	return newGoalsOf(t, false, false, change...)
}

// newGoalsOf is newGoals for a standing agent, developer, or with a daemon that knows no message ids.
func newGoalsOf(t *testing.T, standing, old bool, change ...func(*config.Agents)) *goals {
	t.Helper()
	e := newAdhocEnv(t, append([]func(*config.Agents){func(a *config.Agents) { a.GoalSettle, a.GoalQuiet = 0, 0 }}, change...)...)
	g := &goals{env: e, at: map[string]string{}, h: &harness{old: old, seen: map[string]bool{}}}
	if standing {
		e.projects.set(func(f *fakeProjects) {
			f.decls[0].StandingAgents = []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}
		})
		e.svc.ReconcileStandingAgents(context.Background())
		e.pass()
		a := e.onlyStanding()
		g.id = a.ID.String()
		e.up(*a.WorkspaceID)
		e.pass()
	} else {
		g.id = e.runningAdhoc("fox").AgentID
	}
	e.daemon.on(g.h.answer)
	// Its version is unknown, which counts as old; an ad-hoc agent would be stopped by another connection.
	g.turn()
	return g
}

// turn: the agent takes what was typed, and its turn ends.
func (g *goals) turn() {
	g.t.Helper()
	g.on("UserPromptSubmit")
	g.on("Stop")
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
	items = slices.Clone(items)
	for i, w := range items {
		was := slices.IndexFunc(g.held, func(o agents.WorkItem) bool { return o.QualifiedID == w.QualifiedID })
		if was < 0 {
			g.claim(g.id, w.QualifiedID)
		}
		if was < 0 || g.held[was].Status != w.Status {
			g.changes(w.QualifiedID)
		}
		items[i].UpdatedAt = g.at[w.QualifiedID]
	}
	g.held = items
	g.projects.set(func(f *fakeProjects) { f.assigned = map[string][]agents.WorkItem{deref(g.row(g.id).AgentName): items} })
}

// changes: the item was written now.
func (g *goals) changes(qid string) { g.at[qid] = time.Now().Format(time.RFC3339Nano) }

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

// dueNow lets the time pass until the next goal is due.
func (g *goals) dueNow() {
	g.t.Helper()
	if _, err := g.db.Exec(context.Background(), "update agent_goal set due_at = now() where due_at is not null"); err != nil {
		g.t.Fatal(err)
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
	text := g.want(1, "IMPLEMENTED or later: qits-2, qits-4, qits-8. VERIFIED or later: qits-3, qits-11. REFINED or later: qits-1. Or dropped",
		"Waiting does not count: declare it with `qits wait`, or for a person's answer with `qits work block --entity ID --reason '...'`, "+
			"and `qits work unblock --entity ID` once you have it, unless your guide has you give the item back.", "the one that verifies did not implement the item.", "!relaunch", "!cancel this goal",
		"!qits-5", "!qits-6", "!qits-7", "!qits-9", "!qits-10", "!qits-12")
	if strings.ContainsAny(text, "\n<>") || len(text) > 4000 {
		t.Fatalf("not one plain line: %q", text)
	}
}

func TestAGoalIsSentOncePerTarget(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "READY_FOR_DEV"))
	ev := g.moved("qits-2", "READY_FOR_DEV")
	g.hears(ev)
	g.want(1, "REFINED or later: qits-1.", "IMPLEMENTED or later: qits-2.")

	// The same event again, and a phase that only began: the target is the same.
	g.hears(ev, ev)
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "IMPLEMENTING"))
	g.hears(g.moved("qits-2", "IMPLEMENTING"))
	g.want(1)

	// After a change of status the goal names the next one, and what is still to be reached beside it.
	g.holds(item("qits-1", "REPORTED"), item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-2", "IMPLEMENTED"))
	g.want(2, "REFINED or later: qits-1.", "VERIFIED or later: qits-2.", "!IMPLEMENTED")
	g.holds(item("qits-1", "REFINED"), item("qits-2", "VERIFYING"))
	g.hears(g.moved("qits-1", "REFINED"), g.moved("qits-2", "VERIFYING"))
	g.want(2)

	// A verification that sends it back sets another target.
	g.holds(item("qits-2", "IMPLEMENTING"))
	g.hears(g.moved("qits-2", "IMPLEMENTING"))
	g.want(3, "IMPLEMENTED or later: qits-2.", "!qits-1")

	// Both moves between two passes: nothing new.
	g.hears(g.moved("qits-2", "IMPLEMENTED"), g.moved("qits-2", "IMPLEMENTING"))
	g.want(3)
}

// Whatever the daemon says of a message, a goal is sent once: events that bring nothing new give none, and a
// new item gives one that names it.
func TestAGoalIsSentOnceByEveryDaemon(t *testing.T) {
	for _, standing := range []bool{false, true} {
		for _, old := range []bool{false, true} {
			t.Run(fmt.Sprintf("standing=%v old=%v", standing, old), func(t *testing.T) {
				g := newGoalsOf(t, standing, old)
				needy := item("qits-1", "READY_FOR_DEV")
				needy.Needs = []agents.Need{{QualifiedID: ptr("qits-7"), Status: "VERIFIED"}}
				other := item("qits-3", "IMPLEMENTING")
				g.holds(needy, item("qits-2", "IMPLEMENTED"), other)
				g.hears(g.moved("qits-2", "IMPLEMENTED"))
				g.turn()
				g.want(1, "VERIFIED or later: qits-2", "!qits-1")
				g.dueNow()
				g.turn()

				for range 4 {
					g.changes("qits-3")
					g.holds(g.held...)
					g.hears(g.moved("qits-3", "IMPLEMENTING"))
					g.turn()
				}
				g.want(1)
				if said := strings.Join(g.h.said(), "\n"); strings.Count(said, "qits-1 (needs qits-7") != 1 {
					t.Fatalf("the need is not named once: %q", said)
				}
				var told string
				if err := g.db.QueryRow(context.Background(), "select told from agent_goal where agent_id = $1", g.id).Scan(&told); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(told, "qits-1") || !strings.Contains(told, "qits-2") { // else only the brake held
					t.Fatalf("told %s", told)
				}

				g.holds(needy, item("qits-2", "IMPLEMENTED"), other, item("qits-4", "READY_FOR_DEV"))
				g.hears(g.moved("qits-4", "READY_FOR_DEV"))
				g.turn()
				g.want(2, "IMPLEMENTED or later: qits-3, qits-4.", "!qits-1")
				for range 3 {
					g.hears(g.moved("qits-3", "IMPLEMENTING"))
					g.turn()
				}
				g.want(2)
			})
		}
	}
}

// The brake: even when what the agent was told of is lost, the same goal is not sent again.
func TestTheSameGoalIsNotSentTwice(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-2", "IMPLEMENTED"))
	forget := func() {
		t.Helper()
		if _, err := g.db.Exec(context.Background(), "update agent_goal set told = '{}'"); err != nil {
			t.Fatal(err)
		}
	}
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(1)
	for range 3 {
		forget()
		g.hears(g.moved("qits-2", "IMPLEMENTED"))
	}
	g.want(1)

	// Another phase is another goal. One that is given up was never sent, so the one before it still counts.
	forget()
	g.h.set(func(h *harness) { h.state, h.drops = "HELD", true })
	g.holds(item("qits-1", "IMPLEMENTED"), item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-1", "IMPLEMENTED"))
	g.want2(2, 1)
	g.h.set(func(h *harness) { h.state = "" })
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-2", "IMPLEMENTED"))
	g.dueNow()
	g.want2(2, 1)
	g.holds(item("qits-1", "IMPLEMENTED"), item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-1", "IMPLEMENTED"))
	g.want2(3, 2)
}

// want2 checks how many goals the daemon was asked to type, and how many it typed.
func (g *goals) want2(asked, typed int) {
	g.t.Helper()
	if a, n := len(g.goals()), len(g.h.said()); a != asked || n != typed {
		g.t.Fatalf("%d asked and %d typed, want %d and %d", a, n, asked, typed)
	}
}

func TestAnUnmetNeedIsNamedOnce(t *testing.T) {
	g := newGoals(t)
	w := item("qits-1", "READY_FOR_DEV")
	w.Needs = []agents.Need{{QualifiedID: ptr("qits-7"), Status: "VERIFIED"}, {QualifiedID: ptr("qits-8"), Status: "DONE", Met: true},
		{Title: "Branch ticket/nodes-32 in nodes/nodes-control-goservice", Status: "LIVE"}}
	g.holds(w)
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	note := g.lastSaid()
	if g.want(0); !strings.Contains(note, "qits-1 (needs qits-7 at VERIFIED and Branch ticket/nodes-32 in nodes/nodes-control-goservice)") ||
		!strings.Contains(note, "or give the item back") || strings.Contains(note, "qits-8") {
		t.Fatal(note)
	}

	g.holds(w, item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-2", "IMPLEMENTED"))
	g.want(1, "qits-2", "!qits-1")
	g.dueNow()
	if n := len(g.h.said()); n != 2 {
		t.Fatalf("said %q", g.h.said())
	}

	// The needed item moves, and its event names whoever needs it.
	w.Needs = nil
	g.holds(w, item("qits-2", "VERIFYING"))
	ev := g.moved("qits-7", "VERIFIED")
	ev.Entities[0].NeededByQualifiedIDs = []string{"qits-1"}
	g.hears(ev)
	g.want(2, "IMPLEMENTED or later: qits-1.", "VERIFIED or later: qits-2.")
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
	second := g.want(2)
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
	g.want(1, "IMPLEMENTED or later: qits-1.")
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

// Many items stay below the length a harness takes, and the news comes first, whatever its number.
func TestAGoalOfManyItems(t *testing.T) {
	g := newGoals(t)
	var many []agents.WorkItem
	for i := range 400 {
		many = append(many, item(fmt.Sprintf("qits-%d", 5000+i), "IMPLEMENTED"))
	}
	g.holds(many...)
	g.hears(g.moved("qits-5000", "IMPLEMENTED"))
	if text := g.want(1, "qits-5000", "!qits-5399", "There are more items in that list"); len(text) > 3500 {
		t.Fatalf("%d characters", len(text))
	}
	g.dueNow()
	g.want(1)
	g.holds(append(many, item("qits-9999", "READY_FOR_DEV"))...)
	g.hears(g.moved("qits-9999", "READY_FOR_DEV"))
	g.want(2, "IMPLEMENTED or later: qits-9999. VERIFIED or later: qits-5000,")
}

// 15 items take about 800 characters.
func TestAGoalOfFifteenItems(t *testing.T) {
	g := newGoals(t)
	var items []agents.WorkItem
	for i := range 15 {
		items = append(items, item(fmt.Sprintf("qits-%d", 5700+i), []string{"IMPLEMENTING", "IMPLEMENTED", "REPORTED"}[i%3]))
	}
	g.holds(items...)
	g.hears(g.moved("qits-5700", "IMPLEMENTING"))
	if text := g.want(1, "!more items"); len(text) > 850 {
		t.Fatalf("%d characters: %s", len(text), text)
	}
}

// Antigravity's agent alone can end a goal.
func TestOnlyAntigravityIsToldToCancel(t *testing.T) {
	g := newGoals(t)
	g.setAgent(g.id, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })
	g.holds(item("qits-1", "IMPLEMENTING"))
	g.hears(g.moved("qits-1", "IMPLEMENTING"))
	g.want(1, "IMPLEMENTED or later: qits-1.", "When all that is left waits or is blocked, cancel this goal, do not complete it.")
}

// lastSaid is the last text that was typed.
func (g *goals) lastSaid() string {
	g.t.Helper()
	said := g.h.said()
	if len(said) == 0 {
		g.t.Fatal("nothing was said")
	}
	return said[len(said)-1]
}

// An item that the agent has declared a wait for is not named. When the wait ends, it is.
func TestAnItemThatIsWaitedForIsInNoGoal(t *testing.T) {
	for _, bySubject := range []bool{false, true} { // as a standing agent holds its waits
		t.Run(fmt.Sprintf("bySubject=%v", bySubject), func(t *testing.T) {
			ctx := context.Background()
			g := newGoals(t)
			agentID, subject := uuid.MustParse(g.id), g.row(g.id).CommissionedTokenSubject
			expires := time.Now().Add(time.Hour)
			p := store.InsertWaitParams{ID: uuid.New(), Label: "the build", EventName: ptr("EntityTransitioned"), Selection: ptr("{}"),
				CreatedAt: time.Now(), ExpiresAt: &expires, WaiterSubject: subject, WorkQualifiedID: ptr("qits-1")}
			if p.AgentID = &agentID; bySubject {
				p.AgentID, p.ProjectAgentSubject, p.ProjectSlug = nil, subject, ptr("qits")
				p.WorkID = ptr(uuid.New())
			}
			g.holds(item("qits-1", "READY_FOR_DEV"))
			g.hears(g.moved("qits-1", "READY_FOR_DEV"))
			g.want(1, "IMPLEMENTED or later: qits-1.")
			if _, err := g.q.InsertWait(ctx, p); err != nil {
				t.Fatal(err)
			}

			g.changes("qits-1")
			g.holds(g.held...)
			g.hears(g.moved("qits-1", "READY_FOR_DEV"))
			g.want(1) // it only waits
			g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-2", "IMPLEMENTED"))
			g.hears(g.moved("qits-2", "IMPLEMENTED"))
			g.want(2, "VERIFIED or later: qits-2.", "!qits-1")

			if _, err := g.db.Exec(ctx, "update agent_wait set state = 'CANCELLED', closed_at = now() where id = $1", p.ID); err != nil {
				t.Fatal(err)
			}
			if err := g.q.AgentGoalAfterWait(ctx, store.AgentGoalAfterWaitParams{AgentID: p.AgentID, Subject: p.ProjectAgentSubject,
				QualifiedID: "qits-1", At: time.Now()}); err != nil {
				t.Fatal(err)
			}
			g.pass()
			g.pass()
			g.want(3, "IMPLEMENTED or later: qits-1.", "VERIFIED or later: qits-2.")
		})
	}
}

// A goal that cannot be typed is taken back: nothing outdated goes out later, and nothing counts as told.
func TestADroppedGoalIsBuiltAnew(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.state, h.reason, h.drops = "HELD", "DRAFT", true })
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	if r := g.row(g.id); r.PendingText != nil || r.SaidID != nil {
		t.Fatalf("%+v", r)
	}
	for range 3 {
		g.pass()
	}
	if n := len(g.goals()); n != 1 {
		t.Fatalf("tried %d times at once", n)
	}
	soon, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(50*time.Second))
	later, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(70*time.Second))
	if len(soon) != 0 || len(later) != 1 || later[0].Told != "{}" {
		t.Fatalf("%+v %+v", soon, later)
	}

	// Meanwhile qits-1 went to somebody else, and another message is not held up.
	g.holds(item("qits-2", "IMPLEMENTED"))
	g.h.set(func(h *harness) { h.state = "" })
	g.dueNow()
	all := g.goals()
	if said := g.h.said(); len(all) != 2 || !slices.Equal(said, all[1:]) || strings.Contains(said[0], "qits-1.") {
		t.Fatalf("typed %q of %q", said, all)
	}
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	if n := len(g.goals()); n != 2 {
		t.Fatalf("%d goals", n)
	}
}

// What the agent started is gone with its harness, so a harness that is launched anew is told again.
func TestANewHarnessIsToldAgain(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(1)
	g.notice("a", false)
	g.pass()
	g.pass()
	g.want(1)
	g.notice("b", true)
	g.pass()
	g.pass()
	g.want(2, "IMPLEMENTED or later: qits-1.", "Your subagents from before the relaunch are gone.")
}

// notice says text to the agent, for which its daemon launches the harness anew if restarted.
func (g *goals) notice(text string, restarted bool) {
	g.t.Helper()
	g.h.set(func(h *harness) {
		h.fail = func() (*daemonhostAnswer, error, bool) {
			return answer(200, fmt.Sprintf(`{"delivered":true,"state":"TAKEN","restarted":%t}`, restarted)), nil, true
		}
	})
	if _, err := g.svc.Deliver(context.Background(), uuid.MustParse(g.id), text, false, ""); err != nil {
		g.t.Fatal(err)
	}
	g.idle()
	g.h.set(func(h *harness) { h.fail = nil })
}

// The start of a harness makes the first goal due, for what the agent holds already.
func TestAStartedHarnessIsTold(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.GoalSettle = time.Hour })
	if due, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(2*time.Hour)); len(due) != 1 {
		t.Fatalf("%+v", due)
	}
}

// An assignment whose event was missed is found by the reconciliation of the claims.
func TestAClaimThatIsFoundMakesTheGoalDue(t *testing.T) {
	g := newGoals(t)
	g.pass()
	g.projects.set(func(f *fakeProjects) {
		f.assigned = map[string][]agents.WorkItem{deref(g.row(g.id).AgentName): {item("qits-1", "READY_FOR_DEV")}}
	})
	g.pass()
	g.want(0)
	g.svc.ReconcileStandingAgents(context.Background())
	g.pass()
	g.pass()
	g.want(1, "IMPLEMENTED or later: qits-1.")
}

// Items that waited before there were goals have no event: the reconciliation names them, once.
func TestAHolderWithoutAGoalGetsItsFirst(t *testing.T) {
	for _, standing := range []bool{false, true} {
		t.Run(fmt.Sprintf("standing=%v", standing), func(t *testing.T) {
			g := newGoalsOf(t, standing, true)
			reconcile := func() {
				t.Helper()
				g.svc.ReconcileStandingAgents(context.Background())
				g.pass()
				g.pass()
				g.turn()
			}
			forget := func() {
				t.Helper()
				if _, err := g.db.Exec(context.Background(), "delete from agent_goal"); err != nil {
					t.Fatal(err)
				}
			}
			forget()
			reconcile()
			if due, _ := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(time.Hour)); len(due) != 0 {
				t.Fatalf("it holds nothing: %+v", due)
			}
			g.holds(item("qits-1", "IMPLEMENTED"))
			forget()
			for range 4 {
				reconcile()
			}
			g.want(1, "VERIFIED or later: qits-1.")
		})
	}
}
