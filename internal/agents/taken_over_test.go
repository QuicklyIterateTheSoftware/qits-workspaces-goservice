package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent is told that its work item went to somebody else (qits-5035).

const stopWorking = ": stop working on it, and say on the item what you have not pushed)"

var (
	nobody  = who{}
	toBob   = who{"bob", "USER", "00000000-0000-4000-8000-0000000000b0"}
	byAlice = map[string]any{"changedBy": "alice", "changedByName": "Alice"}
	aliceTo = "(Alice has assigned qits-100 to bob" + stopWorking
)

func agentWho(name, id string) who { return who{name, "AGENT", id} }

// movedItem hands one EntityAssigned of the item to the listener, extra laid over it.
func (e *env) movedItem(event, item string, from, to who, extra map[string]any) {
	e.t.Helper()
	if err := e.tryMove(event, item, from, to, extra); err != nil {
		e.t.Fatal(err)
	}
	e.idle()
}

func (e *env) tryMove(event, item string, from, to who, extra map[string]any) error {
	e.t.Helper()
	at := time.Now()
	body := map[string]any{"entityId": item, "projectId": projectID, "number": 100, "qualifiedId": "qits-100",
		"archetype": "TICKET", "title": "Do thing", "status": "IMPLEMENTING", "assignedAt": at}
	for _, more := range []map[string]any{from.fields("previousAssignee", "previousAssigneeType", "previousAssigneeId"),
		to.fields("assignee", "assigneeType", "assigneeId"), byAlice, extra} {
		for k, v := range more {
			body[k] = v
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, l := range e.svc.Listeners() {
		if l.ConsumerID == agents.StandingAgentsID {
			return l.Handle(context.Background(), nil, eventstream.Frame{ID: event, Name: agents.NameEntityAssigned, OccurredAt: at, Payload: string(raw)})
		}
	}
	e.t.Fatal("no listener")
	return nil
}

// itemNow is what qits-projects answers for the item.
func (e *env) itemNow(item, status string, holder who) {
	e.projects.mu.Lock()
	defer e.projects.mu.Unlock()
	w := agents.WorkItem{ID: item, QualifiedID: "qits-100", Status: status, Archetype: "TICKET", ProjectID: projectID}
	for to, v := range map[**string]string{&w.Assignee: holder.name, &w.AssigneeType: holder.typ, &w.AssigneeID: holder.id} {
		if v != "" {
			*to = &v
		}
	}
	e.projects.items[item] = w
}

func (e *env) wantPending(id, want string) {
	e.t.Helper()
	if want != "" {
		want = notify.WrapNotification(want)
	}
	if got := deref(e.row(id).PendingText); got != want {
		e.t.Fatalf("the agent was told %q, want %q", got, want)
	}
}

// noProjectList keeps the standing pass from retiring the agent no project declares.
type noProjectList struct{ agents.Projects }

func (noProjectList) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	return nil, errors.New("no project list")
}

// holding is a standing agent without a workspace, so what it is told stays in
// its pending_text.
func holding(t *testing.T) (*env, string, who) {
	e := newEnvWith(t, func(s *agents.Service) { s.Projects = noProjectList{s.Projects} })
	dev := e.developer()
	id := dev.ID.String()
	return e, id, agentWho("developer", id)
}

func TestTheTurnSaysWhoTookTheItem(t *testing.T) {
	for name, c := range map[string]struct {
		to    who
		extra map[string]any
		want  string
	}{
		"to a user":              {toBob, nil, aliceTo},
		"to an agent":            {agentWho("tester", uuid.NewString()), nil, "(Alice has assigned qits-100 to tester" + stopWorking},
		"to a dispatched agent":  {agentWho("qits-100", uuid.NewString()), nil, "(Alice has assigned qits-100 to the agent dispatched for it" + stopWorking},
		"to a name alone":        {who{name: "claude-workstation"}, nil, "(Alice has assigned qits-100 to claude-workstation" + stopWorking},
		"to an id alone":         {who{"", "USER", uuid.NewString()}, nil, "(Alice has assigned qits-100 to somebody else" + stopWorking},
		"to an id as a name":     {who{uuid.NewString(), "USER", uuid.NewString()}, nil, "(Alice has assigned qits-100 to somebody else" + stopWorking},
		"to nobody":              {nobody, nil, "(Alice has unassigned qits-100 from you" + stopWorking},
		"by an id":               {toBob, map[string]any{"changedBy": uuid.NewString(), "changedByName": nil}, "(qits-100 was assigned to bob" + stopWorking},
		"by nobody known":        {nobody, map[string]any{"changedBy": nil, "changedByName": nil}, "(qits-100 was unassigned from you" + stopWorking},
		"by one without a name":  {toBob, map[string]any{"changedBy": "carol", "changedByName": nil}, "(carol has assigned qits-100 to bob" + stopWorking},
		"without a status":       {toBob, map[string]any{"status": nil}, aliceTo},
		"another agent's change": {toBob, map[string]any{"changedBy": "tok-other", "changedByName": "tester"}, "(tester has assigned qits-100 to bob" + stopWorking},
	} {
		t.Run(name, func(t *testing.T) {
			e, id, dev := holding(t)
			e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, c.to, c.extra)
			e.wantPending(id, c.want)
		})
	}
}

