package agents_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func wantDesk() agents.ProjectAgent {
	return agents.ProjectAgent{Name: "desk", Surface: "project.work", State: "RUNNING", SessionID: "session-of-the-desk",
		Token: agents.ProjectAgentToken{Kind: "desk-session", Context: projectID}}
}

func wantRoom() agents.ProjectAgent {
	return agents.ProjectAgent{Name: "refinement-qits-9", Surface: "epic.chat", State: "RUNNING",
		Token: agents.ProjectAgentToken{Kind: "refinement", Context: "7", Entity: roomItem}}
}

// roomItem is qits-9.
const roomItem = "01a250f3-0000-7000-8000-000000000009"

// want states the project's agents and answers them by name.
func (e *env) want(list ...agents.ProjectAgent) map[string]agents.ProjectAgentView {
	e.t.Helper()
	got, err := e.svc.WantProjectAgents(context.Background(), projectID,
		agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID, Agents: list})
	if err != nil {
		e.t.Fatalf("want: %v", err)
	}
	out := map[string]agents.ProjectAgentView{}
	for _, a := range got {
		out[a.Name] = a
	}
	return out
}

func (e *env) wantedUp(list ...agents.ProjectAgent) (map[string]agents.ProjectAgentView, int64) {
	e.t.Helper()
	e.want(list...)
	e.pass()
	slot, err := e.q.FindProjectSlot(context.Background(), store.FindProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		e.t.Fatal(err)
	}
	e.up(slot.ID)
	e.pass()
	return e.want(list...), slot.ID
}

func TestAProjectStatesItsAgentsAndTheyKeepTheirSession(t *testing.T) {
	e := newEnv(t)
	first := e.want(wantDesk())["desk"]
	if first.RunState.String() != apigen.AgentRunStateQueued.String() || deref(first.SessionID) != "session-of-the-desk" {
		t.Fatalf("a new desk reads %+v", first)
	}
	// Said again, it is the same agent, and its session is not reset by what the project says.
	other := wantDesk()
	other.SessionID = "another-session"
	if again := e.want(other)["desk"]; again.AgentID != first.AgentID || deref(again.SessionID) != "session-of-the-desk" {
		t.Fatalf("said again, the desk reads %+v", again)
	}
}

func TestRemovingOneProjectAgentLeavesTheOthersRunning(t *testing.T) {
	e := newEnv(t)
	up, slot := e.wantedUp(wantDesk(), wantRoom())
	room := up["refinement-qits-9"]
	token := *e.row(room.AgentID).CommissionedTokenID

	left := e.want(wantDesk())
	if len(left) != 1 || left["desk"].AgentID != up["desk"].AgentID || left["desk"].RunState.String() != apigen.AgentRunStateRunning.String() {
		t.Fatalf("left are %+v", left)
	}
	if gone := e.row(room.AgentID); gone.State != apigen.AgentStateRemoved.String() || gone.CommissionedToken != nil {
		t.Fatalf("the refinement session reads %s, token kept %v", gone.State, gone.CommissionedToken != nil)
	}
	if !slices.Contains(e.tokens.deletedIDs(), token) {
		t.Fatalf("its token %s is not deleted: %v", token, e.tokens.deletedIDs())
	}
	if slices.Contains(e.life.stops, slot) {
		t.Fatal("the workspace was stopped under the desk")
	}
}

func TestAProjectAgentWhoseTokenKindChangesLosesTheOldToken(t *testing.T) {
	e := newEnv(t)
	up, _ := e.wantedUp(wantDesk())
	id := up["desk"].AgentID
	old := e.row(id)

	delivering := wantDesk()
	delivering.Token.Kind = "desk-delivery"
	e.want(delivering)
	e.pass()
	now := e.row(id)
	if deref(now.CommissionedTokenSubject) != "tok-desk-delivery-"+projectID || now.State != apigen.AgentStateActive.String() {
		t.Fatalf("the desk runs as %q", deref(now.CommissionedTokenSubject))
	}
	if !slices.Contains(e.tokens.deletedIDs(), *old.CommissionedTokenID) {
		t.Fatalf("the old token is not deleted: %v", e.tokens.deletedIDs())
	}
	if deref(now.SessionID) != deref(old.SessionID) {
		t.Fatalf("the desk's session went from %q to %q", deref(old.SessionID), deref(now.SessionID))
	}
}

