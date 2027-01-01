package agents_test

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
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

// nodes is another project, whose item nodes-12 has a refinement session in the workspace of qits.
const (
	nodesProject = "00000000-0000-4000-8000-0000000000d0"
	nodesItem    = "01a250f3-0000-7000-8000-000000000012"
	nodesRepo    = "00000000-0000-4000-8000-0000000000d1"
)

func (e *env) knowsNodes() {
	e.projects.set(func(f *fakeProjects) {
		f.slugs[nodesProject] = "nodes"
		item := agents.WorkItem{ID: nodesItem, QualifiedID: "nodes-12", ProjectID: nodesProject, ProjectSlug: "nodes"}
		f.items["nodes-12"], f.items[nodesItem] = item, item
		f.items["qits-9"] = f.items[roomItem]
	})
	e.repos.Byid[nodesRepo] = lifecycle.RepositoryWithProject{ID: nodesRepo, Name: "nodes-nodes", ProjectID: nodesProject, ProjectSlug: "nodes", MainBranch: "main"}
}

func wantNodesRoom() agents.ProjectAgent {
	return agents.ProjectAgent{Name: "refinement-nodes-12", Surface: "epic.chat", State: "RUNNING",
		Token: agents.ProjectAgentToken{Kind: "refinement", Context: "8", Entity: "nodes-12"}}
}

// asks are the commissions of the refinement sessions' tokens.
func (e *env) asks() (out [][]string) {
	e.tokens.mu.Lock()
	defer e.tokens.mu.Unlock()
	for _, ask := range e.tokens.projectAsks {
		if ask[0] == "refinement" {
			out = append(out, ask)
		}
	}
	return out
}

// The refinement sessions of every project run in one workspace (qits-5404). The token names the item's
// project, also where the row says the item by its UUID alone, and also when it is renewed; the row names
// the workspace's.
func TestARoomOfAnotherProjectsItemRunsHereOnATokenOfThatProject(t *testing.T) {
	for name, entity := range map[string]string{"by the qualified id": "nodes-12", "by the UUID": nodesItem} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.knowsNodes()
			room, own := wantNodesRoom(), wantRoom()
			room.Token.Entity, own.Token.Entity = entity, "qits-9"
			up, slot := e.wantedUp(wantDesk(), own, room)
			row := e.row(up[room.Name].AgentID)
			if row.WorkspaceID == nil || *row.WorkspaceID != slot || row.RunState != apigen.AgentRunStateRunning.String() ||
				deref(row.ProjectSlug) != "qits" || deref(row.TokenEntity) != nodesItem {
				t.Errorf("the room reads %+v", row)
			}
			want := [][]string{{"refinement", "7", "", "qits-9"}, {"refinement", "8", "", entity}}
			if got := e.asks(); !sameAsks(got, want) {
				t.Errorf("minted with %q, want %q", got, want)
			}
			// Said again nothing is new.
			before := e.ids()
			e.want(wantDesk(), own, room)
			e.pass()
			if after := e.ids(); after != before || len(e.asks()) != 2 {
				t.Errorf("%d tokens minted:\n%s\nbefore:\n%s", len(e.asks())-2, after, before)
			}
			if _, err := e.svc.RenewToken(t.Context(), row.ID, true, "alice"); err != nil {
				t.Fatal(err)
			}
			if got := e.asks(); len(got) != 3 || !slices.Equal(got[2], want[1]) {
				t.Errorf("renewed with %q", got)
			}
		})
	}
}