// The claim goes as before, and the turn does not depend on it.
func TestTheClaimIsReleasedWithTheTurn(t *testing.T) {
	e, id, dev := holding(t)
	e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", nobody, dev, nil)
	if len(e.held(uuid.MustParse(id))) != 1 {
		t.Fatal("no claim")
	}
	e.movedItem("ev-2", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
	if got := e.held(uuid.MustParse(id)); len(got) != 0 {
		t.Fatalf("the agent still holds %v", got)
	}
	e.wantPending(id, notify.WrapNotification("(Alice has assigned qits-100 to you)")+"\n\n"+notify.WrapNotification(aliceTo))
}

func TestNoTurnForAnItemThatMovedAway(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"by the agent itself": {"changedBy": developerSubject, "changedByName": "developer"},
		"verified":            {"status": "VERIFIED"},
		"done":                {"status": "DONE"},
		"dropped":             {"status": "DROPPED"},
		"resolved":            {"status": "RESOLVED"},
		"obsolete":            {"status": "OBSOLETE"},
	} {
		t.Run(name, func(t *testing.T) {
			e, id, dev := holding(t)
			e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, extra)
			e.wantPending(id, "")
		})
	}
	t.Run("removed", func(t *testing.T) {
		e, id, dev := holding(t)
		e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
		e.wantPending(id, "")
	})
	t.Run("another holder's", func(t *testing.T) {
		e, id, _ := holding(t)
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", agentWho("developer", uuid.NewString()), toBob, nil)
		e.wantPending(id, "")
	})
	t.Run("the same holder by another name", func(t *testing.T) {
		e, id, dev := holding(t)
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, agentWho("dev", id), nil)
		if got := deref(e.row(id).PendingText); strings.Contains(got, "stop working") {
			t.Fatalf("told %q", got)
		}
	})
}

func TestALateMoveIsJudgedByTheItemAsItIsNow(t *testing.T) {
	for name, c := range map[string]struct {
		status string
		holder func(dev who) who
		want   string
	}{
		"with somebody else": {"IMPLEMENTING", func(who) who { return toBob }, aliceTo},
		"back at the agent":  {"IMPLEMENTING", func(dev who) who { return dev }, ""},
		"at an end":          {"VERIFIED", func(who) who { return toBob }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e, id, dev := holding(t)
			e.itemNow("01a250f3-0000-7000-8000-0000000e0001", c.status, c.holder(dev))
			e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
			e.wantPending(id, c.want)
		})
	}
	t.Run("qits-projects is away", func(t *testing.T) {
		e, id, dev := holding(t)
		e.projects.mu.Lock()
		e.projects.down = true
		e.projects.mu.Unlock()
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
		e.wantPending(id, aliceTo)
	})
}

