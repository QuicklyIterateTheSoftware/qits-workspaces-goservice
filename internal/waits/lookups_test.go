package waits

// Java AgentWaitLookupMatchTest (a looked-up target state closes the wait,
// qits-1668) and AgentWaitBreakTest (a wait that can no longer be satisfied
// is closed BROKEN, qits-1961), case by case. The event log is empty: only
// the lookup can close a wait here.

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// --- AgentWaitLookupMatchTest ----------------------------------------------------------------

func TestARunThatSucceededBeforeTheDeclarationMatchesTheWaitAtOnce(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lookup")
	run := uuid.NewString()
	finished := time.Now().Add(-time.Hour).Truncate(time.Minute)
	e.resolver.answer(run, Resolved{SubjectID: run, State: "SUCCEEDED", StateAt: &finished})
	w := must(e.s.Create(e.ctx(), id, decl("run done", runEnds(t, run), hours(1))))(t)

	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	if w.MatchedEventID != nil || w.ClosedAt == nil {
		t.Fatal("no event matched it; it is closed")
	}
	eq(t, deref(w.SubjectState), "SUCCEEDED")
	turn := e.pending(id)
	if !strings.HasPrefix(turn, `Your wait "run done" matched when its subject was looked up`) {
		t.Fatal(turn)
	}
	contains(t, turn, "step run "+run+" is already SUCCEEDED since "+finished.UTC().Format("15:04")+" UTC")
	eq(t, strings.Count(turn, "Your wait"), 1, "one wake")

	closes := e.bus.of(NameAgentWaitClosed, w.ID)
	eq(t, len(closes), 1)
	c := payloadOf[agentWaitClosed](t, closes[0].Payload)
	eq(t, c.State, apigen.AgentWaitStateMatched.String())
	if c.MatchedEventID != nil {
		t.Fatal("no matched event")
	}
	changed := e.bus.of(NameAgentWaitChanged, w.ID)
	eq(t, len(changed), 1)
	eq(t, deref(payloadOf[agentWaitChanged](t, changed[0].Payload).SubjectState), "SUCCEEDED")
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Waiting, false)
	eq(t, last.Cause, CauseMatched)

	eq(t, e.s.resolveSubject(e.ctx(), w.ID, time.Now()), false, "a closed wait")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
	eq(t, e.pending(id), turn)
}

func TestALaterLookupThatFindsATargetStateMatchesTheWait(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lookup")
	run := uuid.NewString()
	started := at("2026-10-29T08:00:00Z")
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING", StateAt: &started})
	w := must(e.s.Create(e.ctx(), id, decl("", runEnds(t, run), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(w.SubjectState), "RUNNING")
	eq(t, e.pending(id), "")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 0)

	finished := at("2026-10-29T08:20:00Z")
	e.resolver.answer(run, Resolved{SubjectID: run, State: "FAILED", StateAt: &finished})
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, time.Now()), true)
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	if row.MatchedEventID != nil {
		t.Fatal("no event")
	}
	eq(t, deref(row.SubjectState), "FAILED")
	contains(t, e.pending(id), "is already FAILED since 08:20 UTC")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
}

func TestAPassThatLooksUpAFailedLookupAgainMatchesTheWait(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lookup")
	run := uuid.NewString()
	e.resolver.fail(run, "qits-ci did not answer.")
	w := must(e.s.Create(e.ctx(), id, decl("", runEnds(t, run), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(w.SubjectError), "qits-ci did not answer.")

	e.resolver.answer(run, Resolved{SubjectID: run, State: "SUCCEEDED"})
	e.s.ResolveUnresolved(e.ctx())
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	if row.SubjectError != nil {
		t.Fatal("error kept")
	}
	contains(t, e.pending(id), "is already SUCCEEDED, as looked up.")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
}

func TestAFinalStateTheWaitDoesNotWaitForBreaksItAndCommentsStayOpen(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lookup")
	item := "qits-" + uuid.NewString()
	now := time.Now()
	e.resolver.answer(item, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: item, State: "DROPPED", StateAt: &now})
	entity := "e-" + uuid.NewString()
	e.resolver.answer(entity, Resolved{SubjectID: uuid.NewString(), State: "VERIFIED", StateAt: &now})

	w := must(e.s.Create(e.ctx(), id, decl("", entityVerified(t, item), nil)))(t)
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindWorkItem.String())
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(w.SubjectState), "DROPPED")
	comments := must(e.s.Create(e.ctx(), id, decl("", sel(t, EntityCommented, group(exact("entityId", entity))), nil)))(t)
	eq(t, deref(comments.SubjectKind), apigen.WaitSubjectKindComments.String())
	eq(t, comments.State, apigen.AgentWaitStateOpen.String())
	contains(t, e.pending(id), "(BROKEN): "+item+" is DROPPED")
	eq(t, payloadOf[agentWaitClosed](t, e.bus.of(NameAgentWaitClosed, w.ID)[0].Payload).State, apigen.AgentWaitStateBroken.String())
	eq(t, len(e.bus.of(NameAgentWaitClosed, comments.ID)), 0)
}

