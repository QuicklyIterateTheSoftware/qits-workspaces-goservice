package waits

import (
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// qits-4925: a stored wait names its repository by the id its event carried; the lookup's rows name it by
// name and project.

// memberWait is an open wait as the versions before qits-4928 store it for a join, declared long ago.
func memberWait(t *testing.T, e *env) store.AgentWait {
	t.Helper()
	d := must(MembershipDeclaration(gBranch, joinRepo, ""))(t)
	for i, g := range d.Selection.When {
		d.Selection.When[i] = slices.Insert(g, 2, pEx("repoId", memberRepoID))
	}
	return must(e.s.Create(e.ctx(), e.agent("w-member"), d))(t)
}

func delivered(project, repository, step string) Delivery {
	return Delivery{Repository: repository, ProjectSlug: project, Step: step, QualifiedID: repository + "-rr-1",
		ChangedAt: ptr(time.Now().Truncate(time.Second))}
}

func (e *env) called(name string) {
	e.repos.byID[memberRepoID] = lifecycle.RepositoryWithProject{ID: memberRepoID, Name: name, ProjectSlug: "qits"}
}

func TestALookupMatchesAWaitOnlyByItsOwnRepositorysRow(t *testing.T) {
	const live = "LIVE"
	for name, c := range map[string]struct {
		called string // now, at the git host; "" for a repository it does not know
		rows   []Delivery
		state  string
	}{
		"its row":                              {joinRepo, []Delivery{delivered("qits", joinRepo, live)}, apigen.AgentWaitStateMatched.String()},
		"beside another project's":             {joinRepo, []Delivery{delivered("other", joinRepo, "JOINED"), delivered("qits", joinRepo, live)}, apigen.AgentWaitStateMatched.String()},
		"another project's":                    {joinRepo, []Delivery{delivered("qits", joinRepo, "JOINED"), delivered("other", joinRepo, live)}, apigen.AgentWaitStateOpen.String()},
		"another project's failure":            {joinRepo, []Delivery{delivered("qits", joinRepo, "JOINED"), delivered("other", joinRepo, "FAILED")}, apigen.AgentWaitStateOpen.String()},
		"a row of no known project":            {joinRepo, []Delivery{delivered("", joinRepo, live)}, apigen.AgentWaitStateOpen.String()},
		"renamed, the name taken by another's": {"renamed", []Delivery{delivered("qits", "renamed", "JOINED"), delivered("qits", joinRepo, live)}, apigen.AgentWaitStateOpen.String()},
		"renamed, only the other's row":        {"renamed", []Delivery{delivered("qits", joinRepo, live)}, apigen.AgentWaitStateOpen.String()},
		"two rows of its name":                 {joinRepo, []Delivery{delivered("qits", joinRepo, live), delivered("qits", joinRepo, "JOINED")}, apigen.AgentWaitStateOpen.String()},
		"a repository that is gone":            {"", []Delivery{delivered("qits", joinRepo, live)}, apigen.AgentWaitStateOpen.String()},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if e.called(c.called); c.called == "" {
				delete(e.repos.byID, memberRepoID)
			}
			w := memberWait(t, e)
			e.ledger("JOINED", c.rows...)
			row := e.lookAgain(w)
			eq(t, row.State, c.state)
			if c.state != apigen.AgentWaitStateOpen.String() {
				return
			}
			// Its own event reaches it all the same, and nobody else's does.
			now := time.Now()
			event := func(id, repoID string) {
				must(e.s.OnEvent(e.ctx(), id, BranchDeliveryChanged, &now, `{"projectSlug":"qits","repoId":"`+repoID+
					`","repository":"`+joinRepo+`","branch":"`+gBranch+`","step":"LIVE"}`))(t)
			}
			event("theirs", "another")
			eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
			event("its", memberRepoID)
			eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
		})
	}
}

// A repository that had no name when its step was recorded is named by its id.
func TestALookupKnowsARepositoryNamedByItsID(t *testing.T) {
	e := newEnv(t)
	e.repos.down = true // nobody is asked
	sel := pSel(t, BranchDeliveryChanged, on("step=LIVE", "repoId="+memberRepoID))
	w := must(e.s.Create(e.ctx(), e.agent("w-id"), decl("x", sel, nil)))(t)
	e.ledger("LIVE", delivered("", memberRepoID, "LIVE"))
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateMatched.String())
}

// While the git host cannot say what the repository is called, the lookup counts as failed and is made
// again; the wait neither matches nor breaks.
func TestALookupWaitsForTheGitHost(t *testing.T) {
	e := newEnv(t)
	w := memberWait(t, e)
	e.ledger("LIVE", delivered("qits", joinRepo, "LIVE"))
	e.repos.down = true
	row := e.lookAgain(w)
	eq(t, row.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(row.SubjectError), "The repository "+memberRepoID+" could not be read from qits-githost.")
	e.repos.down = false
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, time.Now()), true)
	row = e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	eq(t, row.SubjectError == nil, true)
}

// A join's conflict found by the lookup is told of its own repository only.
func TestAJoinsConflictIsNotAnotherProjectsRepositorys(t *testing.T) {
	asEachJoiner(t, func(t *testing.T, j *joiner) {
		join, conflict := j.joinAndConflict()
		theirs := Delivery{Repository: joinRepo, ProjectSlug: "other", Step: conflict.step, QualifiedID: "o-rr-1", ChangedAt: &conflict.at}
		j.resolver.answer(joinBranch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{theirs}}})
		j.deliver(join)
		j.heardOnce("")
		eq(t, j.open(), 1)
		// Theirs breaks later than its own: the outcome is still its own's.
		theirs.Step, theirs.ChangedAt = "FAILED", ptr(conflict.at.Add(time.Second))
		j.resolver.answer(joinBranch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{theirs,
			{Repository: joinRepo, ProjectSlug: "qits", Step: conflict.step, QualifiedID: "x-rr-1", ChangedAt: &conflict.at}}}})
		eq(t, j.s.resolveSubject(j.ctx(), j.waits()[0].ID, time.Now()), true)
		j.heardOnce("CONFLICTED")
	})
}

// What is stored for a join, by its paths: with the project's slug; and as the versions before stored it.
// Every value is matched exactly, which those versions read the same way.
func TestTheStoredWaitOfAJoin(t *testing.T) {
	e := newEnv(t)
	readable := must(MembershipDeclaration(gBranch, joinRepo, "qits"))(t)
	for path, w := range map[string]store.AgentWait{
		"repoId":      memberWait(t, e),
		"projectSlug": must(e.s.Create(e.ctx(), e.agent("w-new"), readable))(t),
	} {
		sel, _ := storedSelection(w.Selection)
		eq(t, len(sel.When), 4)
		for _, g := range sel.When {
			for i, path := range []string{"branch", "repository", path, "step"} {
				eq(t, g[i].Path, path)
				eq(t, g[i].Op, selection.Exact)
			}
			eq(t, len(g), 4)
		}
	}
}