func TestAMoveDeliveredTwiceGivesOneTurn(t *testing.T) {
	e, id, dev := holding(t)
	for range 2 {
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
	}
	e.wantPending(id, aliceTo)
	// A second move is another turn.
	e.movedItem("ev-2", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
	e.wantPending(id, notify.WrapNotification(aliceTo)+"\n\n"+notify.WrapNotification(aliceTo))
}

// The turn fails: the claim and the token's refs go all the same, and the next delivery makes up for
// the turn, once.
func TestATurnThatFailedIsGivenAtTheNextDelivery(t *testing.T) {
	e, id, dev := holding(t)
	e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", nobody, dev, nil)
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	exec := func(q string) {
		t.Helper()
		if _, err := e.db.Exec(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	refs := func() []string {
		e.tokens.mu.Lock()
		defer e.tokens.mu.Unlock()
		return e.tokens.minted["tok-dev"]
	}
	if len(refs()) == 0 {
		t.Fatal("the holder's token has no refs")
	}
	exec("alter table standing_agent_notice rename to standing_agent_notice_away")
	if err := e.tryMove("ev-2", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil); err == nil {
		t.Fatal("a turn that failed is no error")
	}
	if len(e.held(uuid.MustParse(id))) != 0 {
		t.Fatal("the claim stayed")
	}
	if got := refs(); len(got) != 0 {
		t.Fatalf("the token still may push %v", got)
	}
	exec("alter table standing_agent_notice_away rename to standing_agent_notice")
	for range 2 {
		e.movedItem("ev-2", "01a250f3-0000-7000-8000-0000000e0001", dev, toBob, nil)
	}
	e.wantPending(id, aliceTo)
}

func TestAnAdhocAgentIsToldThatItsItemWasTaken(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	fox := agentWho("fox", a.AgentID)
	e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", fox, toBob, nil)
	e.pass()
	if said := strings.Join(e.daemon.turns(), "\n"); strings.Count(said, aliceTo) != 1 {
		t.Fatalf("turns %q", said)
	}
	// A stopped one hears it when its leader starts it.
	if _, err := e.svc.StopAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.setAgent(a.AgentID, func(a *store.AgentWorktree) {
		a.PendingText, a.SaidID, a.SaidText, a.SaidAt, a.SaidFirstAt = nil, nil, nil, nil, nil
	})
	e.movedItem("ev-2", "01a250f3-0000-7000-8000-0000000e0002", fox, nobody, nil)
	e.pass()
	e.wantPending(a.AgentID, "(Alice has unassigned qits-100 from you"+stopWorking)
	if got := e.row(a.AgentID); got.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("the agent is %s", got.RunState)
	}
}

// --- agents the platform dispatched for the item ---------------------------------------------------

func TestADispatchedAgentIsToldOnceThatItsItemWasTaken(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("01a250f3-0000-7000-8000-0000000a0001", "go")
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", nil)
	was := agentWho("01a250f3-0000-7000-8000-0000000a0001", id)
	for range 2 {
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", was, toBob, nil)
		e.pass()
	}
	if said := strings.Join(e.daemon.turns(), "\n"); strings.Count(said, aliceTo) != 1 {
		t.Fatalf("turns %q", said)
	}
	if a := e.row(id); a.State != apigen.AgentStateActive.String() || a.RunState != apigen.AgentRunStateRunning.String() || *a.WorkspaceID != slot || a.CommissionedTokenID == nil {
		t.Fatalf("the agent was touched: %+v", a)
	}
}

func TestADispatchedAgentIsTheHolderByItsID(t *testing.T) {
	e := newEnv(t)
	id, subject := e.stoppedAgent("01a250f3-0000-7000-8000-0000000a0001")
	other, _ := e.stoppedAgent("01a250f3-0000-7000-8000-0000000a0002")
	for i, c := range []struct {
		from, to who
		told     bool
	}{
		{agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, true},
		{who{name: subject}, toBob, true},
		{who{name: "bob"}, nobody, false},
		{nobody, toBob, false},
		{who{"01a250f3-0000-7000-8000-0000000a0001", "USER", id}, toBob, false},
		{who{"01a250f3-0000-7000-8000-0000000a0001", "AGENT", "no id"}, toBob, false},
		{agentWho("01a250f3-0000-7000-8000-0000000a0001", uuid.NewString()), toBob, false},
		{agentWho("01a250f3-0000-7000-8000-0000000a0001", id), agentWho("01a250f3-0000-7000-8000-0000000a0001", strings.ToUpper(id)), false},
	} {
		e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
		e.movedItem(uuid.NewString(), "01a250f3-0000-7000-8000-0000000a0001", c.from, c.to, nil)
		if got := deref(e.row(id).PendingText); (got != "") != c.told {
			t.Errorf("%d: told %q, want told %v", i, got, c.told)
		}
	}
	e.wantPending(other, "")
	// Its own change, and an item at an end.
	e.movedItem("ev-own", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), nobody, map[string]any{"changedBy": subject})
	e.movedItem("ev-end", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), nobody, map[string]any{"status": "VERIFIED"})
	e.wantPending(id, "")
}

