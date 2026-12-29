package waits

// Java AgentWaitsTest, case by case, on the embedded Postgres. The cases that
// need the agent machinery of qits-3344 (onActivity, the agent view's waitingOn, resolveReleasedBranch) are not here.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func entityVerified(t *testing.T, entity string) *selection.Selection {
	return sel(t, "EntityTransitioned", group(exact("entities[].entityId", entity), exact("entities[].status", "VERIFIED")))
}

func transitioned(entity, status string) string {
	return `{"entities":[{"entityId":"` + entity + `","status":"` + status + `"}]}`
}

func requestEnds(t *testing.T, qid string) *selection.Selection {
	return sel(t, "ReleaseRequestStateChanged",
		group(exact("releaseRequestQualifiedId", qid), exact("state", "FINALIZED")),
		group(exact("releaseRequestQualifiedId", qid), exact("state", "REJECTED")))
}

func runEnds(t *testing.T, run string) *selection.Selection {
	return sel(t, "ReleaseRequestStepChanged",
		group(exact("stepRunId", run), exact("state", "SUCCEEDED")),
		group(exact("stepRunId", run), exact("state", "FAILED")))
}

func TestAMatchingEventClosesTheWaitAndWakesTheAgentWithATurn(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-match")
	w := must(e.s.Create(e.ctx(), id, decl("ticket e-1 verified", entityVerified(t, "e-1"), nil)))(t)

	eq(t, must(e.s.OnEvent(e.ctx(), "ev-0", "EntityTransitioned", nil, transitioned("e-2", "VERIFIED")))(t), 0, "another entity")
	eq(t, must(e.s.OnEvent(e.ctx(), "ev-1", "EntityTransitioned", nil, transitioned("e-1", "DONE")))(t), 0, "another status")
	at := at("2036-10-10T10:00:00Z")
	eq(t, must(e.s.OnEvent(e.ctx(), "ev-2", "EntityTransitioned", &at, transitioned("e-1", "VERIFIED")))(t), 1, "the match")

	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(row.MatchedEventID), "ev-2")
	if row.ClosedAt == nil {
		t.Fatal("no closedAt")
	}
	turn := e.pending(id)
	eq(t, turn, `Wait closed: e-1 is VERIFIED. Your label: "ticket e-1 verified"`)

	eq(t, must(e.s.OnEvent(e.ctx(), "ev-2", "EntityTransitioned", &at, transitioned("e-1", "VERIFIED")))(t), 0, "a redelivery")
	eq(t, e.pending(id), turn, "one turn")
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Waiting, false)
	eq(t, last.Cause, CauseMatched)
	eq(t, e.agents.kicked(), 1)
}

func TestTheSweepTimesWaitsOutAndCancelsThoseOfAgentsNoLongerActive(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-sweep")
	w := must(e.s.Create(e.ctx(), id, decl("", entityVerified(t, "e-1"), hours(2))))(t)
	if !strings.HasPrefix(w.Label, "EntityTransitioned when") {
		t.Fatalf("label %q", w.Label)
	}
	e.expire(w.ID, 2*time.Hour)
	e.s.Sweep(e.ctx())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateTimedOut.String())
	contains(t, e.pending(id), "timed out after 2h")

	gone := e.agent("w-gone")
	g := must(e.s.Create(e.ctx(), gone, decl("x", entityVerified(t, "e-1"), nil)))(t)
	e.setAgent(gone, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
	e.s.Sweep(e.ctx())
	eq(t, e.wait(g.ID).State, apigen.AgentWaitStateCancelled.String())
	if e.row(gone).PendingText != nil {
		t.Fatalf("a cancel wakes nobody: %q", e.pending(gone))
	}
}