// An entry that cannot be applied is skipped alone: the agent of its name stays as it is, a new one is not
// made, and the other entries are applied (qits-5404).
func TestABadEntryIsSkippedAlone(t *testing.T) {
	e := newEnvWith(t, func(s *agents.Service) { s.Projects = oneAway{s.Projects, "qits-77"} })
	e.knowsNodes()
	e.exec(`create function refuse_entry() returns trigger language plpgsql as $$
		begin raise exception 'refused' using errcode = '23514'; end $$;
		create trigger refuse_entry before insert or update on agent_worktree for each row
		when (new.description = 'refused') execute function refuse_entry()`)
	room := wantRoom()
	room.Token.Entity = "qits-9"
	up, slot := e.wantedUp(wantDesk(), room)
	odd := e.projectAgent("Odd_1", "project.agent", "named-agent", projectID, "")
	e.pass()
	other := agents.ProjectAgent{Name: "refiner", Surface: "project.refiner", State: "STOPPED",
		Token: agents.ProjectAgentToken{Kind: "named-agent", Context: "qits"}}
	rows := func() []store.AgentWorktree {
		return []store.AgentWorktree{e.row(up["desk"].AgentID), e.row(up[room.Name].AgentID), e.row(odd.String())}
	}
	// Each is bad in one thing, and says another description, which must not be taken either.
	for i, c := range []struct {
		name   string
		of     agents.ProjectAgent
		change func(a *agents.ProjectAgent)
	}{
		{"an unusable name", wantDesk(), func(a *agents.ProjectAgent) { a.Name = "Odd_1" }},
		{"no surface", wantDesk(), func(a *agents.ProjectAgent) { a.Surface = " " }},
		{"no state", wantDesk(), func(a *agents.ProjectAgent) { a.State = "" }},
		{"an unknown state", wantDesk(), func(a *agents.ProjectAgent) { a.State = "ASLEEP" }},
		{"a token kind of nobody here", wantDesk(), func(a *agents.ProjectAgent) { a.Token.Kind = "workspace-admin" }},
		{"no context", wantDesk(), func(a *agents.ProjectAgent) { a.Token.Context = "" }},
		{"a desk with a work item", wantDesk(), func(a *agents.ProjectAgent) { a.Token.Entity = "qits-9" }},
		{"a room without one", room, func(a *agents.ProjectAgent) { a.Token.Entity = "" }},
		{"an item that is not there", room, func(a *agents.ProjectAgent) { a.Token.Entity = "qits-99" }},
		{"an item that is away", room, func(a *agents.ProjectAgent) { a.Token.Entity = "qits-77" }},
		{"a write that is refused", wantDesk(), func(a *agents.ProjectAgent) { a.Description = "refused" }},
	} {
		bad, fresh := c.of, c.of
		bad.Description, fresh.Description = "changed", "changed"
		c.change(&bad)
		c.change(&fresh)
		if fresh.Name = "fresh"; bad.Name == "Odd_1" {
			fresh.Name = "Fresh_1"
		}
		statement := []agents.ProjectAgent{bad, fresh}
		for _, a := range []agents.ProjectAgent{wantDesk(), room, {Name: "Odd_1"}} {
			if a.Name != bad.Name {
				statement = append(statement, a)
			}
		}
		other.Description = c.name
		before, ids := rows(), len(e.rows())
		got := e.want(append(statement, other)...)
		if i == 0 {
			ids++ // the refiner
		}
		if after := rows(); !reflect.DeepEqual(after, before) {
			t.Errorf("%s:\n%+v\nbefore:\n%+v", c.name, after, before)
		}
		if len(got) != 4 || len(e.rows()) != ids {
			t.Errorf("%s: %d agents answered, %d rows, want %d", c.name, len(got), len(e.rows()), ids)
		} else if d := deref(e.row(got["refiner"].AgentID).Description); d != c.name {
			t.Errorf("%s: the other entry was not applied: %q", c.name, d)
		}
	}
	// Of one name twice the first counts.
	first, second := wantDesk(), wantDesk()
	first.Description, second.Description, second.State = "first", "second", "STOPPED"
	e.want(first, second, room, agents.ProjectAgent{Name: "Odd_1"})
	if now := e.row(up["desk"].AgentID); deref(now.Description) != "first" || now.RunState != apigen.AgentRunStateRunning.String() {
		t.Errorf("named twice, the desk is %s, %q", now.RunState, deref(now.Description))
	}
	// Every entry skipped is no empty statement, and one left out goes.
	if got := e.want(agents.ProjectAgent{Name: "desk"}, agents.ProjectAgent{Name: "Odd_1"}); len(got) != 2 || slices.Contains(e.life.stops, slot) {
		t.Errorf("left are %+v, stopped %v", got, e.life.stops)
	}
	if gone := e.row(up[room.Name].AgentID); gone.State != apigen.AgentStateRemoved.String() {
		t.Errorf("the room that was left out is %s", gone.State)
	}
	if e.want(); !slices.Contains(e.life.stops, slot) {
		t.Error("an empty statement did not stop the workspace")
	}
}