// Its project names itself and the refinement's work item by either id: saying the same by the other
// is no change, or the agent would lose its token and be started again (qits-4935).
func TestAProjectAgentIsTheSameByEitherIDOfItsProjectAndItem(t *testing.T) {
	byName := func() []agents.ProjectAgent {
		desk, room := wantDesk(), wantRoom()
		desk.Token.Context, room.Token.Entity = "qits", "qits-9"
		return []agents.ProjectAgent{desk, room}
	}
	byID := func() []agents.ProjectAgent { return []agents.ProjectAgent{wantDesk(), wantRoom()} }
	for name, c := range map[string]struct {
		first, then func() []agents.ProjectAgent
	}{
		"by the ids, then by name": {byID, byName}, "by name, then by the ids": {byName, byID},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
			up, _ := e.wantedUp(c.first()...)
			e.want(c.then()...)
			e.pass()
			for agent, was := range up {
				before, now := was, e.row(was.AgentID)
				if now.CommissionedTokenID == nil || slices.Contains(e.tokens.deletedIDs(), *now.CommissionedTokenID) || now.RunState != apigen.AgentRunStateRunning.String() ||
					before.RunState.String() != apigen.AgentRunStateRunning.String() {
					t.Errorf("%s: %s with token %v", agent, now.RunState, deref(now.CommissionedTokenID))
				}
			}
			desk, room := e.row(up["desk"].AgentID), e.row(up["refinement-qits-9"].AgentID)
			if deref(desk.TokenContext) != projectID || deref(room.TokenEntity) != roomItem || deref(room.TokenContext) != "7" {
				t.Errorf("kept are %q, %q and %q", deref(desk.TokenContext), deref(room.TokenEntity), deref(room.TokenContext))
			}
			if got := deref(room.TokenEntityQualifiedID); got != "qits-9" {
				t.Errorf("the room's item is kept as %q", got)
			}
			if len(e.tokens.deletedIDs()) != 0 {
				t.Errorf("tokens deleted: %v", e.tokens.deletedIDs())
			}
		})
	}
}

// A refinement's item is one of the project, or the statement is refused and nothing is changed.
func TestARefinementOfAnItemThatCannotBeToldIsRefused(t *testing.T) {
	e := newEnv(t)
	e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
	e.projects.items["other-9"] = agents.WorkItem{ID: "01a250f3-0000-7000-8000-000000000008", QualifiedID: "other-9", ProjectID: "another"}
	e.want(wantDesk(), wantRoom())
	refused := func(ref string, status int) {
		t.Helper()
		room := wantRoom()
		room.Token.Entity = ref
		_, err := e.svc.WantProjectAgents(t.Context(), projectID, agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID,
			Agents: []agents.ProjectAgent{room}})
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != status {
			t.Errorf("%s: %v", ref, err)
		}
	}
	refused("qits-99", http.StatusBadRequest)
	refused("other-9", http.StatusBadRequest)
	e.projects.down = true
	refused("qits-9", http.StatusServiceUnavailable)
	if got := e.want(wantDesk(), wantRoom()); len(got) != 2 {
		t.Errorf("left are %+v", got)
	}
}

func TestAProjectAgentIsStoppedAndStartedAsItsProjectSays(t *testing.T) {
	e := newEnv(t)
	up, _ := e.wantedUp(wantDesk(), wantRoom())
	parked := wantRoom()
	parked.State = "STOPPED"
	if got := e.want(wantDesk(), parked); got["refinement-qits-9"].RunState.String() != apigen.AgentRunStateStopped.String() || got["desk"].RunState.String() != apigen.AgentRunStateRunning.String() {
		t.Fatalf("read %+v", got)
	}
	if got := e.want(wantDesk(), wantRoom())["refinement-qits-9"]; got.RunState.String() != apigen.AgentRunStateRunning.String() || got.AgentID != up["refinement-qits-9"].AgentID {
		t.Fatalf("started again it reads %+v", got)
	}
}

func TestAStatementThatCannotBeRightChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.want(wantDesk())
	bad := map[string]func(*agents.ProjectAgents){
		"a token kind of nobody here": func(p *agents.ProjectAgents) { p.Agents[0].Token.Kind = "workspace-admin" },
		"a desk with a work item":     func(p *agents.ProjectAgents) { p.Agents[0].Token.Entity = "entity-9" },
		"a name twice":                func(p *agents.ProjectAgents) { p.Agents = append(p.Agents, p.Agents[0]) },
		"no state":                    func(p *agents.ProjectAgents) { p.Agents[0].State = "" },
		"an unknown repository":       func(p *agents.ProjectAgents) { p.RepositoryID = "nowhere" },
	}
	for name, change := range bad {
		want := agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID, Agents: []agents.ProjectAgent{wantDesk()}}
		change(&want)
		_, err := e.svc.WantProjectAgents(context.Background(), projectID, want)
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusBadRequest {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Another project's id with this project's repository.
	if _, err := e.svc.WantProjectAgents(context.Background(), "another-project",
		agents.ProjectAgents{ProjectSlug: "x", RepositoryID: repoID}); err == nil {
		t.Error("another project took this project's repository")
	}
	if _, err := e.svc.WantProjectAgents(context.Background(), "00000000-0000-4000-8000-0000000000ff",
		agents.ProjectAgents{ProjectSlug: "ledger", RepositoryID: repoID}); !refusedWith(err, http.StatusBadRequest) {
		t.Errorf("a known project took another's repository: %v", err)
	}
	// Whose the repository is cannot be told while qits-projects is away.
	e.projects.mu.Lock()
	e.projects.slugsDown = true
	e.projects.mu.Unlock()
	if _, err := e.svc.WantProjectAgents(context.Background(), projectID,
		agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID}); err == nil {
		t.Error("taken while qits-projects is away")
	}
	left, err := e.svc.ProjectAgentsOf(context.Background(), projectID)
	if err != nil || len(left) != 1 {
		t.Fatalf("left are %+v (%v)", left, err)
	}
}

// The desk's triggers and waits tell it things while it works (qits-4854): none may get lost, and
// they are heard in the order they were said. The desk has to be busy here: an idle one is told a
// message by the pass that Deliver asks for, and then has it no longer to hear (qits-4983).
func TestEveryMessageToABusyDeskIsKeptInOrder(t *testing.T) {
	e := newEnv(t)
	up, slot := e.wantedUp(wantDesk())
	id := up["desk"].AgentID
	e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
	for _, said := range []string{"first", "second", "third"} {
		d, err := e.svc.Deliver(context.Background(), uuid.MustParse(id), said, false, "")
		if err != nil || d.AgentID == nil {
			t.Fatalf("%s: %+v %v", said, d, err)
		}
		e.idle() // the pass it asked for has run, and the desk still works
	}
	if turns := e.daemon.turns(); len(turns) != 0 {
		t.Fatalf("the busy desk was told %q", turns)
	}
	if got := deref(e.row(id).PendingText); got != "first\n\nsecond\n\nthird" {
		t.Fatalf("the desk still has to hear %q", got)
	}
	if v := e.want(wantDesk())["desk"]; !v.MessageUnheard {
		t.Fatalf("its project reads %+v", v)
	}

	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
	if turns := e.daemon.turns(); !slices.Equal(turns, []string{"first\n\nsecond\n\nthird"}) {
		t.Fatalf("the idle desk was told %q", turns)
	}
	if v := e.want(wantDesk())["desk"]; v.MessageUnheard {
		t.Fatalf("told, its project reads %+v", v)
	}
}