func TestACIStepRunIsLookedUpByItsNumber(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	run := "4242"
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING"})
	w := must(e.s.CreateForDesk(e.ctx(), of(project), decl("run done", runEnds(t, run), nil), ""))(t)
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindCiRun.String())
	got := e.resolver.lookupsOf(run)
	eq(t, len(got), 1)
	eq(t, got[0], apigen.WaitSubjectKindCiRun.String()+" "+run)
}

func TestADeskWaitOnAFinalizedRequestMatchesAtOnceAndAnnouncesItsClose(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	request := "qits-x-rr-" + uuid.NewString()
	finalized := at("2026-10-29T07:05:00Z")
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "FINALIZED",
		StateAt: &finalized})
	w := must(e.s.CreateForDesk(e.ctx(), of(project), decl("rr ends", requestEnds(t, request), nil), ""))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	if w.MatchedEventID != nil || w.ClosedEventID == nil {
		t.Fatal("no matched event; an announcement recorded")
	}
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindReleaseRequest.String())
	eq(t, deref(w.SubjectRef), request)
	eq(t, deref(w.TargetStates), `["FINALIZED","REJECTED"]`)
	eq(t, deref(w.SubjectState), "FINALIZED")
	got := e.resolver.lookupsOf(request)
	eq(t, len(got), 1)
	eq(t, got[0], apigen.WaitSubjectKindReleaseRequest.String()+" "+request)

	evs := e.bus.of(NameDeskWaitClosed, w.ID)
	eq(t, len(evs), 1)
	p := payloadOf[deskWaitClosed](t, evs[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateMatched.String())
	if p.MatchedEventID != nil {
		t.Fatal("no matched event")
	}
	eq(t, p.ProjectID, of(project).slug)
	contains(t, deref(p.Turn), request+" is already FINALIZED since 07:05 UTC")
	eq(t, len(e.bus.of(NameAgentWaitChanged, w.ID)), 0, "a desk announces no agent wait event")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 0)
}

// raceTheSchedulerOn stages a scheduler's lookup of the wait on ref against
// its declaration's (qits-2508): once the declaration's lookup is counted, a
// second goroutine looks the same wait up, and the declaration's lookup gives
// it 1.5s to ask too before it answers.
func raceTheSchedulerOn(e *env, ref string) *sync.WaitGroup {
	var done sync.WaitGroup
	done.Add(1)
	e.resolver.onceOnResolve(ref, func() {
		var id uuid.UUID
		if err := e.db.QueryRow(e.ctx(), "select id from agent_wait where subject_ref = $1", ref).Scan(&id); err != nil {
			e.t.Error(err)
			done.Done()
			return
		}
		started := make(chan struct{})
		go func() {
			defer done.Done()
			close(started)
			e.s.resolveSubject(e.ctx(), id, micros(time.Now()))
		}()
		<-started
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) && len(e.resolver.lookupsOf(ref)) < 2 {
			time.Sleep(10 * time.Millisecond)
		}
	})
	return &done
}

