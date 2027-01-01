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
	e := newAdhocEnv(t, append([]func(*config.Agents){func(a *config.Agents) { a.GoalQuiet = 0 }}, change...)...)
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

// passes lets the reconciliation find what the agent holds, and a goal be built and typed.
func (g *goals) passes() {
	g.t.Helper()
	g.svc.ReconcileStandingAgents(context.Background())
	g.pass()
	g.pass()
}

// has sets what the agent holds, and lets a goal go out for it.
func (g *goals) has(items ...agents.WorkItem) {
	g.t.Helper()
	g.holds(items...)
	g.passes()
}

// again lets the time pass until the next goal may be sent.
func (g *goals) again() {
	g.t.Helper()
	if _, err := g.db.Exec(context.Background(), "update agent_goal set due_at = now() where due_at is not null"); err != nil {
		g.t.Fatal(err)
	}
	g.passes()
}

// dueBy is how many goals may be sent by then.
func (g *goals) dueBy(after time.Duration) int {
	g.t.Helper()
	due, err := g.q.ListDueAgentGoals(context.Background(), time.Now().Add(after))
	if err != nil {
		g.t.Fatal(err)
	}
	return len(due)
}

func needs(id, status string, needs ...agents.Need) agents.WorkItem {
	w := item(id, status)
	w.Needs = needs
	return w
}

func blocked(id, status, source string) agents.WorkItem {
	w := item(id, status)
	w.Blocked, w.BlockSource = ptr(true), &source
	return w
}

// The text is the same for every agent and names no item. Only how the goal ends when all is paused depends on the harness.
func TestTheGoalsText(t *testing.T) {
	texts := map[string]string{}
	for _, standing := range []bool{false, true} {
		for _, harness := range []string{apigen.AgentHarnessClaude.String(), apigen.AgentHarnessAgy.String()} {
			g := newGoalsOf(t, standing, false)
			g.setAgent(g.id, func(a *store.AgentWorktree) { a.Harness = harness })
			g.has(item("qits-1", "IMPLEMENTING"), blocked("qits-2", "VERIFYING", "EXPLICIT"))
			text := g.want(1, "`qits work list --assigned-to-me`, run after your last change and shown here", "only VERIFIED or REFINED epics and tickets, or none",
				"Do yourself whatever you can: start it, test it, fix it.", "with a need that says what it waits for", "A timer or any other wait pauses nothing.",
				"`qits work block --entity ID --reason '...'`, and `qits work unblock --entity ID`", "the one that verifies did not implement the item.",
				"!qits-1", "!qits-2", "!relaunch")
			if !strings.HasPrefix(text, "<q.n>") || !strings.HasSuffix(text, "</q.n>") {
				t.Fatalf("not wrapped in <q.n>: %q", text)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(text, "<q.n>"), "</q.n>")
			if strings.ContainsAny(inner, "\n<>") || len(text) > 1300 {
				t.Fatalf("not one plain line of %d characters: %q", len(text), text)
			}
			if agy := harness == apigen.AgentHarnessAgy.String(); strings.HasSuffix(inner, "cancel this goal, do not complete it.") != agy ||
				strings.HasSuffix(inner, "end your turn: the platform then ends this goal.") == agy {
				t.Fatalf("%s: %q", harness, text)
			}
			if was, known := texts[harness]; known && was != text {
				t.Fatalf("%q and %q", was, text)
			}
			texts[harness] = text
		}
	}
}

// Which items bring a goal, each held alone.
func TestWhatBringsAGoal(t *testing.T) {
	reserved, condition, feature := item("qits-1", "READY_FOR_DEV"), item("qits-1", "READY_FOR_DEV"), item("qits-1", "READY_FOR_DEV")
	reserved.Tags, condition.Tags, feature.Archetype = []string{"RESERVED_FOR_HUMAN"}, []string{"CONDITION"}, "FEATURE"
	unmetBlocked := needs("qits-1", "VERIFYING", agents.Need{QualifiedID: ptr("qits-9"), Status: "DONE"})
	unmetBlocked.Blocked, unmetBlocked.BlockSource = ptr(true), ptr("UNMET_NEEDS")
	for name, c := range map[string]struct {
		item agents.WorkItem
		goal bool
	}{
		"reported": {item("qits-1", "REPORTED"), true}, "refined": {item("qits-1", "REFINED"), false},
		"ready": {item("qits-1", "READY_FOR_DEV"), true}, "implementing": {item("qits-1", "IMPLEMENTING"), true},
		"implemented": {item("qits-1", "IMPLEMENTED"), true}, "verifying": {item("qits-1", "VERIFYING"), true},
		"verified": {item("qits-1", "VERIFIED"), false}, "dropped": {item("qits-1", "DROPPED"), false},
		"an agent that waits":    {blocked("qits-1", "VERIFYING", "AGENT_WAITING"), true},
		"a block":                {blocked("qits-1", "VERIFYING", "EXPLICIT"), false},
		"a met need":             {needs("qits-1", "VERIFYING", agents.Need{QualifiedID: ptr("qits-9"), Status: "DONE", Met: true}), true},
		"an unmet need":          {needs("qits-1", "VERIFYING", agents.Need{QualifiedID: ptr("qits-9"), Status: "DONE"}), false},
		"blocked by unmet needs": {unmetBlocked, false},
		"reserved":               {reserved, false}, "a condition": {condition, false}, "a feature": {feature, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoals(t)
			g.has(c.item)
			g.want(map[bool]int{true: 1}[c.goal])
			g.has(c.item, item("qits-2", "VERIFYING")) // beside one that can go on it makes no difference
			g.passes()
			g.want(1)
		})
	}
}

