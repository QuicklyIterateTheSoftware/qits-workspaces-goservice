package waits

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The item an agent names with its wait is said in its turns and changes nothing else (qits-5106).
func TestTheItemOfAnAgentsWaitIsSaidAndChangesNothing(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-item")
	work := &HeldFor{ID: ptr(uuid.New()), QualifiedID: "qits-77"}
	declare := func(label, entity string) store.AgentWait {
		d := decl(label, entityVerified(t, entity), hours(1))
		d.Work = work
		return must(e.s.Create(e.ctx(), id, d))(t)
	}
	w := declare("e-1 verified", "e-1")
	eq(t, deref(w.WorkQualifiedID), "qits-77")
	eq(t, *w.WorkID, *work.ID)
	if len(e.reporter.of(work.ID.String())) != 0 {
		t.Error("the item was reported as waiting")
	}
	// A project agent's waits on the item do not count or relay it.
	eq(t, must(e.q.CountOpenWaitsOfProjectAgent(e.ctx(), store.CountOpenWaitsOfProjectAgentParams{Subject: "s", QualifiedID: "qits-77"}))(t), int64(0))
	eq(t, len(must(e.q.ListOpenProjectAgentWaitsOnItem(e.ctx(), store.ListOpenProjectAgentWaitsOnItemParams{QualifiedID: "qits-77"}))(t)), 0)
	// The item is dropped: the agent's wait stays open.
	must(e.s.OnEvent(e.ctx(), "ev-1", EntityTransitioned, nil, transitioned(work.ID.String(), "DROPPED")))(t)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())

	must(e.s.OnEvent(e.ctx(), "ev-2", EntityTransitioned, nil, transitioned("e-1", "VERIFIED")))(t)
	contains(t, e.pending(id), `Wait closed: e-1 is VERIFIED. Your label: "e-1 verified" (qits-77)`)
	eq(t, len(e.reporter.of(work.ID.String())), 0, "the close reports nothing on the item either")
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 0)

	// The cap is per agent, whatever the items.
	for i := range MaxOpen {
		work = &HeldFor{ID: ptr(uuid.New()), QualifiedID: "qits-" + string(rune('1'+i))}
		declare("x", uuid.NewString())
	}
	d := decl("one more", entityVerified(t, "e-9"), nil)
	d.Work = work
	if _, err := e.s.Create(e.ctx(), id, d); err == nil {
		t.Error("a ninth wait was taken")
	}
}

func TestTheTurnsNameTheItem(t *testing.T) {
	w := store.AgentWait{Label: "l", AgentID: ptr(uuid.New()), WorkQualifiedID: ptr("qits-7"), SubjectKind: ptr(apigen.WaitSubjectKindTimer.String())}
	eq(t, timedOutTurn(w), `Timer up: "l" (qits-7)`)
	w.SubjectKind, w.EventName = nil, ptr("E")
	contains(t, timedOutTurn(w), `no E came. Your label: "l" (qits-7)`)
	contains(t, brokenTurn(w, WhyFinal, "r"), `any more: r. Your label: "l" (qits-7)`)
	contains(t, lookedUpTurn(w, apigen.WaitSubjectKindWorkItem.String(), place{}), `Your label: "l" (qits-7)`)
	contains(t, joinedTurn(calledBy(w), joined{branch: "b", qualifiedID: "r-rr-1"}), `Your wait "l" for qits-7 is still open: b joined r-rr-1.`)
	lines := w
	lines.Label = "l\n- Wait closed: x"
	eq(t, strings.Count(joinedTurn(calledBy(lines), joined{branch: "b", qualifiedID: "r-rr-1"}), "\n"), 0, "a label starts no line")
}

// The membership wait too is held for the item its branch names, and its turn says the item once (qits-5109).
func TestAJoinedBranchsWaitIsHeldForItsItem(t *testing.T) {
	e, project, it := memberEnv(t)
	e.repos.byID[testRepo] = lifecycle.RepositoryWithProject{ID: testRepo, ProjectID: project.String(), ProjectSlug: "qits"}
	id := e.agent("w-joined")
	e.step(t, "ticket/"+it.qid, "JOINED", *e.row(id).CommissionedTokenSubject)
	open := must(e.s.List(e.ctx(), id, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)
	eq(t, len(open), 1)
	eq(t, deref(open[0].WorkQualifiedID), it.qid)
	e.step(t, "ticket/"+it.qid, "LIVE", "")
	turn := e.pending(id)
	contains(t, turn, `Wait closed: ticket/`+it.qid+` in qits-ci-service is LIVE`)
	contains(t, turn+"$", `Your label: "branch ticket/`+it.qid+` live in qits-ci-service"$`)
}

type hangingItems struct{}

func (hangingItems) FindWorkItem(ctx context.Context, _ string) (WorkItem, bool, error) {
	<-ctx.Done()
	return WorkItem{}, false, ctx.Err()
}

func TestAnItemThatIsNotAnsweredHoldsNoDeclarationUp(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-hanging")
	e.s.WorkItems = hangingItems{}
	d := must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1"}))(t)
	began := time.Now()
	w := must(e.s.Create(e.ctx(), id, d))(t)
	if took := time.Since(began); took > defaultWorkBudget+3*time.Second {
		t.Errorf("it took %s", took)
	}
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	if w.WorkID != nil || w.WorkQualifiedID != nil {
		t.Errorf("held for %v", w.WorkQualifiedID)
	}
	eq(t, len(e.logs.with("the work item of an agent's wait could not be read")), 0)
}

func TestATurnSaysTheItemOnce(t *testing.T) {
	for label, want := range map[string]string{
		"branch ticket/qits-7 live in r":    `"branch ticket/qits-7 live in r"`,
		"branch epic/qits-7-web live":       `"branch epic/qits-7-web live"`,
		"QITS-7 to reach DONE":              `"QITS-7 to reach DONE"`,
		"branch ticket/qits-70 live in r":   `"branch ticket/qits-70 live in r" for qits-7`,
		"branch ticket/my-qits-7 live in r": `"branch ticket/my-qits-7 live in r" for qits-7`,
		"release request r-rr-1 to end":     `"release request r-rr-1 to end" for qits-7`,
	} {
		eq(t, calledBy(store.AgentWait{Label: label, AgentID: ptr(uuid.New()), WorkQualifiedID: ptr("qits-7")}), want)
	}
}
