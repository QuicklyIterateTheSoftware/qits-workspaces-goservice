package waits

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// forgetUUIDs leaves the pair of the project's UUID and slug in one row: the tokens name the project by its
// UUID, and the service learns the slug from its own rows (FindProjectSlug).
const forgetUUIDs = `update agent_wait set desk_project_id = null, project_agent_project_id = null, work_id = null, project_slug = 'qits' where id <> $1`

// A desk's wait that names its project by the slug alone is that desk's, counts in its cap, ends in time
// and is announced (qits-4935).
func TestADesksWaitWithoutItsUUIDIsTheDesks(t *testing.T) {
	e := newEnv(t)
	project, other := uuid.New(), uuid.New()
	e.s.Twins = slugOf{project.String(): "qits", other.String(): "other"}
	w := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), "tok-desk"))(t)
	late := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "2"), "tok-desk"))(t)
	pair := must(e.paCreate(project, newItem("1"), decl("x", runEnds(t, "9"), nil)))(t)
	e.exec(forgetUUIDs, pair.ID)
	eq(t, len(must(e.s.ListForDesk(e.ctx(), project, nil))(t)), 2)
	eq(t, len(must(e.s.ListForDesk(e.ctx(), other, nil))(t)), 0)
	_, err := e.s.GetForDesk(e.ctx(), other, w.ID)
	eq(t, status(err), 404)
	for range MaxOpen - 2 {
		must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "3"), ""))(t)
	}
	_, err = e.s.CreateForDesk(e.ctx(), project, deskRun(t, "4"), "")
	eq(t, status(err), 409)
	eq(t, must(e.s.CancelForDesk(e.ctx(), project, w.ID))(t).State, apigen.AgentWaitStateCancelled.String())
	e.expire(late.ID, 30*time.Minute)
	e.s.Sweep(e.ctx())
	eq(t, e.wait(late.ID).State, apigen.AgentWaitStateTimedOut.String())
	eq(t, len(e.bus.of(NameDeskWaitClosed, late.ID)), 1)
}

// A project agent's wait without the UUIDs is its own, for its item, and its end reaches the item.
func TestAProjectAgentsWaitWithoutUUIDsIsItsOwn(t *testing.T) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	e.s.Twins = slugOf{project.String(): "qits"}
	w := must(e.paCreate(project, it, decl("run 7", runEnds(t, "7"), nil)))(t)
	gone := must(e.paCreate(project, it, decl("run 8", runEnds(t, "8"), nil)))(t)
	pair := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), ""))(t)
	e.exec(forgetUUIDs, pair.ID)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, nil, nil))(t)), 2)
	eq(t, len(must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, &workids.Ref{WorkID: it.id.String(), QualifiedID: it.qid}, nil))(t)), 2)
	eq(t, must(e.s.CancelForProjectAgent(e.ctx(), paSubject, project, gone.ID))(t).State, apigen.AgentWaitStateCancelled.String())
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	evs := e.bus.of(NameProjectAgentWaitClosed, w.ID)
	eq(t, len(evs), 1)
	eq(t, e.reporter.last(t, it.qid).Cause, CauseMatched)
}
