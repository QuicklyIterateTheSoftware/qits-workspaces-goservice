package waits

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Rows as this version writes them, and as they are once the next release dropped the UUIDs of projects.
var projectIDsOf = map[string]func(e *env){
	"with the UUIDs": func(*env) {},
	"without the UUIDs": func(e *env) {
		e.exec(`update agent_wait set desk_project_id = null, project_agent_project_id = null, work_id = null`)
	},
	"without the columns": func(e *env) {
		e.exec(`alter table agent_wait drop column desk_project_id, drop column project_agent_project_id`)
		e.exec(`alter table agent_worktree drop column project_id`)
	},
}

// A desk's wait is found by its project's slug, counts in its cap, ends in time and is announced.
func TestADesksWaitIsFoundByItsProjectsSlug(t *testing.T) {
	for name, change := range projectIDsOf {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			project, other := inQits(uuid.New()), of(uuid.New())
			w := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), "tok-desk"))(t)
			late := must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "2"), "tok-desk"))(t)
			change(e)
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
		})
	}
}

// A project agent's wait is its own, for its item, and its end reaches the item.
func TestAProjectAgentsWaitIsFoundByItsProjectsSlug(t *testing.T) {
	for name, change := range projectIDsOf {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			project, it := inQits(uuid.New()), newItem("2573")
			w := must(e.paCreate(project.id, it, decl("run 7", runEnds(t, "7"), nil)))(t)
			gone := must(e.paCreate(project.id, it, decl("run 8", runEnds(t, "8"), nil)))(t)
			change(e)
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
		})
	}
}

// A wait whose project's slug is still to be filled in is not lost: it fires, and its close is announced once
// the slug is there, or once nobody has one.
func TestAWaitWithoutASlugIsAnnouncedOnceItHasOne(t *testing.T) {
	for name, fill := range map[string]string{"filled": `project_slug = 'qits'`, "unknown": `project_unknown_at = now()`} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			w := must(e.s.CreateForDesk(e.ctx(), inQits(uuid.New()), decl("run 7", runEnds(t, "7"), nil), ""))(t)
			e.exec(`update agent_wait set project_slug = null`) // as the version before writes it
			eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, `{"stepRunId":"7","state":"SUCCEEDED"}`))(t), 1)
			e.s.Sweep(e.ctx())
			eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 0)
			e.exec(`update agent_wait set ` + fill)
			e.s.Sweep(e.ctx())
			eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 1)
		})
	}
}

// A new wait does without the UUID while nobody tells it, and is not declared for a project that is not there.
func TestAWaitIsDeclaredWithoutTheProjectsUUID(t *testing.T) {
	e := newEnv(t)
	id, down := uuid.New(), true
	e.s.ProjectID = func(_ context.Context, slug string) (string, bool, error) {
		if down {
			return "", false, errors.New("connection refused")
		}
		return id.String(), true, nil
	}
	w := must(e.s.CreateForDesk(e.ctx(), platformProject, deskRun(t, "1"), ""))(t)
	eq(t, e.projectIDs(w.ID), [2]string{})
	down = false
	w = must(e.s.CreateForDesk(e.ctx(), platformProject, deskRun(t, "2"), ""))(t)
	eq(t, e.projectIDs(w.ID), [2]string{id.String(), ""})
	_, err := e.s.CreateForDesk(e.ctx(), project{id: id}, deskRun(t, "3"), "")
	eq(t, status(err), 404)
	it := newItem("1")
	_, err = e.s.CreateForProjectAgent(e.ctx(), paSubject, project{id: id}, &it.id, it.qid, deskRun(t, "3"))
	eq(t, status(err), 404)
}
