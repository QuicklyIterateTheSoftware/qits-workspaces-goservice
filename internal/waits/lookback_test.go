package waits

// Java AgentWaitLookbackTest, case by case: a wait looks back at the events
// of its name from the look-back (15m) before its declaration (qits-1668), and
// replays only what still holds (qits-1677).

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

const otherEvent = "LookbackTestOtherHappened"

func failedRun(t *testing.T, run string) *selection.Selection {
	return sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", run), exact("state", "FAILED")))
}

func runPayload(run, status string) string {
	return `{"stepRunId":"` + run + `","state":"` + status + `"}`
}

func requestFinals(t *testing.T, qid string) *selection.Selection {
	var gs [][]selection.Condition
	for _, s := range []string{"FINALIZED", "REJECTED", "FAILED", "WITHDRAWN", "OBSOLETE"} {
		gs = append(gs, group(exact("releaseRequestQualifiedId", qid), exact("state", s)))
	}
	return sel(t, "ReleaseRequestStateChanged", gs...)
}

func requestPayload(qid, state string) string {
	return `{"releaseRequestQualifiedId":"` + qid + `","state":"` + state + `"}`
}

func TestAWaitDeclaredAfterItsEventFiresAtOnce(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	run, other := "run-1-"+uuid.NewString(), "run-0-"+uuid.NewString()
	failedAt := time.Now().Add(-31 * time.Second)
	e.recent.add("ev-other", "ReleaseRequestStepChanged", failedAt.Add(-5*time.Second), runPayload(other, "FAILED"))
	e.recent.add("ev-failed", "ReleaseRequestStepChanged", failedAt, runPayload(run, "FAILED"))
	// Another run's later event does not supersede this one's.
	e.recent.add("ev-later", "ReleaseRequestStepChanged", failedAt.Add(5*time.Second), runPayload(other, "RUNNING"))

	w := must(e.s.Create(e.ctx(), id, decl("run-1 failed", failedRun(t, run), hours(1))))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(w.MatchedEventID), "ev-failed")
	contains(t, e.pending(id), `Wait closed: step run `+run+` is FAILED. Your label: "run-1 failed"`)
	eq(t, w.CreatedAt.Sub(e.recent.askedAt[0]), 15*time.Minute, "asked from the look-back")
}

func TestAnEventOlderThanTheLookbackDoesNotFireTheWait(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	run := "run-2-" + uuid.NewString()
	e.recent.add("ev-old", "ReleaseRequestStepChanged", time.Now().Add(-16*time.Minute), runPayload(run, "FAILED"))
	w := must(e.s.Create(e.ctx(), id, decl("", failedRun(t, run), hours(1))))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, e.pending(id), "")
	now := time.Now()
	eq(t, must(e.s.OnEvent(e.ctx(), "ev-new", "ReleaseRequestStepChanged", &now, runPayload(run, "FAILED")))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
}

func TestADeskWaitDeclaredAfterItsEventFiresAtOnce(t *testing.T) {
	e := newEnv(t)
	run := "run-3-" + uuid.NewString()
	e.recent.add("ev-desk", "ReleaseRequestStepChanged", time.Now().Add(-10*time.Second), runPayload(run, "FAILED"))
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("run-3 failed", failedRun(t, run), nil), ""))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(w.MatchedEventID), "ev-desk")
}

