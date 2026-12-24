package agents_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// projectAgent queues a project agent (qits-4851).
func (e *env) projectAgent(name, surface, tokenKind, tokenContext, tokenEntity string) uuid.UUID {
	e.t.Helper()
	now := time.Now()
	a, err := e.q.InsertProjectAgent(context.Background(), store.InsertProjectAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID, ProjectID: ptr(projectID), ProjectSlug: ptr("qits"),
		AgentName: ptr(name), Surface: ptr(surface), TokenKind: ptr(tokenKind), TokenContext: ptr(tokenContext),
		TokenEntity: nonBlank(tokenEntity), Harness: store.HarnessClaude, RunState: store.RunQueued,
		CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		e.t.Fatalf("insert project agent %s: %v", name, err)
	}
	return a.ID
}

func (e *env) agentRow(id uuid.UUID) store.AgentWorktree {
	e.t.Helper()
	a, err := e.q.GetAgent(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func TestProjectAgentsShareOneWorkspaceAndNobodyElseJoins(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	builder := e.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "")
	e.pass()

	a, b := e.agentRow(desk), e.agentRow(builder)
	if a.WorkspaceID == nil || b.WorkspaceID == nil || *a.WorkspaceID != *b.WorkspaceID {
		t.Fatalf("the desk is in %v, the ui-builder in %v: they share one workspace", a.WorkspaceID, b.WorkspaceID)
	}
	slot := e.workspace(*a.WorkspaceID)
	if !slot.ProjectAgents || slot.Standing || slot.Adhoc {
		t.Fatalf("their workspace is not the project's: %+v", slot)
	}
	// One that comes later, a refinement session, joins them.
	room := e.projectAgent("refinement-qits-9", "epic.chat", "refinement", "7", "entity-9")
	e.pass()
	if c := e.agentRow(room); c.WorkspaceID == nil || *c.WorkspaceID != slot.ID {
		t.Fatalf("the refinement session is in %v, want %d", c.WorkspaceID, slot.ID)
	}
	// A ticket's agent never does.
	d := e.dispatch("work-1", "do work")
	e.pass()
	if d.Agent.WorkspaceRowID != nil && *d.Agent.WorkspaceRowID == slot.ID {
		t.Fatalf("a WORK agent was placed in the project's workspace %d", slot.ID)
	}
	if w := e.row(d.Agent.AgentID); w.WorkspaceID != nil && *w.WorkspaceID == slot.ID {
		t.Fatalf("a WORK agent was placed in the project's workspace %d", slot.ID)
	}
}

func TestAFailedProjectWorkspaceIsStartedAgainNotReplaced(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	slot := *e.agentRow(desk).WorkspaceID
	// More failures in a row than stop a ticket's agent.
	for i := 0; i < 8; i++ {
		e.setWorkspace(slot, func(w *store.Workspace) {
			w.RuntimeStatus, w.RuntimeError = store.RuntimeFailed, ptr("no space left on device")
		})
		e.pass()
		if a := e.agentRow(desk); a.RunState == store.RunStopped || a.State != store.AgentActive {
			t.Fatalf("after %d failures the desk reads %s %s", i+1, a.State, a.RunState)
		}
	}
	now, err := e.q.FindProjectSlot(context.Background(), store.FindProjectSlotParams{RepositoryID: repoID})
	if err != nil || now.ID != slot {
		t.Fatalf("the project's workspace is %d (%v), want %d kept", now.ID, err, slot)
	}
}

func TestARepositoryHasOneProjectWorkspace(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: repoID}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: repoID}); err == nil {
		t.Fatal("a second ACTIVE project workspace was taken")
	}
}

func nonBlank(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func TestEachProjectAgentStartsOnATokenOfItsOwnKind(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	room := e.projectAgent("refinement-qits-9", "epic.chat", "refinement", "7", "entity-9")
	e.pass()
	e.up(*e.agentRow(desk).WorkspaceID)
	e.pass()

	a, b := e.agentRow(desk), e.agentRow(room)
	if got := deref(a.CommissionedTokenSubject); got != "tok-desk-delivery-"+projectID {
		t.Fatalf("the desk runs as %q", got)
	}
	if got := deref(b.CommissionedTokenSubject); got != "tok-refinement-7" {
		t.Fatalf("the refinement session runs as %q", got)
	}
	want := map[string][]string{
		"desk-delivery": {"desk-delivery", projectID, projectID, ""},
		"refinement":    {"refinement", "7", projectID, "entity-9"},
	}
	if len(e.tokens.projectAsks) != len(want) {
		t.Fatalf("commissioned %v, want one token each", e.tokens.projectAsks)
	}
	for _, got := range e.tokens.projectAsks {
		if !slices.Equal(got, want[got[0]]) {
			t.Fatalf("commissioned %v, want %v", got, want[got[0]])
		}
	}
}

func TestAProjectAgentHasNoOtherKindOfToken(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	for _, c := range []struct{ kind, entity string }{
		{"workspace-admin", ""}, {"project-agent", ""}, // no project agent's kind
		{"refinement", ""},        // a refinement session is of a work item
		{"desk-delivery", "item"}, // and nobody else is
	} {
		_, err := e.q.InsertProjectAgent(context.Background(), store.InsertProjectAgentParams{
			ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID, ProjectID: ptr(projectID), ProjectSlug: ptr("qits"),
			AgentName: ptr("x"), Surface: ptr("project.work"), TokenKind: ptr(c.kind), TokenContext: ptr("c"),
			TokenEntity: nonBlank(c.entity), Harness: store.HarnessClaude, RunState: store.RunQueued, CreatedAt: now, QueuedAt: &now,
		})
		if err == nil {
			t.Fatalf("a project agent of token kind %s, entity %q was taken", c.kind, c.entity)
		}
	}
}

func TestAProjectAgentStartsWithoutAWorktreeOnItsOwnSurface(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	e.up(*e.agentRow(desk).WorkspaceID)
	e.pass()
	req := e.startRequest(desk.String())
	if !req.Standing || req.Adhoc || req.Surface != "project.work" || req.WorkID != "" || req.WrapperBranch != "" || req.AgentConfig != nil {
		t.Fatalf("the desk was started with %+v", req)
	}
	if req.Env["QITS_TOKEN"] != "secret-pa-desk-delivery-"+projectID {
		t.Fatal("the desk does not run on its own token")
	}
	// It is told whose desk it is, so that the waits its CLI declares are the desk's; nobody else is.
	if got := req.Env["QITS_DESK_PROJECT"]; got != projectID {
		t.Fatalf("the desk is told it is the desk of %q", got)
	}
	builder := e.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "")
	e.pass()
	if got, ok := e.startRequest(builder.String()).Env["QITS_DESK_PROJECT"]; ok {
		t.Fatalf("the ui-builder is told it is the desk of %q", got)
	}
}
