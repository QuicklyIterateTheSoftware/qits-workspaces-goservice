package waits

// Java ProjectAgentWaitsTest, case by case: a project agent's waits, held for
// one work item (qits-2596).

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

const paSubject = "tok-project-agent-qits-developer"

type item struct {
	id  uuid.UUID
	qid string
}

func newItem(n string) item { return item{uuid.New(), "qits-" + n} }

func (e *env) paCreate(project uuid.UUID, it item, d Declaration) (store.AgentWait, error) {
	return e.s.CreateForProjectAgent(e.ctx(), paSubject, inQits(project), &it.id, it.qid, d)
}

func TestAProjectAgentDeclaresAWaitHeldForItsItem(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	w := must(e.paCreate(project, it, decl("run 7 green", runEnds(t, "7"), nil)))(t)
	eq(t, deref(w.ProjectAgentSubject), paSubject)
	eq(t, e.projectIDs(w.ID), [2]string{"", project.String()}, "for the version before")
	eq(t, *w.WorkID, it.id)
	eq(t, deref(w.WorkQualifiedID), it.qid)
	eq(t, deref(w.ProjectSlug), "qits")
	eq(t, deref(w.WaiterSubject), paSubject)
	if w.AgentID != nil {
		t.Fatal("one holder only")
	}
	r := e.reporter.last(t, it.id.String())
	eq(t, r.Waiting, true)
	eq(t, r.Cause, CauseWait)
	eq(t, deref(r.WaitingOn), "run 7 green")
	if r.SessionID != nil {
		t.Fatal("a project agent's relay has no session")
	}
	must(e.paCreate(project, it, decl("rr 3 final", requestEnds(t, "rr-3"), nil)))(t)
	eq(t, deref(e.reporter.last(t, it.id.String()).WaitingOn), "run 7 green; rr 3 final")

	other := newItem("1")
	must(e.paCreate(project, other, decl("x", runEnds(t, "8"), nil)))(t)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, inQits(project), nil, nil))(t)), 3)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, inQits(project), &workids.Ref{WorkID: it.id.String()}, nil))(t)), 2)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, inQits(project), nil, ptr(apigen.AgentWaitStateMatched.String())))(t)), 0)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), "tok-project-agent-other", inQits(project), nil, nil))(t)), 0)
	_, err := e.s.GetForProjectAgent(e.ctx(), "tok-project-agent-other", inQits(project), w.ID)
	eq(t, status(err), 404)
}

func TestAProjectAgentsMatchIsAnnouncedAndRelayed(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	w := must(e.paCreate(project, it, decl("run 7", runEnds(t, "7"), nil)))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t), 1)

	row := e.wait(w.ID)
	evs := e.bus.of(NameProjectAgentWaitClosed, w.ID)
	eq(t, len(evs), 1)
	p := payloadOf[projectAgentWaitClosed](t, evs[0].Payload)
	eq(t, evs[0].ID, row.ClosedEventID.String())
	eq(t, evs[0].OccurredAt.Equal(*row.ClosedAt), true)
	eq(t, p.ProjectID, "qits")
	eq(t, p.AgentSubject, paSubject)
	eq(t, p.WorkID, it.id.String())
	eq(t, deref(p.WorkQualifiedID), it.qid)
	eq(t, p.Label, "run 7")
	eq(t, p.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(p.EventName), "ReleaseRequestStepChanged")
	eq(t, deref(p.MatchedEventID), "r-1")
	if p.Reason != nil || row.ClosedTurn != nil {
		t.Fatal("no reason, no turn")
	}
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 0)
	r := e.reporter.last(t, it.id.String())
	eq(t, r.Waiting, false)
	eq(t, r.Cause, CauseMatched)
	if r.WaitingOn != nil {
		t.Fatal("nothing waited on")
	}
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t), 0)
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 1)
}