func TestALogThatCannotBeReadLeavesTheWaitOpen(t *testing.T) {
	e := newEnv(t)
	e.recent.failure = errors.New("qits-events answered 503")
	w := must(e.s.Create(e.ctx(), e.agent("w-lb"), decl("", failedRun(t, "run-4"), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
}

func TestARequestThatMovedOnFromItsEndStateDoesNotFireTheWait(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	request := "qits-x-rr-" + uuid.NewString()
	now := time.Now()
	e.recent.add("rr-rejected", "ReleaseRequestStateChanged", now.Add(-60*time.Second), requestPayload(request, "REJECTED"))
	e.recent.add("rr-pending", "ReleaseRequestStateChanged", now.Add(-30*time.Second), requestPayload(request, "PENDING"))
	a := must(e.s.Create(e.ctx(), id, decl("", requestFinals(t, request), hours(1))))(t)
	d := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("", requestFinals(t, request), nil), ""))(t)
	eq(t, deref(a.SubjectKind), apigen.WaitSubjectKindReleaseRequest.String())
	eq(t, a.State, apigen.AgentWaitStateOpen.String())
	eq(t, d.State, apigen.AgentWaitStateOpen.String())
	eq(t, e.pending(id), "")
}

func TestTheLatestEventFindsTheSubjectByTheIdItsLookupResolved(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	request, rid := "qits-x-rr-"+uuid.NewString(), uuid.NewString()
	e.resolver.answer(rid, Resolved{SubjectQualifiedID: request})
	now := time.Now()
	e.recent.add("rr-rejected", "ReleaseRequestStateChanged", now.Add(-60*time.Second),
		`{"releaseRequestId":"`+rid+`","releaseRequestQualifiedId":"`+request+`","state":"FAILED"}`)
	e.recent.add("rr-pending", "ReleaseRequestStateChanged", now.Add(-30*time.Second), requestPayload(request, "PENDING"))
	byUUID := sel(t, "ReleaseRequestStateChanged", group(exact("releaseRequestId", rid), exact("state", "FAILED")))
	w := must(e.s.Create(e.ctx(), id, decl("", byUUID, hours(1))))(t)
	eq(t, deref(w.SubjectQualifiedID), request)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
}

// A wait an older version looked up holds its request's UUID, which this version neither reads nor
// clears (qits-4925): the request is still known by either id, and the wait still ends.
func TestAWaitWithItsRequestsUUIDKeepsIt(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-old")
	request, rid := "qits-x-rr-"+uuid.NewString(), uuid.NewString()
	e.resolver.answer(request, Resolved{SubjectQualifiedID: request, State: "PENDING", StateAt: ptr(time.Now().Add(-time.Hour))})
	byName := must(e.s.Create(e.ctx(), id, decl("name", requestFinals(t, request), hours(1))))(t)
	byUUID := must(e.s.Create(e.ctx(), id, decl("uuid", sel(t, "ReleaseRequestStateChanged",
		group(exact("releaseRequestId", rid), exact("state", "FINALIZED"))), hours(1))))(t)
	eq(t, deref(byName.SubjectID), "")
	e.exec(`update agent_wait set subject_id = $1, subject_qualified_id = $2, subject_resolved_at = null where id in ($3, $4)`,
		rid, request, byName.ID, byUUID.ID)
	e.s.ResolveUnresolved(e.ctx())
	eq(t, deref(e.wait(byName.ID).SubjectID), rid)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "o-1", "ReleaseRequestStateChanged", &now, `{"releaseRequestId":"`+rid+`","state":"RELEASED"}`))(t)
	eq(t, deref(e.wait(byName.ID).SubjectState), "RELEASED")
	eq(t, deref(e.wait(byUUID.ID).SubjectState), "RELEASED")
	must(e.s.OnEvent(e.ctx(), "o-2", "ReleaseRequestStateChanged", &now,
		`{"releaseRequestId":"`+rid+`","releaseRequestQualifiedId":"`+request+`","state":"FINALIZED"}`))(t)
	eq(t, e.wait(byName.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, e.wait(byUUID.ID).State, apigen.AgentWaitStateMatched.String())
}

func commentOn(entity string) string { return `{"entityId":"` + entity + `"}` }

func TestACommentFromBeforeTheWaitDoesNotFireIt(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	entity := "e-" + uuid.NewString()
	e.recent.add("c-old", EntityCommented, time.Now().Add(-3*time.Second), commentOn(entity))
	s := sel(t, EntityCommented, group(exact("entityId", entity)))
	a := must(e.s.Create(e.ctx(), id, decl("", s, hours(1))))(t)
	d := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("", s, nil), ""))(t)
	eq(t, deref(a.SubjectKind), apigen.WaitSubjectKindComments.String())
	eq(t, a.State, apigen.AgentWaitStateOpen.String())
	eq(t, d.State, apigen.AgentWaitStateOpen.String())
	now := time.Now()
	eq(t, must(e.s.OnEvent(e.ctx(), "c-new", EntityCommented, &now, commentOn(entity)))(t), 2)
	eq(t, e.wait(a.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, e.wait(d.ID).State, apigen.AgentWaitStateMatched.String())
}

