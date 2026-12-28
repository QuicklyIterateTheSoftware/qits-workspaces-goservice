package waits

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// qits-4928: the wait of a join names its repository by name and project.

// joinOf is the open wait that the JOINED of joinRepo in the project "qits" declares for a new agent.
func joinOf(t *testing.T, e *env) store.AgentWait {
	t.Helper()
	agent := e.agent("w-join")
	e.from(t, "qits", memberRepoID, joinRepo, "JOINED", deref(e.row(agent).CommissionedTokenSubject))
	open := must(e.s.List(e.ctx(), agent, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)
	eq(t, len(open), 1)
	return open[0]
}

// from is a step of gBranch in a repository; a value that is "" is left out.
func (e *env) from(t *testing.T, project, repoID, repository, step, addedBy string) {
	t.Helper()
	payload := fmt.Sprintf(`{"repository":%q,"branch":%q,"step":%q,"qualifiedId":"x-rr-1"`, repository, gBranch, step)
	for field, v := range map[string]string{"projectSlug": project, "repoId": repoID, "addedBy": addedBy} {
		if v != "" {
			payload += fmt.Sprintf(`,%q:%q`, field, v)
		}
	}
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "e-"+project+repository+step, BranchDeliveryChanged, &now, payload+"}"))(t)
}

func (e *env) renamed(t *testing.T, project, repoID, from, to string, at time.Time) {
	t.Helper()
	must(e.s.OnEvent(e.ctx(), "r-"+from+to, RepositoryRenamed, &at, fmt.Sprintf(
		`{"projectId":%q,"repositoryId":%q,"oldName":%q,"newName":%q,"renamedAt":%q}`, project, repoID, from, to, javaInstant(at))))(t)
}

func TestAJoinsWaitIsFiredByItsOwnRepositoryOnly(t *testing.T) {
	e := newEnv(t)
	w := joinOf(t, e)
	e.from(t, "other", "another", joinRepo, "FAILED", "")
	e.from(t, "", "another", joinRepo, "FAILED", "") // no project known: nobody's
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(row.SubjectState), "", "nor is their state shown as its own")
	e.ledger("JOINED", delivered("other", joinRepo, "FAILED"), delivered("", joinRepo, "LIVE"))
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateOpen.String())

	e.from(t, "qits", "", joinRepo, "LIVE", "") // without its id, as later versions of qits-release say it
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	turn := e.pending(*w.AgentID)
	contains(t, turn, " in "+joinRepo+" is LIVE")
	if strings.Contains(turn, "repoId") {
		t.Fatalf("the turn names a technical id: %s", turn)
	}
}

func TestAJoinsWaitIsMetByItsOwnRow(t *testing.T) {
	e := newEnv(t)
	w := joinOf(t, e)
	e.repos.down = true // the git host is not asked
	e.ledger("LIVE", delivered("other", joinRepo, "JOINED"), delivered("qits", joinRepo, "LIVE"))
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateMatched.String())
}

// The same name in another project is another join, with a wait of its own.
func TestAWaitDoesNotStandForAnotherProjectsJoin(t *testing.T) {
	e := newEnv(t)
	w := joinOf(t, e)
	time.Sleep(2 * time.Millisecond)
	e.from(t, "other", "another", joinRepo, "JOINED", deref(w.WaiterSubject))
	eq(t, len(must(e.s.List(e.ctx(), *w.AgentID, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)), 2)
	e.from(t, "other", "another", joinRepo, "LIVE", "")
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	eq(t, len(must(e.s.List(e.ctx(), *w.AgentID, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)), 1)
}

func TestAJoinWithoutAProjectDeclaresNothing(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("w-none")
	subject := deref(e.row(agent).CommissionedTokenSubject)
	for i, repoID := range []string{"", memberRepoID} { // its id does not stand for the project
		e.from(t, "", repoID, joinRepo, "JOINED", subject)
		eq(t, len(must(e.s.List(e.ctx(), agent, nil, nil))(t)), 0)
		eq(t, len(e.logs.with("a branch's membership wait was not declared: its event names no project")), i+1)
	}
}

func TestAWaitFollowsItsRenamedRepository(t *testing.T) {
	for name, declare := range map[string]func(*testing.T, *env) store.AgentWait{"new": joinOf, "stored before": memberWait} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			w := declare(t, e)
			at := time.Now()
			e.renamed(t, "other", "another", joinRepo, "theirs", at) // another project's
			eq(t, deref(e.wait(w.ID).Selection), deref(w.Selection))
			e.renamed(t, "qits", memberRepoID, joinRepo, "renamed", at)
			e.renamed(t, "qits", memberRepoID, joinRepo, "renamed", at) // again
			e.from(t, "qits", "taker", joinRepo, "LIVE", "")            // the name's next repository
			eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
			e.called("renamed")
			e.ledger("JOINED", delivered("qits", "renamed", "JOINED"))
			row := e.lookAgain(w)
			eq(t, row.State, apigen.AgentWaitStateOpen.String())
			eq(t, deref(row.SubjectState), "JOINED")
			e.from(t, "qits", memberRepoID, "renamed", "LIVE", "")
			eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
		})
	}
}

