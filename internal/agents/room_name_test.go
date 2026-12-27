package agents_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
)

// aRoom is a project with a running desk and a running refinement session of qits-9.
func aRoom(t *testing.T) (e *env, room, desk string) {
	t.Helper()
	e = newEnv(t)
	blocked := true
	e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID, Title: "Export", Status: "REFINED",
		Blocked: &blocked, BlockSource: ptr("AGENT_WAITING")}
	e.projects.items[roomItem] = e.projects.items["qits-9"]
	byName := wantRoom()
	byName.Token.Entity, byName.Description = "qits-9", "Export"
	up, _ := e.wantedUp(wantDesk(), byName)
	return e, up["refinement-qits-9"].AgentID, up["desk"].AgentID
}

// A refinement session is named for its item by its daemon, which learns the item with the start.
func TestARefinementSessionStartsWithTheFactsOfItsItem(t *testing.T) {
	e, room, desk := aRoom(t)
	got := e.startRequest(room)
	if deref(got.EntityID) != "qits-9" || got.EntityFacts == nil || deref(got.EntityTitle) != "Export" || deref(got.EntityStatus) != "REFINED" ||
		!got.EntityBlocked || deref(got.BlockSource) != "AGENT_WAITING" || got.WorkID != "" {
		t.Fatalf("started with %+v %+v", got, got.EntityFacts)
	}
	if got := e.startRequest(desk); got.EntityID != nil || got.EntityFacts != nil {
		t.Fatalf("the desk has no item, and started with %+v", got)
	}
}

// qits-projects does not answer: the session starts, and is named by the item's id.
func TestARefinementSessionStartsWithoutTheFacts(t *testing.T) {
	e := newEnv(t)
	e.projects.items["qits-9"] = agents.WorkItem{ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}
	room := wantRoom()
	room.Token.Entity = "qits-9"
	e.want(room)
	e.projects.mu.Lock()
	e.projects.down = true
	e.projects.mu.Unlock()
	e.pass()
	id := e.want(room)["refinement-qits-9"]
	e.up(*id.WorkspaceRowID)
	e.pass()
	if got := e.startRequest(id.AgentID); deref(got.EntityID) != "qits-9" || got.EntityFacts != nil {
		t.Fatalf("started with %+v", got)
	}
}

// Only the refinement session of another project's item names a project to start in; every other start has
// the bytes it had.
func TestARefinementSessionStartsInTheProjectOfItsItem(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	builder := e.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "")
	want := map[uuid.UUID]string{desk: "", builder: ""}
	// A row may have the item's UUID alone: qits-projects tells the rest.
	e.projects.items[roomItem] = agents.WorkItem{ID: roomItem, QualifiedID: "nodes-9", ProjectID: projectID}
	want[e.projectAgent("refinement-nodes-9", "epic.chat", "refinement", "7", roomItem)] = "nodes"
	for item, project := range map[string]string{"qits-9": "", "nodes-7": "nodes", "names-proof-12": "names-proof"} {
		want[e.projectAgent("refinement-"+item, "epic.chat", "refinement", "7", item)] = project
	}
	e.pass()
	e.up(*e.agentRow(desk).WorkspaceID)
	e.pass()
	for id, project := range want {
		req := e.startRequest(id.String())
		body, err := json.Marshal(req)
		if err != nil || req.Project != project || strings.Contains(string(body), `"project":`) != (project != "") {
			t.Errorf("%s starts with %s, want the project %q (%v)", deref(e.agentRow(id).AgentName), body, project, err)
		}
	}
	worker, _ := e.placed("work-1", "do work")
	if req := e.startRequest(worker); req.Project != "" {
		t.Errorf("a work agent starts in the project %q", req.Project)
	}
}

// An item's change reaches its refinement session as new facts for its name, and changes nothing else
// of it: the row, its attention, the lists and the answer say what they said.
func TestAMarkOnlyRenamesTheRefinementSession(t *testing.T) {
	e, room, desk := aRoom(t)
	ctx := context.Background()
	row, others := e.row(room), e.row(desk)
	list, err := e.svc.ProjectAgentsOf(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	told := func() []call { return e.daemon.callsTo(http.MethodPost, "/entity") }
	turns := len(e.daemon.turns())

	m, err := e.svc.MarkEntity(ctx, "qits-9", agents.Facts{Title: ptr("Export all"), Status: ptr("DROPPED"), Blocked: true}, ptr("EXPLICIT"), ptr("a-person"))
	if err != nil || m.AgentID != nil || m.Applied {
		t.Fatalf("no agent works on it, and it answers %+v (%v)", m, err)
	}
	got := told()
	if len(got) != 1 {
		t.Fatalf("told %+v", got)
	}
	body := map[string]any{}
	if raw, err := json.Marshal(got[0].body); err != nil || json.Unmarshal(raw, &body) != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"title": "Export all", "status": "DROPPED", "blocked": true, "blockSource": "EXPLICIT"}); !reflect.DeepEqual(body, want) {
		t.Fatalf("told %v, want %v", body, want)
	}

	// Only whether it is blocked, or another item: no one is told.
	if _, err := e.svc.MarkBlocked(ctx, "qits-9", true, ptr("EXPLICIT"), nil); err != nil {
		t.Fatal(err)
	}
	e.projects.items["qits-10"] = agents.WorkItem{ID: "01a250f3-0000-7000-8000-000000000010", QualifiedID: "qits-10", ProjectID: projectID}
	if _, err := e.svc.MarkEntity(ctx, "qits-10", agents.Facts{Title: ptr("Another")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(told()); n != 1 {
		t.Fatalf("told %d times", n)
	}

	e.pass()
	if now := e.row(room); !reflect.DeepEqual(now, row) {
		t.Errorf("the session's row was\n%+v\nand is\n%+v", row, now)
	}
	if now := e.row(desk); !reflect.DeepEqual(now, others) {
		t.Errorf("the desk's row was\n%+v\nand is\n%+v", others, now)
	}
	if now, err := e.svc.ProjectAgentsOf(ctx, projectID); err != nil || !reflect.DeepEqual(now, list) {
		t.Errorf("the project's agents read\n%+v\nand now\n%+v (%v)", list, now, err)
	}
	if n := len(e.daemon.turns()); n != turns {
		t.Errorf("%d turns were said", n-turns)
	}

	// Stopped, it is not told: its next start reads the item.
	parked := wantRoom()
	parked.State = "STOPPED"
	e.want(wantDesk(), parked)
	if _, err := e.svc.MarkEntity(ctx, "qits-9", agents.Facts{Title: ptr("Later")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(told()); n != 1 {
		t.Fatalf("a stopped session was told: %d", n)
	}
}