func TestALookedBackCommentFiresOnlyTheWaitsThatDidNotWriteIt(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	subject, desk := "tok-workspace-agent-"+id.String(), "tok-desk-"+uuid.NewString()
	entity := "e-" + uuid.NewString()
	soon := time.Now().Add(5 * time.Second)
	e.recent.add("c-agent", EntityCommented, soon, `{"entityId":"`+entity+`","changedBy":"`+subject+`"}`)
	e.recent.add("c-desk", EntityCommented, soon, `{"entityId":"`+entity+`","changedBy":"`+desk+`"}`)
	s := sel(t, EntityCommented, group(exact("entityId", entity)))
	a := must(e.s.Create(e.ctx(), id, decl("", s, hours(1))))(t)
	d := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("", s, nil), desk))(t)
	eq(t, a.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(a.MatchedEventID), "c-desk")
	eq(t, d.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(d.MatchedEventID), "c-agent")
}

func TestTheWaitersOwnLookedBackCommentLeavesItsWaitOpen(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-lb")
	entity := "e-" + uuid.NewString()
	e.recent.add("c-own", EntityCommented, time.Now().Add(5*time.Second),
		`{"entityId":"`+entity+`","changedBy":"tok-workspace-agent-`+id.String()+`"}`)
	w := must(e.s.Create(e.ctx(), id, decl("", sel(t, EntityCommented, group(exact("entityId", entity))), hours(1))))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, e.pending(id), "")
}

func TestASelectionNamingNoSubjectReplaysNothingOlderThanTheWait(t *testing.T) {
	e := newEnv(t)
	state := "RELEASED-" + uuid.NewString()
	e.recent.add("rr-old", "ReleaseRequestStateChanged", time.Now().Add(-10*time.Minute),
		`{"releaseRequestQualifiedId":"qits-x-rr-any","state":"`+state+`"}`)
	w := must(e.s.Create(e.ctx(), e.agent("w-lb"), decl("", sel(t, "ReleaseRequestStateChanged",
		group(exact("state", state))), hours(1))))(t)
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindOther.String())
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
}

func TestARunsLatestEarlierEventFiresTheWaitAtOnce(t *testing.T) {
	e := newEnv(t)
	run := "run-5-" + uuid.NewString()
	now := time.Now()
	e.recent.add("r-running", "ReleaseRequestStepChanged", now.Add(-120*time.Second), runPayload(run, "RUNNING"))
	e.recent.add("r-failed", "ReleaseRequestStepChanged", now.Add(-60*time.Second), runPayload(run, "FAILED"))
	a := must(e.s.Create(e.ctx(), e.agent("w-lb"), decl("", failedRun(t, run), hours(1))))(t)
	d := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("", failedRun(t, run), nil), ""))(t)
	eq(t, a.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(a.MatchedEventID), "r-failed")
	eq(t, d.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(d.MatchedEventID), "r-failed")
}

func TestADeliveredEventOlderThanTheWaitDoesNotMatchIt(t *testing.T) {
	e := newEnv(t)
	key := "k-" + uuid.NewString()
	p := `{"key":"` + key + `"}`
	w := must(e.s.Create(e.ctx(), e.agent("w-lb"), decl("", sel(t, otherEvent, group(exact("key", key))), hours(1))))(t)
	created := e.wait(w.ID).CreatedAt
	eq(t, must(e.s.OnEvent(e.ctx(), "o-old", otherEvent, tp(created.Add(-time.Second)), p))(t), 0)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	eq(t, must(e.s.OnEvent(e.ctx(), "o-new", otherEvent, &created, p))(t), 1)
	eq(t, deref(e.wait(w.ID).MatchedEventID), "o-new")
}

func TestADeliveredEventAfterTheWaitMatchesIt(t *testing.T) {
	e := newEnv(t)
	key := "k-" + uuid.NewString()
	w := must(e.s.Create(e.ctx(), e.agent("w-lb"), decl("", sel(t, otherEvent, group(exact("key", key))), hours(1))))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "o-after", otherEvent, tp(e.wait(w.ID).CreatedAt.Add(time.Second)),
		`{"key":"`+key+`"}`))(t), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
}

func TestAnEventWithinTheWaitsOwnMicrosecondIsNotBeforeIt(t *testing.T) {
	created := at("2026-10-28T10:00:00.000001700Z")
	eq(t, occurredBefore(tp(at("2026-10-28T10:00:00.000000999Z")), created), true)
	eq(t, occurredBefore(tp(at("2026-10-28T10:00:00.000001000Z")), created), false)
	eq(t, occurredBefore(tp(at("2026-10-28T10:00:00.000001700Z")), created), false)
	eq(t, occurredBefore(tp(at("2026-10-28T10:00:00.000001700Z")), at("2026-10-28T10:00:00.000002Z")), false)
	eq(t, occurredBefore(nil, created), false)
}
