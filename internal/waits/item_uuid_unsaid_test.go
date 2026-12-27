package waits

// qits-4935: qits-projects need not say the UUID of a work item. A wait is held for an item, found by it and
// closed by its events whichever ids the row, the answer and the event have.

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

type oneLifecycle struct{}

func (oneLifecycle) Lifecycles(context.Context) (map[string][]string, error) {
	return map[string][]string{"TICKET": {"IMPLEMENTING", "VERIFIED"}}, nil
}

// unsaid makes qits-projects answer the item by either id, with or without its UUID.
func unsaid(e *env, it item, without bool) {
	m := e.s.WorkItems.(*memberItems)
	m.mu.Lock()
	defer m.mu.Unlock()
	w := m.items[it.qid]
	if w.ID = it.id.String(); without {
		w.ID = ""
	}
	m.items[it.qid], m.items[it.id.String()] = w, w
}

func openOf(t *testing.T, e *env, project uuid.UUID, it item) int {
	t.Helper()
	return len(e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String())))
}

// An add, a review thread and a declaration each hold one wait for the item, and a second telling, before or
// after the UUID is said, none more.
func TestAProjectAgentsWaitsAreHeldWithoutTheItemsUUID(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run(fmt.Sprintf("the UUID is said at first: %v", first), func(t *testing.T) {
			e, project, it := memberEnv(t)
			thread := uuid.NewString()
			tell := func() {
				e.step(t, "ticket/"+it.qid, "JOINED", paSubject)
				e.threadComment(t, thread, paSubject, true, fmt.Sprintf(`,"anchorBranches":[{"branch":"ticket/%s","addedBy":%q,"workQualifiedId":%q}]`, it.qid, paSubject, it.qid))
			}
			unsaid(e, it, !first)
			tell()
			eq(t, openOf(t, e, project, it), 2)
			for _, w := range e.projectAgentWaits(t, project, it, nil) {
				eq(t, w.WorkID != nil, first, "the UUID is written where it is known")
				eq(t, deref(w.WorkQualifiedID), it.qid)
			}
			unsaid(e, it, first)
			tell()
			eq(t, openOf(t, e, project, it), 2, "nothing is declared twice")
			// Its waits are listed by either id, and the item hears of them by one it has.
			for _, by := range []string{it.qid, it.id.String()} {
				ref := must(e.s.itemOf(e.ctx(), holder{subject: paSubject, project: inQits(project)}, by))(t)
				eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, inQits(project), ref, nil))(t)), 2, by)
			}
			named := it.qid
			if first {
				named = it.id.String()
			}
			eq(t, e.reporter.last(t, named).Waiting, true)
		})
	}
}

// The item an agent names with its wait, and a declaration for a status of it.
func TestAnAgentsWaitNamesItsItemWithoutTheUUID(t *testing.T) {
	e, project, it := memberEnv(t)
	unsaid(e, it, true)
	e.s.Lifecycles = oneLifecycle{}
	id := e.agent("w-item")
	e.exec(`update agent_worktree set project_id = $2, project_slug = 'qits' where id = $1`, id, project.String())
	held := must(e.s.workOfAgent(e.ctx(), id, it.qid))(t)
	eq(t, held.QualifiedID, it.qid)
	var d Declaration
	if err := e.s.reaching(e.ctx(), &d, it.qid, []string{"VERIFIED"}); err != nil {
		t.Fatal(err)
	}
	d.Work = held
	w := must(e.s.Create(e.ctx(), id, d))(t)
	eq(t, deref(w.WorkQualifiedID), it.qid)
	eq(t, deref(w.SubjectRef), it.qid)
	for _, by := range []string{it.qid, it.id.String()} {
		ref := must(e.s.itemOfAgent(e.ctx(), id, by))(t)
		eq(t, len(must(e.s.List(e.ctx(), id, ref, nil))(t)), 1, by)
	}
	// A list by the UUID while that cannot be asked for is refused, and not empty.
	e.s.workIDs.Lookup = func(ctx context.Context, ref string) (none workids.Ref, _ bool, _ error) {
		return none, false, errors.New("connection refused")
	}
	_, err := e.s.itemOfAgent(e.ctx(), id, uuid.NewString())
	eq(t, status(err), 503)
	unsaidEvent := `{"entities":[` + itemEvents["by both ids"](it, `,"status":"VERIFIED"`) + `]}`
	eq(t, must(e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, unsaidEvent))(t), 1)
}

