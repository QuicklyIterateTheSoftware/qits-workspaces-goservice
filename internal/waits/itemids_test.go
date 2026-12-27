package waits

// qits-4935: an event of a work item closes the waits on it, whichever of the item's two ids the
// event and the wait name it by.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// itemEvents are the ways an event names an item, and what is beside the ids.
var itemEvents = map[string]func(it item, rest string) string{
	"by its id": func(it item, rest string) string { return `{"entityId":"` + it.id.String() + `"` + rest + `}` },
	"by both ids": func(it item, rest string) string {
		return `{"entityId":"` + it.id.String() + `","qualifiedId":"` + it.qid + `"` + rest + `}`
	},
	"by its qualified id as id": func(it item, rest string) string { return `{"entityId":"` + it.qid + `"` + rest + `}` },
	"by its qualified id alone": func(it item, rest string) string { return `{"qualifiedId":"` + it.qid + `"` + rest + `}` },
}

func knows(items ...item) *memberItems {
	m := &memberItems{items: map[string]WorkItem{}}
	for _, it := range items {
		w := WorkItem{ID: it.id.String(), QualifiedID: it.qid, Archetype: "TICKET", ProjectID: uuid.NewString()}
		m.items[it.qid], m.items[it.id.String()] = w, w
	}
	return m
}

// withoutUUIDs is a qits-projects that takes either id and answers none of the UUIDs of items.
func withoutUUIDs(m *memberItems) *memberItems {
	for ref, w := range m.items {
		w.ID = ""
		m.items[ref] = w
	}
	return m
}

func TestAWaitIsClosedByAnEventThatNamesItsItemByTheOtherID(t *testing.T) {
	it, other := newItem("7"), item{uuid.New(), "ledger-7"}
	for named, event := range itemEvents {
		for i, declared := range []string{it.id.String(), it.qid, it.id.String(), it.qid} {
			t.Run(fmt.Sprintf("%s and an event %s, the UUID answered: %v", declared, named, i < 2), func(t *testing.T) {
				e := newEnv(t)
				e.s.WorkItems = knows(it, other)
				if i >= 2 {
					e.s.WorkItems = withoutUUIDs(knows(it, other))
				}
				id := e.agent("w-ids")
				moved := must(e.s.Create(e.ctx(), id, decl("moved", entityVerified(t, declared), nil)))(t)
				said := must(e.s.Create(e.ctx(), id, decl("said", sel(t, EntityCommented, group(exact("entityId", declared))), nil)))(t)
				desk := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("moved", entityVerified(t, declared), nil), ""))(t)
				moves := func(it item, status string) string {
					return `{"entities":[{"entityId":"` + uuid.NewString() + `","qualifiedId":"qits-8","status":"DONE"},` + event(it, `,"status":"`+status+`"`) + `]}`
				}
				on := func(eventID, name, payload string, want int) {
					t.Helper()
					eq(t, must(e.s.OnEvent(e.ctx(), eventID, name, nil, payload))(t), want, eventID)
				}
				// Another project's item of the same number, and the status of another item, close nothing.
				on("ev-1", EntityTransitioned, moves(other, "VERIFIED"), 0)
				on("ev-2", EntityCommented, event(other, ""), 0)
				on("ev-3", EntityTransitioned, moves(it, "IMPLEMENTED"), 0)
				eq(t, deref(e.wait(moved.ID).SubjectState), "IMPLEMENTED", "the state is recorded")
				on("ev-4", EntityTransitioned, moves(it, "VERIFIED"), 2)
				on("ev-5", EntityCommented, event(it, ""), 1)
				for _, w := range []store.AgentWait{moved, said, desk} {
					eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String(), w.Label)
				}
				eq(t, deref(e.wait(moved.ID).SubjectRef), declared, "what is stored stays as it was declared")
			})
		}
	}
}