func TestAMatchWithAnotherWaitOpenStaysWaiting(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	must(e.paCreate(project, it, decl("first", runEnds(t, "7"), nil)))(t)
	must(e.paCreate(project, it, decl("second", runEnds(t, "8"), nil)))(t)
	must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t)
	r := e.reporter.last(t, it.id.String())
	eq(t, r.Waiting, true)
	eq(t, r.Cause, CauseWait)
	eq(t, deref(r.WaitingOn), "second")
}

func TestAProjectAgentsTimerTimesOut(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	w := must(e.paCreate(project, it, decl("later", nil, minutes(30))))(t)
	e.expire(w.ID, 30*time.Minute)
	e.s.Sweep(e.ctx())
	p := payloadOf[projectAgentWaitClosed](t, e.bus.of(NameProjectAgentWaitClosed, w.ID)[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateTimedOut.String())
	if p.EventName != nil {
		t.Fatal("a timer names no event")
	}
	eq(t, e.reporter.last(t, it.id.String()).Cause, CauseTimedOut)
}

func TestAProjectAgentsWaitOnAWithdrawnRequestBreaks(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	request := "qits-x-rr-" + uuid.NewString()
	withdrawn := at("2026-11-08T07:05:00Z")
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "WITHDRAWN",
		StateAt: &withdrawn})
	w := must(e.paCreate(project, it, decl("rr final", requestEnds(t, request), nil)))(t)
	reason := request + " is WITHDRAWN since 07:05 UTC"
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(w.BrokenReason), reason)
	eq(t, len(e.resolver.lookupsOf(request)), 1)
	eq(t, e.resolver.lookupsOf(request)[0], apigen.WaitSubjectKindReleaseRequest.String()+" "+request)
	p := payloadOf[projectAgentWaitClosed](t, e.bus.of(NameProjectAgentWaitClosed, w.ID)[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(p.Reason), reason)
	eq(t, e.reporter.last(t, it.id.String()).Cause, CauseBroken)
}

func TestAProjectAgentCancelsOnlyItsOwnWaitAndOnce(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	w := must(e.paCreate(project, it, decl("x", runEnds(t, "7"), nil)))(t)
	_, err := e.s.CancelForProjectAgent(e.ctx(), "tok-project-agent-other", inQits(project), w.ID)
	eq(t, status(err), 404)
	_, err = e.s.CancelForProjectAgent(e.ctx(), paSubject, of(uuid.New()), w.ID)
	eq(t, status(err), 404)
	must(e.s.CancelForProjectAgent(e.ctx(), paSubject, inQits(project), w.ID))(t)
	c := must(e.s.CancelForProjectAgent(e.ctx(), paSubject, inQits(project), w.ID))(t)
	eq(t, c.State, apigen.AgentWaitStateCancelled.String())
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 1)
	if e.wait(w.ID).AnnouncedAt == nil {
		t.Fatal("not marked")
	}
	eq(t, e.reporter.last(t, it.id.String()).Cause, CauseCancelled)
}

func TestAProjectAgentsCapIsPerItem(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	for range MaxOpen {
		must(e.paCreate(project, it, decl("x", runEnds(t, "7"), nil)))(t)
	}
	_, err := e.paCreate(project, it, decl("x", runEnds(t, "7"), nil))
	eq(t, status(err), 409)
	contains(t, err.Error(), "8 open waits on "+it.qid)
	must(e.paCreate(project, newItem("2"), decl("x", runEnds(t, "7"), nil)))(t)
}

func TestTheSweepPublishesAnUnannouncedProjectAgentCloseAgain(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	w := must(e.paCreate(project, it, decl("x", runEnds(t, "7"), nil)))(t)
	must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t)
	first := e.bus.of(NameProjectAgentWaitClosed, w.ID)[0]
	e.exec("update agent_wait set announced_at = null where id = $1", w.ID)
	e.s.Sweep(e.ctx())
	evs := e.bus.of(NameProjectAgentWaitClosed, w.ID)
	eq(t, len(evs), 2)
	eq(t, evs[1].ID, first.ID)
}