func TestADesksLookupIsNotRepeatedByAConcurrentSchedulerPass(t *testing.T) {
	e := newEnv(t)
	request := "qits-x-rr-" + uuid.NewString()
	now := time.Now()
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "FINALIZED", StateAt: &now})
	pass := raceTheSchedulerOn(e, request)
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("rr ends", requestEnds(t, request), nil), ""))(t)
	pass.Wait()
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, len(e.resolver.lookupsOf(request)), 1, "one lookup")
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 1)
}

func TestAnAgentsLookupIsNotRepeatedByAConcurrentSchedulerPass(t *testing.T) {
	e := newEnv(t)
	run := uuid.NewString()
	now := time.Now()
	e.resolver.answer(run, Resolved{SubjectID: run, State: "SUCCEEDED", StateAt: &now})
	pass := raceTheSchedulerOn(e, run)
	w := must(e.s.Create(e.ctx(), e.agent("w-race"), decl("run done", runEnds(t, run), hours(1))))(t)
	pass.Wait()
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, len(e.resolver.lookupsOf(run)), 1, "one lookup")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
}

func TestAPassThatSelectedAWaitBeforeAnotherLookupCommittedDoesNotAskAgain(t *testing.T) {
	e := newEnv(t)
	run := uuid.NewString()
	now := time.Now()
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING", StateAt: &now})
	w := must(e.s.Create(e.ctx(), e.agent("w-pass"), decl("", runEnds(t, run), nil)))(t)
	eq(t, len(e.resolver.lookupsOf(run)), 1)
	backdate := func() {
		e.exec("update agent_wait set subject_resolved_at = $2 where id = $1", w.ID, time.Now().Add(-24*time.Hour))
	}
	backdate()
	seen := e.wait(w.ID).SubjectResolvedAt                             // the pass selected it…
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, micros(time.Now())), true) // …another caller looked it up…
	eq(t, len(e.resolver.lookupsOf(run)), 2)
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, askedAfter(seen)), false) // …so the pass does not ask again.
	eq(t, len(e.resolver.lookupsOf(run)), 2)

	backdate()
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, askedAfter(e.wait(w.ID).SubjectResolvedAt)), true)
	eq(t, len(e.resolver.lookupsOf(run)), 3)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
}

func TestADeskWaitWhoseRequestIsStillOpenStaysOpen(t *testing.T) {
	e := newEnv(t)
	request := "qits-x-rr-" + uuid.NewString()
	now := time.Now()
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "PENDING", StateAt: &now})
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("", requestEnds(t, request), nil), ""))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(w.SubjectState), "PENDING")
	eq(t, len(e.bus.all()), 0)
}

// --- AgentWaitBreakTest ----------------------------------------------------------------------

func requestFinalized(t *testing.T, qid string) *selection.Selection {
	return sel(t, "ReleaseRequestStateChanged", group(exact("releaseRequestQualifiedId", qid), exact("state", "FINALIZED")))
}

func untilLive(t *testing.T, branch string, early bool) *selection.Selection {
	gs := [][]selection.Condition{group(exact("branch", branch), exact("everywhere", "LIVE"))}
	if early {
		for _, step := range []string{"FAILED", "CONFLICTED", "WITHDRAWN"} {
			gs = append(gs, group(exact("branch", branch), exact("step", step)))
		}
	}
	return sel(t, "BranchDeliveryChanged", gs...)
}