func TestAWaitOpeningOrClosingHintsItsAgentsSlotOnce(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-hint")
	slot := e.slot(id)
	n := func() int { return len(e.hints.all()) }

	a := must(e.s.Create(e.ctx(), id, decl("a", entityVerified(t, "e-1"), nil)))(t)
	eq(t, n(), 1, "on create")
	eq(t, e.hints.all()[0], hint{testRepo, slot})
	must(e.s.Cancel(e.ctx(), id, a.ID))(t)
	eq(t, n(), 2, "on cancel")
	must(e.s.Cancel(e.ctx(), id, a.ID))(t)
	eq(t, n(), 2, "a repeated cancel")

	b := must(e.s.Create(e.ctx(), id, decl("b", entityVerified(t, "e-1"), hours(1))))(t)
	e.expire(b.ID, time.Hour)
	e.s.Sweep(e.ctx())
	eq(t, n(), 4, "on create and timeout")

	must(e.s.Create(e.ctx(), id, decl("c", entityVerified(t, "e-1"), nil)))(t)
	must(e.s.Create(e.ctx(), id, decl("d", entityVerified(t, "e-1"), nil)))(t)
	before := n()
	must(e.s.OnEvent(e.ctx(), "ev", "EntityTransitioned", nil, transitioned("e-1", "VERIFIED")))(t)
	eq(t, n(), before+1, "two waits closed by one event: one hint per slot")

	none := e.agent("w-noslot")
	before = n()
	c := must(e.s.Create(e.ctx(), none, decl("x", entityVerified(t, "e-1"), nil)))(t)
	must(e.s.Cancel(e.ctx(), none, c.ID))(t)
	eq(t, n(), before, "an agent with no slot is in no listing")
}

func TestAWakeKeepsWaitingSinceAndResetsTheNudges(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-nudge")
	since := time.Now().Add(-time.Hour).Truncate(time.Microsecond)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince = &since; a.NudgeCount = 3 })
	must(e.s.Create(e.ctx(), id, decl("x", entityVerified(t, "e-1"), nil)))(t)
	e.setAgent(id, func(a *store.AgentWorktree) { a.NudgeCount = 2 })
	must(e.s.OnEvent(e.ctx(), "ev", "EntityTransitioned", nil, transitioned("e-1", "VERIFIED")))(t)
	a := e.row(id)
	eq(t, a.WaitingSince.Equal(since), true, "waitingSince stays")
	eq(t, a.NudgeCount, int32(0))
}