func TestATakenItemStartsNoStoppedAgent(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.stoppedAgent("01a250f3-0000-7000-8000-0000000a0001")
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, nil)
		e.pass()
		e.wantPending(id, aliceTo) // for its next start
		if a := e.row(id); a.RunState != apigen.AgentRunStateStopped.String() || a.State != apigen.AgentStateActive.String() {
			t.Fatalf("the agent is %s %s", a.State, a.RunState)
		}
	})
	for _, runtime := range []string{apigen.WorkspaceRuntimeStatusStopped.String(), apigen.WorkspaceRuntimeStatusFailed.String()} {
		t.Run("its workspace "+runtime, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.placed("01a250f3-0000-7000-8000-0000000a0001", "go")
			e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
			e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeStatus, w.LeaseID = runtime, nil })
			e.daemon.setLive(slot, false)
			e.svc.Listener().DaemonDisconnected(slot)
			e.idle()
			before := e.starts(slot)
			e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, nil)
			e.pass()
			if n := e.starts(slot); n != before {
				t.Fatalf("the workspace was started %d time(s)", n-before)
			}
			if a := e.row(id); a.State != apigen.AgentStateActive.String() || a.RunState != apigen.AgentRunStateRunning.String() || a.PendingText != nil {
				t.Fatalf("the agent was touched: %+v", a)
			}
		})
	}
	t.Run("queued", func(t *testing.T) {
		e := newEnv(t)
		e.leaseWaits()
		id := e.dispatch("01a250f3-0000-7000-8000-0000000a0001", "go").Agent.AgentID
		if a := e.row(id); a.RunState != apigen.AgentRunStateQueued.String() {
			t.Fatalf("the agent is %s", a.RunState)
		}
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, nil)
		if got, want := deref(e.row(id).PendingText), "go\n\n"+notify.WrapNotification(aliceTo); got != want { // part of its first turn
			t.Fatalf("the agent was told %q, want %q", got, want)
		}
	})
	t.Run("obsolete", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.stoppedAgent("01a250f3-0000-7000-8000-0000000a0001")
		e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
		e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, nil)
		e.wantPending(id, "")
	})
}

// The waits an agent declared stay open when its item is taken.
func TestATakenItemLeavesItsWaitsOpen(t *testing.T) {
	e := newEnv(t)
	id, _ := e.stoppedAgent("01a250f3-0000-7000-8000-0000000a0001")
	agent := uuid.MustParse(id)
	expires := time.Now().Add(time.Hour)
	if _, err := e.q.InsertWait(context.Background(), store.InsertWaitParams{ID: uuid.New(), AgentID: &agent, Label: "the build",
		EventName: ptr("EntityTransitioned"), CreatedAt: time.Now(), ExpiresAt: &expires, WaiterSubject: ptr("tok")}); err != nil {
		t.Fatal(err)
	}
	e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000a0001", agentWho("01a250f3-0000-7000-8000-0000000a0001", id), toBob, nil)
	e.pass()
	if n, err := e.q.CountOpenWaitsOfAgent(context.Background(), agent); err != nil || n != 1 {
		t.Fatalf("%d open waits, %v", n, err)
	}
}