// qits-projects cannot answer for any item: nobody is removed, stopped or changed for it.
func TestAnOutageOfTheItemLookupRemovesNobody(t *testing.T) {
	e := newEnv(t)
	e.knowsNodes()
	room := wantNodesRoom()
	e.wantedUp(wantDesk(), wantRoom(), room)
	e.exec(`update agent_worktree set token_entity_qualified_id = null`) // so every item has to be asked for
	before := e.ids()
	e.projects.set(func(f *fakeProjects) { f.down = true })
	own, fresh := wantRoom(), wantNodesRoom()
	own.Token.Entity, fresh.Name, fresh.Token.Entity = "qits-9", "refinement-nodes-13", "nodes-13"
	for _, list := range [][]agents.ProjectAgent{{wantDesk(), own, room, fresh}, {wantDesk(), own, room}} {
		if got := e.want(list...); len(got) != 3 {
			t.Errorf("answered %+v", got)
		}
		e.pass()
		if after := e.ids(); after != before {
			t.Errorf("after:\n%s\nbefore:\n%s", after, before)
		}
	}
}

// A database that takes no write, and a caller that is gone, are errors and not a success without effect.
func TestAnOutageOfTheDatabaseIsAnError(t *testing.T) {
	e := newEnv(t)
	e.exec(`create function no_writes() returns trigger language plpgsql as $$
		begin raise exception 'the disk is full' using errcode = '53100'; end $$;
		create trigger no_writes before insert on agent_worktree for each row execute function no_writes()`)
	statement := agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: repoID, Agents: []agents.ProjectAgent{wantDesk(), wantRoom()}}
	if got, err := e.svc.WantProjectAgents(t.Context(), projectID, statement); err == nil {
		t.Errorf("answered %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := e.svc.WantProjectAgents(ctx, projectID, statement); err == nil {
		t.Errorf("cancelled, answered %+v", got)
	}
}

// today is the statement of qits-projects as it is sent before qits-5404.
func today() agents.ProjectAgents {
	desk, room := wantDesk(), wantRoom()
	desk.Token.Kind, desk.Token.Context, room.Token.Entity = "desk-delivery", "qits", "qits-9"
	refiner := agents.ProjectAgent{Name: "refiner", Surface: "project.refiner", State: "STOPPED",
		Token: agents.ProjectAgentToken{Kind: "named-agent", Context: "qits"}}
	return agents.ProjectAgents{ProjectSlug: "qits", RepositoryID: byName, Agents: []agents.ProjectAgent{desk, refiner, room}}
}

// everything is every agent's whole row, with what a start, a stop and a token leave behind.
func (e *env) everything() string {
	e.t.Helper()
	var rows string
	if err := e.db.QueryRow(context.Background(), `select string_agg(to_jsonb(a)::text, E'\n' order by id) from agent_worktree a`).Scan(&rows); err != nil {
		e.t.Fatal(err)
	}
	return fmt.Sprintf("%s\n%s\n%d minted", rows, e.ids(), len(e.tokens.projectAsks))
}

