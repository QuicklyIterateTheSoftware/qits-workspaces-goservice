package waits

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An ad-hoc agent hears of its waits as a standing one does, also while it is stopped.
func TestAnAdhocAgentHearsOfItsWaits(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx()
	project := uuid.MustParse(testProject)
	now := time.Now().Truncate(time.Microsecond)
	e.s.Now = func() time.Time { return now }
	slot, err := e.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: testRepo, Leader: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.q.InsertAdhocAgent(ctx, store.InsertAdhocAgentParams{ID: uuid.New(), WorkspaceID: &slot.ID, RepositoryID: testRepo,
		ProjectSlug: ptr("qits"), AgentName: ptr("fox"), WrapperBranch: ptr("external/fox"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, PlacedAt: &now})
	if err != nil {
		t.Fatal(err)
	}
	a.RunState, a.CommissionedTokenSubject = apigen.AgentRunStateStopped.String(), ptr("tok-fox")
	if _, err := e.q.UpdateAgent(ctx, agentUpdate(a)); err != nil {
		t.Fatal(err)
	}
	timeout := fromDuration(10 * time.Second)
	if _, err := e.s.Create(ctx, a.ID, Declaration{Label: ptr("its own"), Timeout: &timeout}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateForProjectAgent(ctx, "tok-fox", inQits(project), ptr(uuid.New()), "qits-77",
		Declaration{Label: ptr("by subject"), Timeout: &timeout}); err != nil {
		t.Fatal(err)
	}
	work := HeldFor{QualifiedID: "qits-78"}
	if _, err := e.s.Create(ctx, a.ID, Declaration{Label: ptr("for an item"), Timeout: &timeout, Work: &work}); err != nil {
		t.Fatal(err)
	}
	// What the agent was told of the items it waited for counts no more once the waits end (qits-5415).
	if err := e.q.AgentGoalDue(ctx, store.AgentGoalDueParams{AgentID: a.ID, DueAt: now, Since: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.SettleAgentGoal(ctx, store.SettleAgentGoalParams{AgentID: a.ID, DueAt: &now,
		Told: `{"qits-77":"VERIFIED","qits-78":"VERIFIED","qits-79":"VERIFIED"}`}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	e.s.Sweep(ctx)
	if due, err := e.q.ListDueAgentGoals(ctx, now); err != nil || len(due) != 1 || due[0].Told != `{"qits-79": "VERIFIED"}` || !due[0].DueAt.Equal(now) {
		t.Errorf("goals %+v %v", due, err)
	}
	got, err := e.q.GetAgent(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"its own", "by subject"} {
		if !strings.Contains(deref(got.PendingText), want) {
			t.Errorf("pending text %q lacks %q", deref(got.PendingText), want)
		}
	}
	if got.RunState != apigen.AgentRunStateStopped.String() {
		t.Errorf("run state %s", got.RunState)
	}
}