// The look-back finds the subject's latest event by either id.
func TestTheLookBackReadsAnEventByEitherIDOfItsItem(t *testing.T) {
	it := newItem("7")
	for named, event := range itemEvents {
		t.Run(named, func(t *testing.T) {
			e := newEnv(t)
			e.s.WorkItems = knows(it)
			now := time.Now()
			for i, status := range []string{"VERIFIED", "IMPLEMENTING"} {
				e.recent.add("ev-"+status, EntityTransitioned, now.Add(time.Duration(i-5)*time.Second), `{"entities":[`+event(it, `,"status":"`+status+`"`)+`]}`)
			}
			id := e.agent("w-ids")
			w := must(e.s.Create(e.ctx(), id, decl("", entityVerified(t, it.id.String()), nil)))(t)
			eq(t, w.State, apigen.AgentWaitStateOpen.String(), "it moved on from VERIFIED")
			e.recent.add("ev-again", EntityTransitioned, now.Add(-time.Second), `{"entities":[`+event(it, `,"status":"VERIFIED"`)+`]}`)
			w = must(e.s.Create(e.ctx(), id, decl("", entityVerified(t, it.id.String()), nil)))(t)
			eq(t, w.State, apigen.AgentWaitStateMatched.String())
			eq(t, deref(w.MatchedEventID), "ev-again")
		})
	}
}

type itemsAway struct{}

func (itemsAway) FindWorkItem(context.Context, string) (WorkItem, bool, error) {
	return WorkItem{}, false, errors.New("connection refused")
}

// An event whose item cannot be looked up stays owed; one whose item is not there is settled.
func TestAnEventOfAnItemThatCannotBeLookedUpIsOwed(t *testing.T) {
	it := newItem("7")
	e := newEnv(t)
	w := must(e.s.Create(e.ctx(), e.agent("w-ids"), decl("", entityVerified(t, it.id.String()), nil)))(t)
	payload := itemEvents["by its qualified id alone"](it, `,"status":"VERIFIED"`)
	payload = `{"entities":[` + payload + `]}`
	e.s.WorkItems = itemsAway{}
	if _, err := e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, payload); err == nil {
		t.Fatal("the event is settled, and its wait is open")
	}
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	// An event with the UUID needs nobody.
	eq(t, must(e.s.OnEvent(e.ctx(), "ev-other", EntityTransitioned, nil, transitioned(uuid.NewString(), "VERIFIED")))(t), 0)
	e.s.WorkItems = knows()
	eq(t, must(e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, payload))(t), 0)
	e.s.WorkItems = knows(it)
	eq(t, must(e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, payload))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
}

// A dropped item ends its project agents' branch waits, by either id.
func TestADroppedItemEndsItsMembershipWaitByEitherID(t *testing.T) {
	for named, event := range itemEvents {
		t.Run(named, func(t *testing.T) {
			e, project, it := memberEnv(t)
			e.step(t, "ticket/"+it.qid, "JOINED", paSubject)
			eq(t, len(e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))), 1)
			must(e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, `{"entities":[`+event(it, `,"status":"DROPPED"`)+`]}`))(t)
			eq(t, len(e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))), 0)
		})
	}
}

// A selection reads only the way an event names its items; everything else stays as it came.
func TestTheViewsOfAnEventDifferOnlyInTheIDs(t *testing.T) {
	it := newItem("7")
	e := newEnv(t)
	e.s.WorkItems = knows(it)
	payload := `{"entityId":"` + it.qid + `","rootEntityId":"` + it.qid + `","projectId":"qits","mentions":["desk"]}`
	got := must(e.s.itemEventOf(e.ctx(), EntityCommented, selection.ParsePayload(payload)))(t)
	eq(t, len(got.views), 3)
	for i, id := range []string{it.qid, it.id.String(), it.qid} {
		for _, c := range []selection.Condition{exact("entityId", id), exact("rootEntityId", id), exact("projectId", "qits"), exact("mentions[]", "desk")} {
			if !selection.GroupMatches(group(c), got.views[i]) {
				t.Errorf("view %d has no %s %s: %v", i, c.Path, c.Value, got.views[i])
			}
		}
	}
	// A release request's event has a qualifiedId of its own.
	other := must(e.s.itemEventOf(e.ctx(), BranchDeliveryChanged, selection.ParsePayload(`{"qualifiedId":"qits-7"}`)))(t)
	eq(t, len(other.views), 1)
}