// What its join accounts for is known under the new name too: an outcome found late is news.
func TestAConflictOfARenamedRepositoryIsToldToItsJoin(t *testing.T) {
	e := newEnv(t)
	w := joinOf(t, e)
	e.renamed(t, "qits", memberRepoID, joinRepo, "renamed", time.Now())
	conflict := delivered("qits", "renamed", "CONFLICTED")
	conflict.ChangedAt = ptr(time.Now())
	e.ledger("JOINED", conflict)
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateMatched.String())
}

func TestARenameLeavesAWaitDeclaredAfterItAndOneOnTheNameAlone(t *testing.T) {
	e := newEnv(t)
	alone := must(e.s.Create(e.ctx(), e.agent("w-alone"),
		must(BranchDeclaration(BranchPreset{Branch: gBranch, Repository: joinRepo}))(t)))(t)
	later := joinOf(t, e)
	e.renamed(t, "qits", memberRepoID, joinRepo, "renamed", later.CreatedAt.Add(-time.Second))
	eq(t, deref(e.wait(later.ID).Selection), deref(later.Selection))
	e.renamed(t, "qits", memberRepoID, joinRepo, "renamed", time.Now())
	eq(t, deref(e.wait(alone.ID).Selection), deref(alone.Selection))

	// The one on the name alone ends, and says why.
	e.exec("update agent_wait set created_at = $2 where id = $1", alone.ID, time.Now().Add(-UnfollowedAfter-time.Minute))
	e.ledger("LIVE", delivered("qits", "renamed", "LIVE"))
	row := e.lookAgain(alone)
	eq(t, row.State, apigen.AgentWaitStateBroken.String())
	contains(t, deref(row.BrokenReason), "has no delivery in "+joinRepo)
}

// A request named by its uuid is waited on by its qualified id; while that is not known, no wait is declared.
func TestAReleaseRequestIsWaitedOnByItsQualifiedID(t *testing.T) {
	e := newEnv(t)
	byUUID := createBody{ReleaseRequest: []byte(`"` + joinRequestID + `"`)}
	refused := func(want int, says string) {
		t.Helper()
		_, err := e.s.declaration(e.ctx(), byUUID)
		eq(t, status(err), want)
		contains(t, err.Error(), says)
	}
	const unread = "Release request " + joinRequestID + " cannot be read now, so nothing was done. Try again, or name it by its id,"
	refused(503, unread)
	e.resolver.fail(joinRequestID, "qits-release answered 503.")
	refused(503, unread)
	e.resolver.notFound(joinRequestID, "qits-release knows no such request.")
	refused(404, "Release request not found: "+joinRequestID)
	e.resolver.answer(joinRequestID, Resolved{State: "PENDING"})
	refused(503, unread)
	e.resolver.answer(joinRequestID, Resolved{SubjectQualifiedID: joinRequest, State: "PENDING"})
	eq(t, must(e.s.readableRequest(e.ctx(), " "+joinRequestID))(t), joinRequest)
	eq(t, must(e.s.readableRequest(e.ctx(), "x-rr-1"))(t), "x-rr-1")
	d := must(e.s.declaration(e.ctx(), byUUID))(t)
	eq(t, groupsOf(d.Selection)[0], "releaseRequestQualifiedId="+joinRequest+" state=FINALIZED")
}
