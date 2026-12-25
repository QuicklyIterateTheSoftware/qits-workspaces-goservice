package waits

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestStandingAgentWaitCloseAndJoinDelivery(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx()
	projID := uuid.MustParse(testProject)
	slot, err := e.q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: testRepo})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Microsecond)
	e.s.Now = func() time.Time { return now }
	sa, err := e.q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: testRepo,
		ProjectID: ptr(projID.String()), ProjectSlug: ptr("qits"), AgentName: ptr("developer"),
		Surface: ptr("project.agent"), Description: ptr("dev"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sa.WorkspaceID = &slot.ID
	sa.RunState = apigen.AgentRunStateRunning.String()
	sa.CommissionedTokenSubject = ptr("tok-project-agent-qits-developer")
	if _, err := e.q.UpdateAgent(ctx, agentUpdate(sa)); err != nil {
		t.Fatal(err)
	}

	// Create a project-agent timer wait and let Sweep expire it.
	workID := uuid.New()
	timeout := fromDuration(10 * time.Second)
	_, err = e.s.CreateForProjectAgent(ctx, "tok-project-agent-qits-developer", projID, &workID, "qits-77", "qits",
		Declaration{Label: ptr("check back"), Timeout: &timeout})
	if err != nil {
		t.Fatalf("CreateForProjectAgent: %v", err)
	}
	now = now.Add(time.Minute)
	e.s.Sweep(ctx)

	got, err := e.q.GetAgent(ctx, sa.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deref(got.PendingText), `(timer "check back" for qits-77 is up)`) {
		t.Fatalf("expected direct WAIT turn on standing agent, got: %q", deref(got.PendingText))
	}
	closed := 0
	for _, ev := range e.bus.all() {
		if ev.Name == NameProjectAgentWaitClosed {
			closed++
		}
	}
	if closed != 1 {
		t.Fatalf("expected 1 ProjectAgentWaitClosed event, got %d", closed)
	}

	// Create a preset wait on a release request and notify a JOINED branch.
	e.resolver.answer("qits-rr-42", Resolved{
		SubjectID: "rr-42", SubjectQualifiedID: "qits-rr-42", State: "PENDING", StateAt: ptr(now),
	})
	decl, err := ReleaseRequestDeclaration("qits-rr-42")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.CreateForProjectAgent(ctx, "tok-project-agent-qits-developer", projID, &workID, "qits-77", "qits", decl)
	if err != nil {
		t.Fatalf("CreateForProjectAgent preset: %v", err)
	}
	if err := e.s.announceJoin(ctx, joined{
		eventID: "ev-join-1", branch: "ticket/qits-88", repository: "repo-a",
		requestID: "rr-42", qualifiedID: "qits-rr-42", addedBy: "alice",
	}, ptr(now)); err != nil {
		t.Fatalf("announceJoin: %v", err)
	}

	got, err = e.q.GetAgent(ctx, sa.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(deref(got.PendingText), `ticket/qits-88 joined qits-rr-42`) {
		t.Fatalf("expected direct JOINED WAIT turn on standing agent, got: %q", deref(got.PendingText))
	}
	noticed := 0
	for _, ev := range e.bus.all() {
		if ev.Name == NameProjectAgentWaitNotice {
			noticed++
		}
	}
	if noticed != 1 {
		t.Fatalf("expected 1 ProjectAgentWaitNotice event, got %d", noticed)
	}
}
