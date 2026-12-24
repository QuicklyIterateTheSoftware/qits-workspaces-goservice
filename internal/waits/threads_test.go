package waits

// qits-3639: a review thread's starter holds a wait on the thread's end,
// declared from its first comment.

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const threadRR = "qits-ci-service-rr-12"

// threadComment is a ReleaseRequestThreadCommented of the thread, now.
func (e *env) threadComment(t *testing.T, thread, startedBy string, first bool, extra string) {
	t.Helper()
	payload := fmt.Sprintf(`{"projectId":"qits","requestId":"r-1","releaseRequestQualifiedId":%q,"threadId":%q,`+
		`"commentId":%q,"revision":1,"first":%t,"edited":false,"author":%q,"startedBy":%q%s}`,
		threadRR, thread, uuid.NewString(), first, startedBy, startedBy, extra)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), uuid.NewString(), ReleaseRequestThreadCommented, &now, payload))(t)
}

// threadResolved is a ReleaseRequestThreadResolved of the thread, now.
func (e *env) threadResolved(t *testing.T, thread string, resolved, ended bool) int {
	t.Helper()
	payload := fmt.Sprintf(`{"projectId":"qits","requestId":"r-1","releaseRequestQualifiedId":%q,"threadId":%q,`+
		`"startedBy":"x","resolved":%t,"requestEnded":%t,"by":"tok-workspace-agent-x"}`, threadRR, thread, resolved, ended)
	now := time.Now()
	return must(e.s.OnEvent(e.ctx(), uuid.NewString(), ReleaseRequestThreadResolved, &now, payload))(t)
}

func TestAThreadsFirstCommentDeclaresItsStartersLifetimeWait(t *testing.T) {
	e := newEnv(t)
	if !e.s.Selects(e.ctx(), ReleaseRequestThreadCommented) {
		t.Fatal("taken with no wait open: a first comment declares one")
	}
	agent := e.agent("qits-9")
	subject := deref(e.row(agent).CommissionedTokenSubject)
	thread := uuid.NewString()
	e.threadComment(t, thread, subject, true, "")

	open := must(e.s.List(e.ctx(), agent, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)
	eq(t, len(open), 1)
	w := open[0]
	eq(t, w.Label, "review thread "+thread+" on "+threadRR)
	eq(t, deref(w.EventName), ReleaseRequestThreadResolved)
	eq(t, *w.Selection, ThreadDeclaration(thread, threadRR).Selection.JSON())
	if w.ExpiresAt != nil || w.ExpiryIsCeiling {
		t.Fatalf("a lifetime wait has no expiry: %v %v", w.ExpiresAt, w.ExpiryIsCeiling)
	}
	if !e.s.Selects(e.ctx(), ReleaseRequestThreadResolved) {
		t.Fatal("the open wait names the resolve event")
	}

	// Never timed out: a sweep far past any ceiling leaves it OPEN.
	e.exec("update agent_wait set created_at = $2 where id = $1", w.ID, time.Now().Add(-30*24*time.Hour))
	e.s.Sweep(e.ctx())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String(), "a lifetime wait never times out")

	// A reply and a second first comment declare nothing more.
	e.threadComment(t, thread, subject, false, "")
	e.threadComment(t, thread, subject, true, "")
	eq(t, len(must(e.s.List(e.ctx(), agent, nil, nil))(t)), 1, "one wait per thread")

	// Another thread's end, and an unresolve, leave it open.
	e.threadResolved(t, uuid.NewString(), true, false)
	e.threadResolved(t, thread, false, false)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())

	// The starter resolving it itself still closes it: no own-comment filter.
	eq(t, e.threadResolved(t, thread, true, false), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(agent), "review thread "+thread)
}

func TestAThreadWaitClosesWhenItsRequestEnds(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-10")
	thread := uuid.NewString()
	e.threadComment(t, thread, deref(e.row(agent).CommissionedTokenSubject), true, "")
	w := must(e.s.List(e.ctx(), agent, nil, nil))(t)[0]
	eq(t, e.threadResolved(t, thread, false, true), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
}

func TestAThreadWaitEndsWithItsAgent(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-11")
	thread := uuid.NewString()
	e.threadComment(t, thread, deref(e.row(agent).CommissionedTokenSubject), true, "")
	w := must(e.s.List(e.ctx(), agent, nil, nil))(t)[0]
	e.setAgent(agent, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
	e.s.Sweep(e.ctx())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateCancelled.String())
}

func TestAThreadWaitIsSkippedAtTheCap(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-12")
	for i := range MaxOpen {
		must(e.s.Create(e.ctx(), agent, decl(fmt.Sprint("w", i), entityVerified(t, fmt.Sprint("e-", i)), nil)))(t)
	}
	e.threadComment(t, uuid.NewString(), deref(e.row(agent).CommissionedTokenSubject), true, "")
	eq(t, len(must(e.s.List(e.ctx(), agent, nil, nil))(t)), MaxOpen, "no ninth wait, and no failure")
	eq(t, len(e.logs.with("a review thread's wait was refused")), 1)
}

func TestAProjectAgentsThreadWaitIsHeldForTheItemOfItsAnchorBranch(t *testing.T) {
	e, project, it := memberEnv(t)
	thread := uuid.NewString()
	// No branch of its own names its item: nothing is declared.
	e.threadComment(t, thread, paSubject, true, `,"anchorBranches":[{"branch":"ticket/qits-2573","addedBy":"alice","workQualifiedId":"qits-2573"}]`)
	eq(t, len(e.projectAgentWaits(t, project, it, nil)), 0)

	e.threadComment(t, thread, paSubject, true, fmt.Sprintf(
		`,"anchorBranches":[{"branch":"ticket/qits-2573","addedBy":%q,"workQualifiedId":%q}]`, paSubject, it.qid))
	open := e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))
	eq(t, len(open), 1)
	if open[0].ExpiresAt != nil {
		t.Fatal("a lifetime wait has no expiry")
	}
	e.threadResolved(t, thread, true, false)
	eq(t, e.wait(open[0].ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, open[0].ID)), 1)
}

func TestADroppedItemCancelsItsProjectAgentsThreadWait(t *testing.T) {
	e, project, it := memberEnv(t)
	e.threadComment(t, uuid.NewString(), paSubject, true, fmt.Sprintf(
		`,"anchorBranches":[{"branch":"ticket/qits-2573","addedBy":%q,"workQualifiedId":%q}]`, paSubject, it.qid))
	w := e.projectAgentWaits(t, project, it, nil)[0]
	payload := fmt.Sprintf(`{"entities":[{"entityId":%q,"status":"DROPPED"}]}`, it.id)
	must(e.s.OnEvent(e.ctx(), "t-1", EntityTransitioned, nil, payload))(t)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateCancelled.String())
}

func TestNobodyElseHoldsAThreadWait(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-13")
	e.threadComment(t, uuid.NewString(), "alice", true, "")
	e.threadComment(t, uuid.NewString(), "", true, "")
	eq(t, len(must(e.s.List(e.ctx(), agent, nil, nil))(t)), 0)
}

func TestALifetimeDeclarationTakesASelectionAndNoTimeout(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-14")
	_, err := e.s.Create(e.ctx(), agent, Declaration{Lifetime: true})
	eq(t, status(err), 400)
	d := ThreadDeclaration("t", threadRR)
	d.Timeout = hours(1)
	_, err = e.s.Create(e.ctx(), agent, d)
	eq(t, status(err), 400)
}