// liveToday brings today's statement up: the desk and the room run, the refiner is stopped.
func liveToday(t *testing.T) (*env, int64) {
	t.Helper()
	e := newEnv(t)
	e.knowsNodes()
	up, slot := e.wantedUp(today().Agents...)
	desk, room := e.row(up["desk"].AgentID), e.row(up["refinement-qits-9"].AgentID)
	for _, a := range []store.AgentWorktree{desk, room} {
		if a.RunState != apigen.AgentRunStateRunning.String() || a.SessionID == nil || a.CommandID == nil || a.CommissionedTokenID == nil {
			t.Fatalf("%s is not up: %+v", deref(a.AgentName), a)
		}
	}
	if up["refiner"].RunState != apigen.AgentRunStateStopped {
		t.Fatalf("the refiner is %s", up["refiner"].RunState)
	}
	return e, slot
}

func TestTodaysStatementChangesNothingOfWhatRuns(t *testing.T) {
	e, _ := liveToday(t)
	e.exec(forms["this version"])
	e.pass()
	before := e.everything()
	for i := range 2 {
		if got, err := e.svc.WantProjectAgents(t.Context(), projectID, today()); err != nil || len(got) != 3 {
			t.Fatalf("%+v, %v", got, err)
		}
		e.pass()
		if after := e.everything(); after != before {
			t.Errorf("said %d times:\n%s\nbefore:\n%s", i+1, after, before)
		}
	}
}