// Only a wait for a release or a branch's delivery pauses an item; one that names no item pauses them all.
func TestWhichWaitsPause(t *testing.T) {
	for event, pauses := range map[string]bool{"BranchDeliveryChanged": true, "ReleaseRequestStateChanged": true, "ReleaseRequestStepChanged": true,
		"ReleaseRequestPhaseEnded": true, "": false, "EntityTransitioned": false, "EntityCommented": true, "AgentPlaced": false,
		"ReleaseRequestThreadCommented": false} {
		for _, on := range []string{"qits-1", ""} {
			for _, bySubject := range []bool{false, true} { // as a standing agent holds its waits, each for an item
				if bySubject && on == "" {
					continue
				}
				t.Run(fmt.Sprintf("%s on=%s bySubject=%v", event, on, bySubject), func(t *testing.T) {
					g := newGoals(t)
					g.declares(event, on, bySubject)
					g.has(item("qits-1", "IMPLEMENTING"))
					if !pauses {
						g.want(1)
						return
					}
					g.want(0)
					g.has(item("qits-1", "IMPLEMENTING"), item("qits-2", "IMPLEMENTING"))
					g.want(map[bool]int{true: 1}[on != ""])
					g.waitEnds(on)
					g.want(1)
				})
			}
		}
	}
}

// declares inserts an open wait on event ("" for a timer) for the item on ("" for none).
func (g *goals) declares(event, on string, bySubject bool) {
	g.t.Helper()
	id, subject, expires := uuid.MustParse(g.id), g.row(g.id).CommissionedTokenSubject, time.Now().Add(12*time.Hour)
	p := store.InsertWaitParams{ID: uuid.New(), Label: "something", CreatedAt: time.Now(), ExpiresAt: &expires, WaiterSubject: subject}
	if event != "" {
		p.EventName, p.Selection = &event, ptr("{}")
	}
	if on != "" {
		p.WorkQualifiedID = &on
	}
	if p.AgentID = &id; bySubject {
		p.AgentID, p.ProjectAgentSubject, p.ProjectSlug, p.WorkID = nil, subject, ptr("qits"), ptr(uuid.New())
	}
	if _, err := g.q.InsertWait(context.Background(), p); err != nil {
		g.t.Fatal(err)
	}
}

// waitEnds closes the agent's open waits for qid ("" for those that name no item).
func (g *goals) waitEnds(qid string) {
	g.t.Helper()
	if _, err := g.db.Exec(context.Background(), "update agent_wait set state = 'MATCHED', closed_at = now() where state = 'OPEN' and coalesce(work_qualified_id, '') = $1", qid); err != nil {
		g.t.Fatal(err)
	}
	g.passes()
}

// Whatever happens to the items, and whatever the daemon says of a message, the next goal comes half an hour after the
// last one, and only if the agent sits idle then with an item that can go on.
func TestAGoalIsSentAgainHalfAnHourLater(t *testing.T) {
	for _, standing := range []bool{false, true} {
		for _, old := range []bool{false, true} {
			t.Run(fmt.Sprintf("standing=%v old=%v", standing, old), func(t *testing.T) {
				g := newGoalsOf(t, standing, old)
				g.has(item("qits-1", "READY_FOR_DEV"))
				g.turn()
				first := g.want(1)
				if g.dueBy(29*time.Minute) != 0 || g.dueBy(31*time.Minute) != 1 {
					t.Fatal("the next goal is not due in half an hour")
				}
				g.declares("", "qits-1", false) // a timer does not silence it
				for _, status := range []string{"IMPLEMENTING", "IMPLEMENTED", "VERIFYING"} {
					g.has(item("qits-1", status), item("qits-2", status))
					g.turn()
					g.passes()
				}
				g.want(1)

				g.on("UserPromptSubmit")
				g.again()
				g.want(1) // it works
				g.on("Stop")
				g.passes()
				if again := g.want(2); again != first {
					t.Fatalf("%q, want %q", again, first)
				}
				g.turn()
				g.passes()
				g.want(2)

				// With nothing left to do there is none, and a new item brings one at once.
				g.has(item("qits-1", "VERIFIED"))
				g.again()
				g.want(2)
				if g.dueBy(24*time.Hour) != 0 {
					t.Fatal("a goal is due for an agent whose items are VERIFIED")
				}
				g.has(item("qits-1", "VERIFIED"), item("qits-3", "READY_FOR_DEV"))
				g.want(3)
			})
		}
	}
}

