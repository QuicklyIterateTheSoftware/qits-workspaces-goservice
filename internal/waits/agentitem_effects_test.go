package waits

import (
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The item an agent names with its wait is said in its turns and changes nothing else (qits-5106).
func TestTheItemOfAnAgentsWaitIsSaidAndChangesNothing(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-item")
	work := &HeldFor{ID: uuid.New(), QualifiedID: "qits-77"}
	declare := func(label, entity string) store.AgentWait {
		d := decl(label, entityVerified(t, entity), hours(1))
		d.Work = work
		return must(e.s.Create(e.ctx(), id, d))(t)
	}
	w := declare("e-1 verified", "e-1")
	eq(t, deref(w.WorkQualifiedID), "qits-77")
	eq(t, *w.WorkID, work.ID)
	if len(e.reporter.of(work.ID.String())) != 0 {
		t.Error("the item was reported as waiting")
	}
	// A project agent's waits on the item do not count or relay it.
	eq(t, must(e.q.CountOpenWaitsOfProjectAgent(e.ctx(), store.CountOpenWaitsOfProjectAgentParams{Subject: "s", QualifiedID: "qits-77"}))(t), int64(0))
	eq(t, len(must(e.q.ListOpenProjectAgentWaitsOnItem(e.ctx(), store.ListOpenProjectAgentWaitsOnItemParams{QualifiedID: "qits-77"}))(t)), 0)
	// The item is dropped: the agent's wait stays open.
	must(e.s.OnEvent(e.ctx(), "ev-1", EntityTransitioned, nil, transitioned(work.ID.String(), "DROPPED")))(t)
	eq(t, e.wait(w.ID).State, store.WaitOpen)

	must(e.s.OnEvent(e.ctx(), "ev-2", EntityTransitioned, nil, transitioned("e-1", "VERIFIED")))(t)
	contains(t, e.pending(id), `Your wait "e-1 verified" for qits-77 matched: EntityTransitioned`)
	eq(t, len(e.reporter.of(work.ID.String())), 0, "the close reports nothing on the item either")
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 0)

	// The cap is per agent, whatever the items.
	for i := range MaxOpen {
		work = &HeldFor{ID: uuid.New(), QualifiedID: "qits-" + string(rune('1'+i))}
		declare("x", uuid.NewString())
	}
	d := decl("one more", entityVerified(t, "e-9"), nil)
	d.Work = work
	if _, err := e.s.Create(e.ctx(), id, d); err == nil {
		t.Error("a ninth wait was taken")
	}
}

func TestTheTurnsNameTheItem(t *testing.T) {
	w := store.AgentWait{Label: "l", AgentID: ptr(uuid.New()), WorkQualifiedID: ptr("qits-7"), SubjectKind: ptr(KindTimer)}
	contains(t, timedOutTurn(w), `Your timer "l" for qits-7 is up`)
	w.SubjectKind, w.EventName = nil, ptr("E")
	contains(t, timedOutTurn(w), `Your wait "l" for qits-7 timed out`)
	contains(t, brokenTurn(w, WhyFinal, "r"), `Your wait "l" for qits-7 can no longer`)
	contains(t, lookedUpTurn(w, KindWorkItem), `Your wait "l" for qits-7 matched when`)
	contains(t, joinedTurn(calledBy(w), joined{branch: "b", qualifiedID: "r-rr-1"}), `Your wait "l" for qits-7 is still open: b joined r-rr-1.`)
}