// A statement for nodes, an empty one too, is about nodes' own agents: none in the workspace of qits ends,
// the room of nodes' item neither.
func TestAStatementOfAnotherProjectEndsNobodyHere(t *testing.T) {
	e, slot := liveToday(t)
	all := append(today().Agents, wantNodesRoom())
	e.want(all...)
	e.pass()
	if got := e.want(all...)["refinement-nodes-12"]; got.RunState != apigen.AgentRunStateRunning || got.TokenSubject == nil {
		t.Fatalf("the room of nodes-12 reads %+v", got)
	}
	before := e.everything()
	for range 2 {
		got, err := e.svc.WantProjectAgents(t.Context(), nodesProject, agents.ProjectAgents{ProjectSlug: "nodes", RepositoryID: nodesRepo})
		if err != nil || len(got) != 0 {
			t.Fatalf("%+v, %v", got, err)
		}
		e.pass()
		if after := e.everything(); after != before || slices.Contains(e.life.stops, slot) {
			t.Errorf("after, stopped %v:\n%s\nbefore:\n%s", e.life.stops, after, before)
		}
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
		"no slug":                func(p *agents.ProjectAgents) { p.ProjectSlug = " " },
		"no repository":          func(p *agents.ProjectAgents) { p.RepositoryID = "" },
		"another project's slug": func(p *agents.ProjectAgents) { p.ProjectSlug = "ledger" },
		"an unknown repository":  func(p *agents.ProjectAgents) { p.RepositoryID = "nowhere" },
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
	left, err := e.svc.ProjectAgentsOf(context.Background(), "qits")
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
	if got := deref(e.row(id).PendingText); got != "<q.n>first</q.n>\n\n<q.n>second</q.n>\n\n<q.n>third</q.n>" {
		t.Fatalf("the desk still has to hear %q", got)
	}
	if v := e.want(wantDesk())["desk"]; !v.MessageUnheard {
		t.Fatalf("its project reads %+v", v)
	}

	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
	if turns := e.daemon.turns(); !slices.Equal(turns, []string{"<q.n>first</q.n>\n\n<q.n>second</q.n>\n\n<q.n>third</q.n>"}) {
		t.Fatalf("the idle desk was told %q", turns)
	}
	if v := e.want(wantDesk())["desk"]; v.MessageUnheard {
		t.Fatalf("told, its project reads %+v", v)
	}
}

// Renaming ui-builder <-> refiner adopts the existing project agent row in place, preserving its
// agentId, sessionId, workspaceId and stored images across both rollout and rollback (qits-6153).
func TestUiBuilderAndRefinerAdoptInPlace(t *testing.T) {
	e := newEnv(t)
	uiBuilder := agents.ProjectAgent{
		Name: "ui-builder", Surface: "project.ui-builder", Description: "UI builder", State: "STOPPED",
		SessionID: "session-refiner-kept",
		Token:     agents.ProjectAgentToken{Kind: "named-agent", Context: projectID},
	}
	up, slot := e.wantedUp(wantDesk(), uiBuilder)
	orig := up["ui-builder"]
	if orig.SessionID == nil || *orig.SessionID != "session-refiner-kept" {
		t.Fatalf("initial ui-builder reads %+v", orig)
	}
	e.exec(`update agent_worktree set workspace_id = $2 where id = $1`, orig.AgentID, slot)
	e.exec(`insert into agent_prompt_attachment (id, agent_id, mime_type, label, source, bytes, created_at)
		values ('img-1', $1, 'image/png', 'picker', 'ELEMENT', '\x89504e47', now())`, orig.AgentID)
	rowsBefore := len(e.rows())

	// A malformed refiner entry must not drop the existing ui-builder row.
	badRefiner := agents.ProjectAgent{Name: "refiner", Surface: " ", State: "STOPPED",
		Token: agents.ProjectAgentToken{Kind: "named-agent", Context: projectID}}
	if got := e.want(wantDesk(), badRefiner); got["ui-builder"].AgentID != orig.AgentID || len(e.rows()) != rowsBefore {
		t.Fatalf("skipped refiner entry altered ui-builder: %+v (%d rows)", got, len(e.rows()))
	}

	// Forward rollout: ui-builder -> refiner in place.
	refiner := agents.ProjectAgent{
		Name: "refiner", Surface: "project.refiner", Description: "Refiner", State: "STOPPED",
		SessionID: "should-not-replace-existing",
		Token:     agents.ProjectAgentToken{Kind: "named-agent", Context: projectID},
	}
	afterRollout := e.want(wantDesk(), refiner)
	if len(afterRollout) != 2 || len(e.rows()) != rowsBefore {
		t.Fatalf("rollout created or dropped rows: got=%+v rows=%d want=%d", afterRollout, len(e.rows()), rowsBefore)
	}
	rView := afterRollout["refiner"]
	if rView.AgentID != orig.AgentID || rView.Surface != "project.refiner" || deref(rView.SessionID) != "session-refiner-kept" ||
		rView.WorkspaceRowID == nil || *rView.WorkspaceRowID != slot {
		t.Fatalf("rollout did not adopt in place: %+v (orig=%+v)", rView, orig)
	}
	var imgCount int
	if err := e.db.QueryRow(context.Background(), `select count(*) from agent_prompt_attachment where agent_id = $1`, orig.AgentID).Scan(&imgCount); err != nil || imgCount != 1 {
		t.Fatalf("stored images after rollout: count=%d err=%v", imgCount, err)
	}

	// Rollback: refiner -> ui-builder in place.
	afterRollback := e.want(wantDesk(), uiBuilder)
	if len(afterRollback) != 2 || len(e.rows()) != rowsBefore {
		t.Fatalf("rollback created or dropped rows: got=%+v rows=%d want=%d", afterRollback, len(e.rows()), rowsBefore)
	}
	uView := afterRollback["ui-builder"]
	if uView.AgentID != orig.AgentID || uView.Surface != "project.ui-builder" || deref(uView.SessionID) != "session-refiner-kept" ||
		uView.WorkspaceRowID == nil || *uView.WorkspaceRowID != slot {
		t.Fatalf("rollback did not adopt in place: %+v (orig=%+v)", uView, orig)
	}

	// If both are explicitly named together, neither adopts the other.
	both := e.want(wantDesk(), uiBuilder, refiner)
	if len(both) != 3 || both["ui-builder"].AgentID != orig.AgentID || both["refiner"].AgentID == orig.AgentID {
		t.Fatalf("both named together should keep distinct rows: %+v", both)
	}
}