// What a version before left of a goal it sent: no next one is due, and told and sent name items.
func TestAnAgentWithAGoalOfTheVersionBefore(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "VERIFYING"))
	if _, err := g.db.Exec(context.Background(), `insert into agent_goal (agent_id, told, sent, active) values ($1, '{"qits-1":"VERIFIED"}', 'qits-1 VERIFIED',
		'{"text":"VERIFIED or later: qits-1.","items":"qits-1 VERIFIED"}') on conflict (agent_id) do update set due_at = null, due_since = null,
		told = excluded.told, sent = excluded.sent, active = excluded.active, anew = false`, g.id); err != nil {
		t.Fatal(err)
	}
	g.passes()
	g.want(1)
}

func TestAnUnmetNeedIsNamedOnce(t *testing.T) {
	g := newGoals(t)
	w := needs("qits-1", "READY_FOR_DEV", agents.Need{QualifiedID: ptr("qits-7"), Status: "VERIFIED"}, agents.Need{QualifiedID: ptr("qits-8"), Status: "DONE", Met: true},
		agents.Need{Title: "Branch ticket/nodes-32 in nodes/nodes-control-goservice", Status: "LIVE"})
	named := func(want int) {
		t.Helper()
		if said := g.h.said(); strings.Count(strings.Join(said, "\n"), "qits-1 (needs qits-7 at VERIFIED") != want {
			t.Fatalf("not named %d times: %q", want, said)
		}
	}
	g.has(w)
	g.want(0)
	if said := g.h.said(); len(said) != 1 || !strings.Contains(said[0], " and Branch ticket/nodes-32 in nodes/nodes-control-goservice)") ||
		!strings.Contains(said[0], "or give the item back") || strings.Contains(said[0], "qits-8") {
		t.Fatalf("said %q", said)
	}
	for range 3 {
		g.again()
	}
	named(1)

	// Beside an item that can go on, the need is not named again, and the goal comes.
	g.has(w, item("qits-2", "IMPLEMENTED"))
	g.want(1)
	g.again()
	g.want(2)
	named(1)

	// A need that comes anew is news.
	g.has(item("qits-1", "READY_FOR_DEV"))
	g.again()
	g.has(w)
	g.again()
	g.again()
	named(2)
	g.want(3)
}

// An item blocked solely by UNMET_NEEDS still emits needsNote, while EXPLICIT (even with unmet needs) suppresses it.
func TestUnmetNeedsBlockSourceEmitsNeedsNote(t *testing.T) {
	t.Run("UNMET_NEEDS emits needsNote", func(t *testing.T) {
		g := newGoals(t)
		w := needs("qits-1", "READY_FOR_DEV", agents.Need{QualifiedID: ptr("qits-7"), Status: "VERIFIED"})
		w.Blocked, w.BlockSource = ptr(true), ptr("UNMET_NEEDS")
		g.has(w)
		g.want(0)
		if said := g.h.said(); len(said) != 1 || !strings.Contains(said[0], "What these items need is not met yet: qits-1 (needs qits-7 at VERIFIED)") {
			t.Fatalf("said %q", said)
		}
	})

	t.Run("EXPLICIT with unmet needs suppresses needsNote", func(t *testing.T) {
		g := newGoals(t)
		w := needs("qits-1", "READY_FOR_DEV", agents.Need{QualifiedID: ptr("qits-7"), Status: "VERIFIED"})
		w.Blocked, w.BlockSource = ptr(true), ptr("EXPLICIT")
		g.has(w)
		g.want(0)
		if said := g.h.said(); len(said) != 0 {
			t.Fatalf("explicitly blocked item should not emit needsNote, said %q", said)
		}
	})
}

