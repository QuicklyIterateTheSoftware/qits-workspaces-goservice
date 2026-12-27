package waits

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// A desk's wait is found by its project's slug, counts in its cap, ends in time and is announced.
func TestADesksWaitIsFoundByItsProjectsSlug(t *testing.T) {
	e := newEnv(t)
	project, other := inQits(uuid.New()), of(uuid.New())
	w := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), "tok-desk"))(t)
	late := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "2"), "tok-desk"))(t)
	must(e.paCreate(project.id, newItem("1"), decl("no desk's", runEnds(t, "9"), nil)))(t)
	eq(t, len(must(e.s.ListForDesk(e.ctx(), project, nil))(t)), 2)
	eq(t, len(must(e.s.ListForDesk(e.ctx(), other, nil))(t)), 0)
	_, err := e.s.GetForDesk(e.ctx(), other, w.ID)
	eq(t, status(err), 404)
	for range MaxOpen - 2 {
		must(e.s.CreateForDesk(e.ctx(), platformProject, deskRun(t, "3"), ""))(t)
	}
	_, err = e.s.CreateForDesk(e.ctx(), project, deskRun(t, "4"), "")
	eq(t, status(err), 409)
	eq(t, must(e.s.CancelForDesk(e.ctx(), project, w.ID))(t).State, apigen.AgentWaitStateCancelled.String())
	e.expire(late.ID, 30*time.Minute)
	e.s.Sweep(e.ctx())
	eq(t, e.wait(late.ID).State, apigen.AgentWaitStateTimedOut.String())
	eq(t, len(e.bus.of(NameDeskWaitClosed, late.ID)), 1)
}

// A project agent's wait is its own, for its item, and its end reaches the item.
func TestAProjectAgentsWaitIsFoundByItsProjectsSlug(t *testing.T) {
	e := newEnv(t)
	project, it := inQits(uuid.New()), newItem("2573")
	w := must(e.paCreate(project.id, it, decl("run 7", runEnds(t, "7"), nil)))(t)
	gone := must(e.paCreate(project.id, it, decl("run 8", runEnds(t, "8"), nil)))(t)
	must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), ""))(t)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, nil, nil))(t)), 2)
	for _, ref := range []workids.Ref{{QualifiedID: it.qid}, {QualifiedID: it.qid, WorkID: it.id.String()}} {
		eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, &ref, nil))(t)), 2)
	}
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, &workids.Ref{QualifiedID: "ledger-9"}, nil))(t)), 0)
	eq(t, must(e.s.CancelForProjectAgent(e.ctx(), paSubject, project, gone.ID))(t).State, apigen.AgentWaitStateCancelled.String())
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 1)
	eq(t, e.reporter.last(t, e.wait(w.ID).Item()).Cause, CauseMatched)
}

// A wait is not declared for a project that is not there.
func TestNoWaitIsDeclaredForAnUnknownProject(t *testing.T) {
	e, unknown, it := newEnv(t), project{id: uuid.New()}, newItem("1")
	_, err := e.s.CreateForDesk(e.ctx(), unknown, deskRun(t, "3"), "")
	eq(t, status(err), 404)
	_, err = e.s.CreateForProjectAgent(e.ctx(), paSubject, unknown, &it.id, it.qid, deskRun(t, "3"))
	eq(t, status(err), 404)
}