func TestAnAgentHoldsAtMostEightOpenWaitsAndACancelIsIdempotent(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-cap")
	var first store.AgentWait
	for i := range MaxOpen {
		w := must(e.s.Create(e.ctx(), id, decl("w", entityVerified(t, "e-1"), nil)))(t)
		if i == 0 {
			first = w
		}
	}
	_, err := e.s.Create(e.ctx(), id, decl("w", entityVerified(t, "e-1"), nil))
	eq(t, status(err), 409)
	contains(t, err.Error(), "8 open waits")

	c1 := must(e.s.Cancel(e.ctx(), id, first.ID))(t)
	c2 := must(e.s.Cancel(e.ctx(), id, first.ID))(t)
	eq(t, c1.State, apigen.AgentWaitStateCancelled.String())
	eq(t, c2.ClosedAt.Equal(*c1.ClosedAt), true, "the second cancel changes nothing")
	eq(t, len(e.bus.of(NameAgentWaitClosed, first.ID)), 1, "one close announced")

	must(e.s.Create(e.ctx(), id, decl("w", entityVerified(t, "e-1"), nil)))(t)
	eq(t, len(must(e.s.List(e.ctx(), id, nil, nil))(t)), 9)
	eq(t, len(must(e.s.List(e.ctx(), id, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)), 8)
}

func TestOnlyTheAgentsOwnCredentialActsOnItsWaits(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-own")
	if err := e.s.RequireOwnAgent(e.ctx(), id, "tok-workspace-agent-"+id.String()); err != nil {
		t.Fatal(err)
	}
	eq(t, status(e.s.RequireOwnAgent(e.ctx(), id, "tok-workspace-agent-"+uuid.NewString())), 403)
	eq(t, status(e.s.RequireOwnAgent(e.ctx(), id, "")), 403)
	eq(t, status(e.s.RequireOwnAgent(e.ctx(), uuid.New(), "x")), 404)
}

func TestAMatchRelaysTheAgentNotWaitingWithTheWaitsStillOpen(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-relay")
	must(e.s.Create(e.ctx(), id, decl("ci run 7", sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", "7"))), nil)))(t)
	must(e.s.Create(e.ctx(), id, decl("ticket", entityVerified(t, "e-1"), nil)))(t)
	must(e.s.OnEvent(e.ctx(), "ev", "EntityTransitioned", nil, transitioned("e-1", "VERIFIED")))(t)
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Waiting, false)
	eq(t, last.Cause, CauseMatched)
	eq(t, deref(last.WaitingOn), "ci run 7")
}

func TestADeclarationWhileBusyRelaysNotWaitingWithTheLabel(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-busy")
	must(e.s.Create(e.ctx(), id, decl("ci run 7", sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", "7"))), nil)))(t)
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Waiting, false, "waitingSince is null")
	eq(t, last.Cause, CauseWait)
	eq(t, deref(last.WaitingOn), "ci run 7")
}

func TestCancellingTheLastWaitRelaysCancelledWithNothingWaitedOn(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-cancel")
	w := must(e.s.Create(e.ctx(), id, decl("ci run 7", sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", "7"))), nil)))(t)
	must(e.s.Cancel(e.ctx(), id, w.ID))(t)
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Cause, CauseCancelled)
	if last.WaitingOn != nil {
		t.Fatalf("waitingOn %q", *last.WaitingOn)
	}
}

// A waiting agent that has not heard a message still waits on that when its last wait goes (qits-4749).
func TestAMessageNotHeardStaysInWhatAnAgentWaitsOn(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-unheard")
	if _, err := e.s.DB.Exec(e.ctx(), "update agent_worktree set waiting_since = now() where id = $1", id); err != nil {
		t.Fatal(err)
	}
	e.agents.unheard = "the platform's message"
	w := must(e.s.Create(e.ctx(), id, decl("ci run 7", sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", "7"))), nil)))(t)
	if on := e.reporter.last(t, *e.row(id).WorkID).WaitingOn; on == nil || !strings.HasSuffix(*on, "; the platform's message") {
		t.Fatalf("waitingOn %v", on)
	}
	must(e.s.Cancel(e.ctx(), id, w.ID))(t)
	last := e.reporter.last(t, *e.row(id).WorkID)
	if last.WaitingOn == nil || *last.WaitingOn != "the platform's message" {
		t.Fatalf("waitingOn %v", last.WaitingOn)
	}
	eq(t, last.Cause, CauseWait)
}

func payloadOf[T any](t *testing.T, p any) T {
	t.Helper()
	v, ok := p.(T)
	if !ok {
		t.Fatalf("payload %T", p)
	}
	return v
}

func TestTheSubjectIsRecordedAndMovedByItsEvents(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-subject")
	qid := "qits-ci-service-rr-41"
	w := must(e.s.Create(e.ctx(), id, decl("rr", requestEnds(t, qid), nil)))(t)
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindReleaseRequest.String())
	eq(t, deref(w.SubjectRef), qid)
	eq(t, deref(w.TargetStates), `["FINALIZED","REJECTED"]`)
	opened := e.bus.of(NameAgentWaitOpened, w.ID)
	eq(t, len(opened), 1)
	o := payloadOf[agentWaitOpened](t, opened[0].Payload)
	eq(t, o.SubjectRef, qid)
	eq(t, o.AgentID, id.String())

	ev := func(eid, state, request string) int {
		return must(e.s.OnEvent(e.ctx(), eid, "ReleaseRequestStateChanged", nil,
			`{"releaseRequestQualifiedId":"`+request+`","state":"`+state+`"}`))(t)
	}
	eq(t, ev("e-1", "RELEASED", qid), 0)
	row := e.wait(w.ID)
	eq(t, deref(row.SubjectState), "RELEASED")
	if row.SubjectStateAt == nil {
		t.Fatal("no stateAt")
	}
	eq(t, len(e.bus.of(NameAgentWaitChanged, w.ID)), 1)
	eq(t, ev("e-2", "RELEASED", qid), 0)
	eq(t, len(e.bus.of(NameAgentWaitChanged, w.ID)), 1, "the same state again")
	eq(t, ev("e-3", "PENDING", "qits-ci-service-rr-42"), 0)
	eq(t, deref(e.wait(w.ID).SubjectState), "RELEASED", "another request")

	eq(t, ev("e-4", "FINALIZED", qid), 1)
	closes := e.bus.of(NameAgentWaitClosed, w.ID)
	eq(t, len(closes), 1)
	c := payloadOf[agentWaitClosed](t, closes[0].Payload)
	eq(t, c.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(c.MatchedEventID), "e-4")
}

func branchLive(t *testing.T, branch, repo string) *selection.Selection {
	var groups [][]selection.Condition
	for _, step := range []string{"LIVE", "FAILED", "CONFLICTED", "WITHDRAWN"} {
		g := group(exact("branch", branch))
		if repo != "" {
			g = append(g, exact("repository", repo), exact("step", step))
		} else if step == "LIVE" {
			g = append(g, exact("everywhere", "LIVE"))
		} else {
			g = append(g, exact("step", step))
		}
		groups = append(groups, g)
	}
	return sel(t, "BranchDeliveryChanged", groups...)
}

func branchEvent(branch, repo, step, everywhere string) string {
	ev := "null"
	if everywhere != "" {
		ev = `"` + everywhere + `"`
	}
	return `{"branch":"` + branch + `","repository":"` + repo + `","step":"` + step + `","everywhere":` + ev + `}`
}

func TestBranchWaitsRecordTheirOwnScopesStep(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-branch")
	b := "ticket/qits-9"
	whole := must(e.s.Create(e.ctx(), id, decl("whole", branchLive(t, b, ""), nil)))(t)
	scoped := must(e.s.Create(e.ctx(), id, decl("scoped", branchLive(t, b, "repo-a"), nil)))(t)
	eq(t, deref(whole.SubjectKind), apigen.WaitSubjectKindBranch.String())
	on := func(eid, repo, step, everywhere string) int {
		return must(e.s.OnEvent(e.ctx(), eid, "BranchDeliveryChanged", nil, branchEvent(b, repo, step, everywhere)))(t)
	}
	state := func(w store.AgentWait) string { return deref(e.wait(w.ID).SubjectState) }

	eq(t, on("b-1", "repo-b", "LIVE", "PUSHED"), 0)
	eq(t, state(whole), "PUSHED")
	eq(t, state(scoped), "", "repo-b is not its scope")
	eq(t, on("b-2", "repo-a", "JOINED", "PUSHED"), 0)
	eq(t, state(scoped), "JOINED")
	eq(t, on("b-3", "repo-b", "JOINED", ""), 0)
	eq(t, state(whole), "PUSHED", "no everywhere: the whole branch keeps its state")
	eq(t, on("b-4", "repo-a", "LIVE", "LIVE"), 2)
	eq(t, e.wait(whole.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, state(whole), "LIVE")
	eq(t, state(scoped), "LIVE")
}

func TestACancelIsAnnouncedAndAnUnknownSubjectIsOther(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-other")
	w := must(e.s.Create(e.ctx(), id, decl("x", entityVerified(t, "e-1"), nil)))(t)
	must(e.s.Cancel(e.ctx(), id, w.ID))(t)
	closes := e.bus.of(NameAgentWaitClosed, w.ID)
	eq(t, len(closes), 1)
	eq(t, payloadOf[agentWaitClosed](t, closes[0].Payload).State, apigen.AgentWaitStateCancelled.String())

	o := must(e.s.Create(e.ctx(), id, decl("rel", sel(t, "SCMRelease", group(exact("repositoryName", "x"))), nil)))(t)
	eq(t, deref(o.SubjectKind), apigen.WaitSubjectKindOther.String())
	if o.SubjectRef != nil {
		t.Fatalf("subjectRef %q", *o.SubjectRef)
	}
}

func TestADeclaredWaitLooksItsSubjectUpOnceAndAgainAfterTheRecheck(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lookup")
	run := uuid.NewString()
	started, expected := at("2026-10-29T08:00:00Z"), at("2026-10-29T08:30:00Z")
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING", StateAt: &started, ExpectedBy: &expected})
	w := must(e.s.Create(e.ctx(), id, decl("run", runEnds(t, run), nil)))(t)
	eq(t, deref(w.SubjectID), run)
	eq(t, deref(w.SubjectState), "RUNNING")
	eq(t, w.SubjectStateAt.Equal(started), true)
	eq(t, w.SubjectExpectedBy.Equal(expected), true)
	changed := e.bus.of(NameAgentWaitChanged, w.ID)
	eq(t, len(changed), 1)
	eq(t, deref(payloadOf[agentWaitChanged](t, changed[0].Payload).SubjectStateAt), "2026-10-29T08:00:00Z")

	eq(t, len(e.resolver.lookupsOf(run)), 1)
	e.s.ResolveUnresolved(e.ctx())
	eq(t, len(e.resolver.lookupsOf(run)), 1, "within the recheck")
	e.exec("update agent_wait set subject_resolved_at = $2 where id = $1", w.ID, time.Now().Add(-24*time.Hour))
	e.s.ResolveUnresolved(e.ctx())
	eq(t, len(e.resolver.lookupsOf(run)), 2, "after the recheck")
}

func TestAFailedLookupIsRecordedAndRetried(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-fail")
	run := uuid.NewString()
	e.resolver.fail(run, "qits-ci did not answer.")
	w := must(e.s.Create(e.ctx(), id, decl("run", runEnds(t, run), nil)))(t)
	eq(t, deref(w.SubjectError), "qits-ci did not answer.")
	if w.SubjectResolvedAt != nil {
		t.Fatal("a failed lookup resolved nothing")
	}
	eq(t, len(e.bus.of(NameAgentWaitChanged, w.ID)), 0)

	e.resolver.answer(run, Resolved{SubjectID: run, State: "QUEUED"})
	e.s.ResolveUnresolved(e.ctx())
	row := e.wait(w.ID)
	eq(t, deref(row.SubjectState), "QUEUED")
	if row.SubjectError != nil {
		t.Fatalf("error kept: %q", *row.SubjectError)
	}
	eq(t, len(e.bus.of(NameAgentWaitChanged, w.ID)), 1)
}

func TestALookupOlderThanTheEventsStateDoesNotOverwriteIt(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-older")
	qid := "qits-x-rr-1"
	w := must(e.s.Create(e.ctx(), id, decl("rr", requestEnds(t, qid), nil)))(t)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "e-1", "ReleaseRequestStateChanged", &now,
		`{"releaseRequestQualifiedId":"`+qid+`","state":"RELEASED"}`))(t)
	older := now.Add(-time.Hour)
	expected := now.Add(time.Hour)
	e.resolver.answer(qid, Resolved{SubjectID: "uuid-1", SubjectQualifiedID: qid, State: "PENDING", StateAt: &older,
		ExpectedBy: &expected})
	e.exec("update agent_wait set subject_resolved_at = null where id = $1", w.ID)
	e.s.ResolveUnresolved(e.ctx())
	row := e.wait(w.ID)
	eq(t, deref(row.SubjectState), "RELEASED")
	eq(t, deref(row.SubjectID), "uuid-1")
	if row.SubjectExpectedBy == nil {
		t.Fatal("expectedBy not written")
	}
}

func TestAnOtherWaitIsNeverLookedUp(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-never")
	must(e.s.Create(e.ctx(), id, decl("rel", sel(t, "SCMRelease"), nil)))(t)
	e.s.ResolveUnresolved(e.ctx())
	eq(t, e.resolver.askedOfKind(apigen.WaitSubjectKindOther.String()), 0)
}

func comment(entity, changedBy, author string) string {
	return `{"entityId":"` + entity + `","changedBy":"` + changedBy + `","author":"` + author + `"}`
}

func TestTheWaitersOwnCommentNeverMatches(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-comment")
	s := sel(t, EntityCommented, group(exact("entityId", "e-1")))
	must(e.s.Create(e.ctx(), id, decl("c", s, nil)))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "c-1", EntityCommented, nil, comment("e-1", "tok-workspace-agent-"+id.String(), "x")))(t), 0)
	eq(t, must(e.s.OnEvent(e.ctx(), "c-2", EntityCommented, nil, comment("e-1", "someone", id.String())))(t), 0)
	eq(t, must(e.s.OnEvent(e.ctx(), "c-3", EntityCommented, nil, comment("e-1", "someone", "a person")))(t), 1)
}

func TestAStateEventTheAgentCausedStillMatches(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-caused")
	must(e.s.Create(e.ctx(), id, decl("v", entityVerified(t, "e-1"), nil)))(t)
	p := `{"changedBy":"tok-workspace-agent-` + id.String() + `","entities":[{"entityId":"e-1","status":"VERIFIED"}]}`
	eq(t, must(e.s.OnEvent(e.ctx(), "t-1", "EntityTransitioned", nil, p))(t), 1)
}

func TestATimerIsClosedOnlyByItsExpiry(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-timer")
	w := must(e.s.Create(e.ctx(), id, decl("look at the deploy", nil, minutes(60))))(t)
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindTimer.String())
	if w.Selection != nil || w.EventName != nil {
		t.Fatal("a timer has no selection and no event")
	}
	eq(t, deref(w.TargetStates), "[]")
	eq(t, w.ExpiryIsCeiling, false)
	opened := payloadOf[agentWaitOpened](t, e.bus.of(NameAgentWaitOpened, w.ID)[0].Payload)
	if opened.EventName != nil {
		t.Fatal("eventName on a timer's Opened")
	}
	eq(t, opened.SubjectKind, apigen.WaitSubjectKindTimer.String())
	b, _ := json.Marshal(opened)
	if strings.Contains(string(b), "eventName") {
		t.Fatalf("eventName written: %s", b)
	}
	eq(t, e.s.Selects(e.ctx(), ""), false)
	eq(t, must(e.s.OnEvent(e.ctx(), "x", "SCMRelease", nil, "{}"))(t), 0)
	e.s.ResolveUnresolved(e.ctx())
	eq(t, len(e.resolver.asked), 0, "never looked up")

	unnamed := must(e.s.Create(e.ctx(), id, decl("", nil, minutes(5))))(t)
	eq(t, unnamed.Label, timerLabel(*unnamed.ExpiresAt))

	e.expire(w.ID, time.Hour)
	e.s.Sweep(e.ctx())
	eq(t, e.pending(id), `Timer up: "look at the deploy"`)
	closes := e.bus.of(NameAgentWaitClosed, w.ID)
	eq(t, len(closes), 1)
	eq(t, payloadOf[agentWaitClosed](t, closes[0].Payload).State, apigen.AgentWaitStateTimedOut.String())
	eq(t, e.reporter.last(t, *e.row(id).WorkID).Cause, CauseTimedOut)

	_, err := e.s.Create(e.ctx(), id, decl("x", nil, nil))
	eq(t, status(err), 400)
	if !strings.HasPrefix(err.Error(), "A wait needs a selection") {
		t.Fatal(err)
	}
	contains(t, err.Error(), "for a timer, a timeout")
	_, err = e.s.Create(e.ctx(), id, decl("x", nil, hours(25)))
	eq(t, status(err), 400)
	_, err = e.s.Create(e.ctx(), id, decl("x", nil, timeout(0)))
	eq(t, status(err), 400)

	for range MaxOpen - 1 {
		must(e.s.Create(e.ctx(), id, decl("t", nil, minutes(5))))(t)
	}
	_, err = e.s.Create(e.ctx(), id, decl("t", nil, minutes(5)))
	eq(t, status(err), 409, "the cap counts timers")
}

func TestAnUnknownAgentHasNoWaitsToList(t *testing.T) {
	e := newEnv(t)
	_, err := e.s.List(e.ctx(), uuid.New(), nil, nil)
	eq(t, status(err), 404)
	eq(t, len(must(e.s.List(e.ctx(), e.agent("w-empty"), nil, nil))(t)), 0)
}

func TestOnlyAnActiveAgentDeclares(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-inactive")
	e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
	_, err := e.s.Create(e.ctx(), id, decl("x", entityVerified(t, "e-1"), nil))
	eq(t, status(err), 409)
	_, err = e.s.Create(e.ctx(), uuid.New(), decl("x", entityVerified(t, "e-1"), nil))
	eq(t, status(err), 404)
}

// The live stream names the agent when its wait opens, when the subject of one
// moves and when it closes (qits-5603).
func TestTheLiveStreamNamesTheAgentOfAWait(t *testing.T) {
	e := newEnv(t)
	pages, live := feedtest.Listen(t)
	e.s.Feed = pages
	id := e.agent("w-live")
	w := must(e.s.Create(e.ctx(), id, decl("ticket e-1 verified", entityVerified(t, "e-1"), nil)))(t)
	live.Hears(id.String())
	live.Forget()
	e.s.announceAll(e.ctx(), []pending{e.s.changedEvent(w, "")})
	live.Hears(id.String())
	live.Forget()
	must(e.s.Cancel(e.ctx(), id, w.ID))(t)
	live.Hears(id.String())
}