// Many needs stay below the length a harness takes.
func TestManyUnmetNeeds(t *testing.T) {
	g := newGoals(t)
	var many []agents.WorkItem
	for i := range 400 {
		many = append(many, needs(fmt.Sprintf("qits-%d", 5000+i), "IMPLEMENTED", agents.Need{QualifiedID: ptr("qits-7"), Status: "VERIFIED"}))
	}
	g.has(many...)
	if said := g.h.said(); len(said) != 1 || len(said[0]) > 3900 || !strings.Contains(said[0], "qits-5000 (needs") || !strings.Contains(said[0], "and more: `qits work list") {
		t.Fatalf("said %q", said)
	}
}

// A notice and a goal are messages of their own, in either order, and a working agent gets no goal.
func TestAGoalGoesOutAlone(t *testing.T) {
	g := newGoals(t)
	g.on("UserPromptSubmit")
	g.has(item("qits-1", "READY_FOR_DEV"))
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
	if said := g.h.said(); !slices.Equal(said, []string{"<q.n>before</q.n>", text}) {
		t.Fatalf("said %q", said)
	}

	// The goal is held by the daemon, and a notice comes: it goes out after it.
	g.h.set(func(h *harness) { h.state = "HELD" })
	g.again()
	deliver("after")
	g.pass()
	g.h.set(func(h *harness) { h.state = "" })
	g.pass()
	g.pass()
	second := g.want(2)
	if said := g.h.said(); !slices.Equal(said, []string{"<q.n>before</q.n>", text, second, "<q.n>after</q.n>"}) || g.row(g.id).PendingText != nil {
		t.Fatalf("said %q", said)
	}
}

// The dispatch tells its agent the phases, and the desk and the Refiner hold no items: none gets a goal,
// whatever claims it may have.
func TestWhoGetsNoGoal(t *testing.T) {
	g := newGoals(t)
	dispatched, _ := g.placed("w-1", "go")
	g.claim(dispatched, "qits-1")
	g.claim(g.projectAgent("desk", "project.work", "desk-delivery", projectID, "").String(), "qits-2")
	g.claim(g.projectAgent("refiner", "project.refiner", "named-agent", projectID, "").String(), "qits-3")
	held := []agents.WorkItem{item("qits-1", "READY_FOR_DEV"), item("qits-2", "READY_FOR_DEV"), item("qits-3", "READY_FOR_DEV")}
	g.projects.set(func(f *fakeProjects) { f.held = map[string][]agents.WorkItem{dispatched: held} })
	g.passes()
	if g.dueBy(time.Hour) != 0 {
		t.Fatal("a goal is due")
	}
	g.want(0)
}

func TestGoalsCanBeTurnedOff(t *testing.T) {
	g := newGoals(t, func(a *config.Agents) { a.Goals = false })
	g.has(item("qits-1", "READY_FOR_DEV"))
	g.want(0)
}

// Items that cannot be read are asked for again soon.
func TestAGoalWaitsForTheItems(t *testing.T) {
	g := newGoals(t)
	g.on("UserPromptSubmit")
	g.has(item("qits-1", "READY_FOR_DEV"))
	g.projects.set(func(f *fakeProjects) { f.workErr = errors.New("away") })
	g.on("Stop")
	g.pass()
	g.projects.set(func(f *fakeProjects) { f.workErr = nil })
	g.pass()
	g.want(0)
	if g.dueBy(time.Minute) != 1 {
		t.Fatal("it is not tried again")
	}
	g.again()
	g.want(1)
}

// A goal that cannot be typed is taken back and built anew a minute later, if there still is a reason.
func TestADroppedGoalIsBuiltAnew(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.state, h.reason, h.drops = "HELD", "DRAFT", true })
	g.has(item("qits-1", "READY_FOR_DEV"))
	if r := g.row(g.id); r.PendingText != nil || r.SaidID != nil {
		t.Fatalf("%+v", r)
	}
	for range 3 {
		g.passes()
	}
	g.want2(1, 0)
	if g.dueBy(50*time.Second) != 0 || g.dueBy(70*time.Second) != 1 {
		t.Fatal("it is not due in a minute")
	}
	g.again()
	g.want2(2, 0)
	g.h.set(func(h *harness) { h.state = "" })
	g.again()
	g.want2(3, 1)
	g.holds(item("qits-1", "VERIFIED"))
	g.again()
	g.want2(3, 1)
}

// want2 checks how many goals the daemon was asked to type, and how many it typed.
func (g *goals) want2(asked, typed int) {
	g.t.Helper()
	if a, n := len(g.goals()), len(g.h.said()); a != asked || n != typed {
		g.t.Fatalf("%d asked and %d typed, want %d and %d", a, n, asked, typed)
	}
}