func TestAFinalSubjectThatIsNoTargetBreaksTheAgentsWaitAtDeclarationWithTheTurn(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	item := "qits-" + uuid.NewString()
	dropped := at("2026-11-08T09:41:00Z")
	e.resolver.answer(item, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: item, State: "DROPPED", StateAt: &dropped})
	w := must(e.s.Create(e.ctx(), id, decl("item verified", entityVerified(t, item), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	reason := item + " is DROPPED since 09:41 UTC"
	eq(t, deref(w.BrokenReason), reason)
	if w.ClosedAt == nil || w.MatchedEventID != nil {
		t.Fatal("closed, with no event")
	}
	eq(t, e.pending(id), `Your wait "item verified" can no longer be satisfied and is closed (BROKEN): `+reason+
		`. It waited for VERIFIED. Re-plan: fix and push, or declare a wait on what you need now.`)
	closes := e.bus.of(NameAgentWaitClosed, w.ID)
	eq(t, len(closes), 1)
	c := payloadOf[agentWaitClosed](t, closes[0].Payload)
	eq(t, c.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(c.Label), "item verified")
	eq(t, deref(c.Reason), reason)
	last := e.reporter.last(t, *e.row(id).WorkID)
	eq(t, last.Cause, CauseBroken)
	eq(t, last.Waiting, false)
	broken := must(e.s.List(e.ctx(), id, nil, ptr(apigen.AgentWaitStateBroken.String())))(t)
	eq(t, len(broken), 1)
	eq(t, broken[0].ID, w.ID)
}

func TestAStuckRequestBreaksTheWaitOnlyOnceItStoodThirtyMinutes(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	request := "qits-x-rr-" + uuid.NewString()
	rejected := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "REJECTED",
		StateAt: &rejected, Detail: "Automation golden-recordings failed"})
	w := must(e.s.Create(e.ctx(), id, decl("", requestFinalized(t, request), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String(), "a REJECTED request may reopen on a push")
	eq(t, deref(w.SubjectState), "REJECTED")

	e.exec("update agent_wait set subject_state_at = $2, subject_resolved_at = $3 where id = $1", w.ID,
		time.Now().Add(-40*time.Minute), time.Now().Add(-24*time.Hour))
	e.s.ResolveUnresolved(e.ctx())
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateBroken.String())
	if !strings.HasPrefix(deref(row.BrokenReason), request+" is REJECTED since ") ||
		!strings.HasSuffix(deref(row.BrokenReason), `: "Automation golden-recordings failed"`) {
		t.Fatal(deref(row.BrokenReason))
	}
	contains(t, e.pending(id), "It waited for FINALIZED.")
}

func TestA404BreaksTheWaitAndAnyOtherFailureLeavesItOpen(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	gone, down := "qits-"+uuid.NewString(), "qits-"+uuid.NewString()
	e.resolver.notFound(gone, "qits-projects knows no work item "+gone+".")
	e.resolver.fail(down, "qits-projects answered 503 for the work item "+down+".")
	missing := must(e.s.Create(e.ctx(), id, decl("gone verified", entityVerified(t, gone), nil)))(t)
	eq(t, missing.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(missing.BrokenReason), gone+" does not exist: qits-projects knows no work item "+gone)
	contains(t, e.pending(id), "Re-plan: check the id you waited on")
	open := must(e.s.Create(e.ctx(), id, decl("down verified", entityVerified(t, down), nil)))(t)
	eq(t, open.State, apigen.AgentWaitStateOpen.String(), "a 5xx is retried, never a break")
	if open.BrokenReason != nil {
		t.Fatal("no reason")
	}
}

func TestABranchTheLedgerDoesNotFollowBreaksThirtyMinutesAfterTheDeclaration(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	branch := "maintenance/x-" + uuid.NewString()
	e.resolver.answer(branch, Resolved{Branch: &Branch{}})
	w := must(e.s.Create(e.ctx(), id, decl("branch live everywhere", untilLive(t, branch, true), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String(), "the ledger may not have written it yet")
	if !strings.HasPrefix(e.resolver.lookupsOf(branch)[0], apigen.WaitSubjectKindBranch.String()+" "+branch) {
		t.Fatal(e.resolver.lookupsOf(branch))
	}
	asked := len(e.resolver.lookupsOf(branch))
	e.s.ResolveUnresolved(e.ctx())
	eq(t, len(e.resolver.lookupsOf(branch)), asked, "within the recheck")

	e.exec("update agent_wait set created_at = $2, subject_resolved_at = $3 where id = $1", w.ID,
		time.Now().Add(-31*time.Minute), time.Now().Add(-24*time.Hour))
	e.s.ResolveUnresolved(e.ctx())
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(row.BrokenReason), "branch "+branch+" has no delivery 31 min after the wait was declared: the delivery"+
		" ledger does not follow it, so no BranchDeliveryChanged is coming")
	contains(t, e.pending(id), "It waited for LIVE or FAILED or CONFLICTED or WITHDRAWN.")
	contains(t, e.pending(id), "Re-plan: wait on a branch the ledger follows")
}

func TestAnEverywhereWaitWithNoEarlyGroupsBreaksOnAFailedRowNamingTheRun(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	branch := "ticket/qits-" + uuid.NewString()
	failed := time.Now().Add(-45 * time.Minute).Truncate(time.Second)
	e.resolver.answer(branch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{{
		Repository: "qits-ci-service", Step: "FAILED", QualifiedID: "qits-ci-service-rr-7", RunID: "run-1952", ChangedAt: &failed}}}})
	w := must(e.s.Create(e.ctx(), id, decl("", untilLive(t, branch, false), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(w.SubjectState), "JOINED", "its state is everywhere's")
	reason := "branch " + branch + " in qits-ci-service is FAILED since " + failed.UTC().Format("15:04") +
		" UTC in qits-ci-service-rr-7: run run-1952"
	eq(t, deref(w.BrokenReason), reason)
	contains(t, e.pending(id), "(BROKEN): "+reason+". It waited for LIVE.")
}

func TestADesksWaitBreaksAndItsAnnouncementCarriesTheTurn(t *testing.T) {
	e := newEnv(t)
	request := "qits-x-rr-" + uuid.NewString()
	withdrawn := at("2026-11-08T07:05:00Z")
	e.resolver.answer(request, Resolved{SubjectID: uuid.NewString(), SubjectQualifiedID: request, State: "WITHDRAWN",
		StateAt: &withdrawn})
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("rr final", requestFinalized(t, request), nil), ""))(t)
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(w.BrokenReason), request+" is WITHDRAWN since 07:05 UTC")
	evs := e.bus.of(NameDeskWaitClosed, w.ID)
	eq(t, len(evs), 1)
	p := payloadOf[deskWaitClosed](t, evs[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateBroken.String())
	eq(t, deref(p.Turn), `Your wait "rr final" can no longer be satisfied and is closed (BROKEN): `+request+
		` is WITHDRAWN since 07:05 UTC. It waited for FINALIZED. Re-plan: fix and push, or declare a wait on what you need now.`)
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 0)
}