// An idle dispatched agent is nudged to carry on, unless its item is another's by id.
func TestAnAgentIsNotNudgedToCarryOnWithATakenItem(t *testing.T) {
	for name, c := range map[string]struct {
		holder func(id string) who
		away   bool
		nudged bool
	}{
		"a user's":                    {func(string) who { return toBob }, false, false},
		"another agent's":             {func(string) who { return agentWho("01a250f3-0000-7000-8000-0000000a0001", uuid.NewString()) }, false, false},
		"its own":                     {func(id string) who { return agentWho("01a250f3-0000-7000-8000-0000000a0001", strings.ToUpper(id)) }, false, true},
		"nobody's":                    {func(string) who { return nobody }, false, true},
		"an old name's":               {func(string) who { return who{name: "claude-workstation"} }, false, true},
		"a type's without an id":      {func(string) who { return who{"bob", "USER", ""} }, false, true},
		"unknown, qits-projects away": {func(string) who { return toBob }, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, _ := e.placed("01a250f3-0000-7000-8000-0000000a0001", "go")
			e.itemNow("01a250f3-0000-7000-8000-0000000a0001", "IMPLEMENTING", c.holder(id))
			e.projects.mu.Lock()
			e.projects.down = c.away
			e.projects.mu.Unlock()
			e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
			e.quiet(id, time.Hour)
			e.pass()
			if got := slices.Contains(e.daemon.turns(), agents.NudgeText("01a250f3-0000-7000-8000-0000000a0001")); got != c.nudged || (e.row(id).NudgeCount == 1) != c.nudged {
				t.Fatalf("nudged %v, count %d, want %v", got, e.row(id).NudgeCount, c.nudged)
			}
		})
	}
	// The nudge about its own block says nothing of carrying on.
	t.Run("a user's, blocked by the agent", func(t *testing.T) {
		e := newEnv(t)
		id, _ := e.placed("01a250f3-0000-7000-8000-0000000a0001", "go")
		e.itemNow("01a250f3-0000-7000-8000-0000000a0001", "IMPLEMENTING", toBob)
		e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
		if _, err := e.svc.MarkBlocked(context.Background(), "01a250f3-0000-7000-8000-0000000a0001", true, ptr("EXPLICIT"), e.row(id).CommissionedTokenSubject); err != nil {
			t.Fatal(err)
		}
		e.quiet(id, time.Hour)
		e.pass()
		if !slices.Contains(e.daemon.turns(), agents.SelfBlockedNudgeText("01a250f3-0000-7000-8000-0000000a0001")) {
			t.Fatalf("turns %v", e.daemon.turns())
		}
	})
}

// The new holder's turn fails: its token still gets the item's refs, and the refs of the previous one go.
func TestTheRefsFollowTheItemAlthoughTheNewHoldersTurnFailed(t *testing.T) {
	e, _, dev := holding(t)
	ctx := context.Background()
	row, err := e.q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID,
		ProjectSlug: ptr("qits"), AgentName: ptr("architect"), Surface: ptr(agents.DefaultStandingSurface),
		Description: ptr("a"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	e.setAgent(row.ID.String(), func(a *store.AgentWorktree) {
		a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken = ptr("tok-arch"), ptr("arch"), ptr("secret")
	})
	e.movedItem("ev-1", "01a250f3-0000-7000-8000-0000000e0001", nobody, dev, nil)
	if _, err := e.db.Exec(ctx, "alter table standing_agent_notice rename to standing_agent_notice_away"); err != nil {
		t.Fatal(err)
	}
	// The architect is first in the roster, so its failure comes before the developer's claim is released.
	if err := e.tryMove("ev-2", "01a250f3-0000-7000-8000-0000000e0001", dev, agentWho("architect", row.ID.String()), nil); err == nil {
		t.Fatal("a turn that failed is no error")
	}
	e.tokens.mu.Lock()
	defer e.tokens.mu.Unlock()
	if was, is := e.tokens.minted["tok-dev"], e.tokens.minted["tok-arch"]; len(was) != 0 || len(is) != 2 {
		t.Fatalf("the previous holder may push %v, the new one %v", was, is)
	}
}