// A dropped item ends its waits, whichever ids the rows, the answer and the event have.
func TestADroppedItemEndsItsWaitsInEveryForm(t *testing.T) {
	for named, event := range itemEvents {
		for _, bare := range []bool{false, true} {
			for _, without := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, the row without the UUID %v, the answer without %v", named, bare, without), func(t *testing.T) {
					e, project, it := memberEnv(t)
					unsaid(e, it, false)
					e.step(t, "ticket/"+it.qid, "JOINED", paSubject)
					if bare {
						e.exec(`update agent_wait set work_id = null`)
					}
					unsaid(e, it, without)
					must(e.s.OnEvent(e.ctx(), "ev-1", EntityTransitioned, nil, `{"entities":[`+event(newItem("8"), `,"status":"DROPPED"`)+`]}`))(t)
					eq(t, openOf(t, e, project, it), 1, "another item's")
					must(e.s.OnEvent(e.ctx(), "ev-2", EntityTransitioned, nil, `{"entities":[`+event(it, `,"status":"DROPPED"`)+`]}`))(t)
					eq(t, openOf(t, e, project, it), 0)
				})
			}
		}
	}
}

// oneItemAway cannot answer one ref.
type oneItemAway struct {
	WorkItems
	ref string
}

func (o oneItemAway) FindWorkItem(ctx context.Context, ref string) (WorkItem, bool, error) {
	if ref == o.ref {
		return WorkItem{}, false, errors.New("connection refused")
	}
	return o.WorkItems.FindWorkItem(ctx, ref)
}

// A wait that names its item by the UUID alone may be the one an event with the qualified id is for: while
// that cannot be told the event is owed.
func TestAnEventIsOwedWhileAWaitsUUIDCannotBeAskedFor(t *testing.T) {
	it := newItem("7")
	e := newEnv(t)
	known := withoutUUIDs(knows(it))
	e.s.WorkItems = oneItemAway{known, it.id.String()}
	w := must(e.s.Create(e.ctx(), e.agent("w-ids"), decl("", entityVerified(t, it.id.String()), nil)))(t)
	payload := `{"entities":[` + itemEvents["by its qualified id alone"](it, `,"status":"VERIFIED"`) + `]}`
	if _, err := e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, payload); err == nil {
		t.Fatal("the event is settled, and its wait is open")
	}
	e.s.WorkItems = known
	eq(t, must(e.s.OnEvent(e.ctx(), "ev", EntityTransitioned, nil, payload))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	// And the subject's lookup of before spares the question.
	e.s.WorkItems = itemsAway{}
	w = must(e.s.Create(e.ctx(), e.agent("w-ids-2"), decl("", entityVerified(t, it.id.String()), nil)))(t)
	e.exec(`update agent_wait set subject_id = $2, subject_qualified_id = $3 where id = $1`, w.ID, it.id.String(), it.qid)
	eq(t, must(e.s.OnEvent(e.ctx(), "ev-2", EntityTransitioned, nil, payload))(t), 1)
}

func TestTheQueriesOfWaitsWithoutTheItemsUUID(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("7")
	missing := func(want bool) {
		t.Helper()
		eq(t, must(e.q.AreWaitItemUUIDsMissing(e.ctx()))(t), want)
	}
	must(e.s.Create(e.ctx(), e.agent("w-none"), decl("", runEnds(t, "1"), nil)))(t)
	must(e.paCreate(project, it, decl("a", entityVerified(t, it.id.String()), nil)))(t)
	missing(false)
	must(e.s.CreateForProjectAgent(e.ctx(), paSubject, inQits(project), nil, it.qid, decl("b", entityVerified(t, it.qid), nil)))(t)
	missing(true)
	eq(t, must(e.q.CountOpenWaitsOfProjectAgent(e.ctx(), store.CountOpenWaitsOfProjectAgentParams{Subject: paSubject, QualifiedID: it.qid}))(t), int64(2), "one cap")
	eq(t, len(must(e.q.ListOpenWaitsNamingItems(e.ctx(), EntityTransitioned))(t)), 2)
	eq(t, len(must(e.q.ListOpenWaitsNamingItems(e.ctx(), EntityCommented))(t)), 0)
	e.exec(`update agent_wait set state = 'CANCELLED', closed_at = now() where label = 'a'`)
	eq(t, len(must(e.q.ListOpenWaitsNamingItems(e.ctx(), EntityTransitioned))(t)), 1)
}