func TestCommentsAndOtherWaitsNeverBreakOnTheirState(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-break")
	entity := "e-" + uuid.NewString()
	now := time.Now()
	e.resolver.answer(entity, Resolved{SubjectID: uuid.NewString(), State: "DONE", StateAt: &now})
	c := must(e.s.Create(e.ctx(), id, decl("", sel(t, EntityCommented, group(exact("entityId", entity))), nil)))(t)
	eq(t, c.State, apigen.AgentWaitStateOpen.String())
	o := must(e.s.Create(e.ctx(), id, decl("", sel(t, "SCMRelease"), nil)))(t)
	eq(t, o.State, apigen.AgentWaitStateOpen.String())
}

func TestAWaitWithNoTimeoutGetsTheCeilingAndItsTimeoutSaysSo(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-ceiling")
	w := must(e.s.Create(e.ctx(), id, decl("anything", sel(t, "SCMRelease"), nil)))(t)
	eq(t, w.ExpiresAt.Sub(w.CreatedAt), DefaultTimeout)
	eq(t, w.ExpiryIsCeiling, true)
	asked := must(e.s.Create(e.ctx(), id, decl("asked", sel(t, "SCMRelease"), hours(24))))(t)
	eq(t, asked.ExpiresAt.Sub(asked.CreatedAt), 24*time.Hour)
	eq(t, asked.ExpiryIsCeiling, false)
	_, err := e.s.Create(e.ctx(), id, decl("x", sel(t, "SCMRelease"), hours(25)))
	eq(t, status(err), 400)
	contains(t, err.Error(), "PT24H (24 hours, the platform's cap)")

	e.expire(w.ID, DefaultTimeout)
	e.s.Sweep(e.ctx())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateTimedOut.String())
	contains(t, e.pending(id), `"anything" timed out after 8h, the platform's ceiling for a wait that asks for no`+
		` timeout (or for more than 24h): no SCMRelease event matched it.`)
}

// TestATimeoutTheWaiterAskedForIsNotCalledTheCeiling is in turns_test.go.
