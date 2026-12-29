package waits

// qits-3651: the create door composes a branch wait and a release request
// wait itself, and a preset wait fires on outcomes only, never on one that
// predates it, and names the one it closed on.

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

func groupsOf(s *selection.Selection) []string {
	var out []string
	for _, g := range s.When {
		var cs []string
		for _, c := range g {
			cs = append(cs, c.Path+"="+c.Value)
		}
		out = append(out, strings.Join(cs, " "))
	}
	return out
}

func eqList(t *testing.T, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestABranchWaitIsComposedAsTheCLIComposedIt(t *testing.T) {
	d := must(BranchDeclaration(BranchPreset{Branch: " ticket/qits-1 ", Repository: "qits-ci-service", Until: "LIVE"}))(t)
	eq(t, *d.Label, "branch ticket/qits-1 live in qits-ci-service")
	eq(t, d.Preset, PresetBranch)
	eq(t, d.Selection.Event, BranchDeliveryChanged)
	eqList(t, groupsOf(d.Selection), []string{
		"branch=ticket/qits-1 repository=qits-ci-service step=LIVE",
		"branch=ticket/qits-1 repository=qits-ci-service step=FAILED",
		"branch=ticket/qits-1 repository=qits-ci-service step=CONFLICTED",
		"branch=ticket/qits-1 repository=qits-ci-service step=WITHDRAWN",
	})

	d = must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Until: "joined"}))(t)
	eq(t, *d.Label, "branch ticket/qits-1 joined everywhere")
	eqList(t, groupsOf(d.Selection), []string{
		"branch=ticket/qits-1 everywhere=JOINED", "branch=ticket/qits-1 everywhere=RELEASED",
		"branch=ticket/qits-1 everywhere=LIVE", "branch=ticket/qits-1 step=FAILED",
		"branch=ticket/qits-1 step=CONFLICTED", "branch=ticket/qits-1 step=WITHDRAWN",
	})
	sub := ParseSubject(d.Selection)
	eq(t, sub.StatePath, pathEvery)

	d = must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Repository: "r", Until: "joined"}))(t)
	eqList(t, groupsOf(d.Selection)[:2], []string{"branch=ticket/qits-1 repository=r step=JOINED",
		"branch=ticket/qits-1 repository=r step=MOVED"})

	d = must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Until: "failed"}))(t)
	eqList(t, groupsOf(d.Selection), []string{"branch=ticket/qits-1 step=FAILED", "branch=ticket/qits-1 step=CONFLICTED"})

	d = must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Repository: "r"}))(t)
	eq(t, *d.Label, "branch ticket/qits-1 live in r", "live is the default")
}

func TestABranchWaitIsRefusedWithTheReason(t *testing.T) {
	for p, want := range map[BranchPreset]string{
		{Branch: " ", Until: "live"}:                 "Name the branch: its whole name, like ticket/qits-123.",
		{Branch: "ticket/qits-1", Until: "deployed"}: "until must be joined, released, live or failed, not 'deployed'.",
		{Branch: strings.Repeat("b", 1025)}:          "The branch's name is longer than 1024 characters.",
	} {
		_, err := BranchDeclaration(p)
		eq(t, status(err), 400)
		eq(t, err.Error(), want)
	}
	_, err := BranchDeclaration(BranchPreset{Branch: "release/2026.1", Until: "live"})
	eq(t, status(err), 400)
	contains(t, err.Error(), "the delivery ledger follows only a request's named branches")
}

func TestTheMembershipWaitIsTheBranchPresetInTheRepositorysProject(t *testing.T) {
	d := must(MembershipDeclaration("ticket/qits-2573", "qits-ci-service", "qits"))(t)
	eq(t, d.Preset, PresetBranch)
	eq(t, *d.Label, "branch ticket/qits-2573 live in qits-ci-service")
	eq(t, *d.Timeout, fromDuration(MaxTimeout))
	common := "branch=ticket/qits-2573 repository=qits-ci-service projectSlug=qits"
	eqList(t, groupsOf(d.Selection), []string{common + " step=LIVE", common + " step=FAILED",
		common + " step=CONFLICTED", common + " step=WITHDRAWN"})
}

func TestAReleaseRequestWaitClosesOnItsOutcomes(t *testing.T) {
	d := must(ReleaseRequestDeclaration(" qits-ci-service-rr-12 "))(t)
	eq(t, *d.Label, "release request qits-ci-service-rr-12 to end")
	eq(t, d.Preset, PresetReleaseRequest)
	eq(t, d.Selection.Event, ReleaseRequestStateChanged)
	q := "releaseRequestQualifiedId=qits-ci-service-rr-12 state="
	eqList(t, groupsOf(d.Selection), []string{q + "FINALIZED", q + "REJECTED", q + "CONFLICTED", q + "FAILED"})
	sub := ParseSubject(d.Selection)
	eq(t, sub.Kind, apigen.WaitSubjectKindReleaseRequest.String())
	eqList(t, sub.TargetStates, []string{"FINALIZED", "REJECTED", "CONFLICTED", "FAILED"})

	id := uuid.NewString()
	for _, ref := range []string{id, id[:8]} { // the API asks for the id of a whole uuid first
		_, err := ReleaseRequestDeclaration(ref)
		eq(t, status(err), 400)
		contains(t, err.Error(), "is neither a release request's id")
	}
}

const presetRR = "qits-ci-service-rr-12"

func rrPreset(t *testing.T) Declaration { return must(ReleaseRequestDeclaration(presetRR))(t) }

func (e *env) requestMoves(t *testing.T, state string) {
	t.Helper()
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), uuid.NewString(), ReleaseRequestStateChanged, &now, requestPayload(presetRR, state)))(t)
}

func TestARequestRejectedBeforeTheWaitIsOldNewsAndItsNextOutcomeIsTheAnswer(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-rr")
	rejected := time.Now().Add(-time.Hour)
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "REJECTED", StateAt: &rejected})
	e.recent.add("ev-rejected", ReleaseRequestStateChanged, time.Now().Add(-5*time.Minute), requestPayload(presetRR, "REJECTED"))

	w := must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String(), "neither matched by the lookup nor by the look-back, nor broken as stuck")
	eq(t, deref(w.SubjectState), "REJECTED")
	eq(t, deref(w.Preset), PresetReleaseRequest)
	eq(t, e.s.resolveSubject(e.ctx(), w.ID, time.Now()), true)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String(), "a second lookup of the same REJECTED is still old news")

	// The refold: intermediate states are not outcomes.
	for _, s := range []string{"PENDING", "FOLDED", "READY"} {
		e.requestMoves(t, s)
		eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String(), s)
	}
	eq(t, e.pending(id), "")
	e.requestMoves(t, "REJECTED")
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	turn := e.pending(id)
	contains(t, turn, "Wait closed: qits-ci-service-rr-12 is REJECTED: red build, ")
	contains(t, turn, `Your label: "release request qits-ci-service-rr-12 to end"`)
}

func TestALegacyRequestWaitStillFiresOnTheStateItFinds(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-rr")
	e.recent.add("ev-rejected", ReleaseRequestStateChanged, time.Now().Add(-5*time.Minute), requestPayload(presetRR, "REJECTED"))
	w := must(e.s.Create(e.ctx(), id, decl("", requestFinals(t, presetRR), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String(), "a wait declared by its selection keeps its semantics")
	contains(t, e.pending(id), "Wait closed: qits-ci-service-rr-12 is REJECTED: ")
}

func TestALaterLookupThatFindsTheNextOutcomeAnswersIt(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-rr")
	rejected := time.Now().Add(-time.Hour)
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "REJECTED", StateAt: &rejected})
	w := must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())

	pending := time.Now().Add(-time.Minute)
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "PENDING", StateAt: &pending})
	e.s.resolveSubject(e.ctx(), w.ID, time.Now())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	conflicted := time.Now()
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "CONFLICTED", StateAt: &conflicted})
	e.s.resolveSubject(e.ctx(), w.ID, time.Now())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String(), "a move into an outcome is news, by event or by lookup")
	contains(t, e.pending(id), "Wait closed: qits-ci-service-rr-12 is CONFLICTED since "+hhmm(conflicted)+" UTC: merge main")
}

func TestAReleaseRequestWaitIncludesDetailFromEventAndLookup(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-rr-detail")

	// Event-matched with detail.
	w1 := must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), uuid.NewString(), ReleaseRequestStateChanged, &now,
		`{"releaseRequestQualifiedId":"`+presetRR+`","state":"REJECTED","detail":"build failed on TestFoo"}`))(t)
	eq(t, e.wait(w1.ID).State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id), `Wait closed: qits-ci-service-rr-12 is REJECTED: "build failed on TestFoo"; push to fold it again.`)

	// Looked-up with detail.
	id2 := e.agent("w-rr-lookup-detail")
	pending := time.Now().Add(-time.Minute)
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "PENDING", StateAt: &pending})
	w2 := must(e.s.Create(e.ctx(), id2, rrPreset(t)))(t)
	eq(t, w2.State, apigen.AgentWaitStateOpen.String())

	failed := time.Now()
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "FAILED", StateAt: &failed, Detail: "deployment rollout timed out"})
	e.s.resolveSubject(e.ctx(), w2.ID, time.Now())
	eq(t, e.wait(w2.ID).State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id2), "Wait closed: qits-ci-service-rr-12 is FAILED since "+hhmm(failed)+
		" UTC: \"deployment rollout timed out\"; read its failed step, then `qits release-request rerun` or push.")
}

func TestAFinalizedRequestAnswersAtOnceAndAWithdrawnOneBreaks(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-rr")
	done := time.Now().Add(-time.Hour)
	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "FINALIZED", StateAt: &done})
	w := must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id), "Wait closed: qits-ci-service-rr-12 is FINALIZED since "+hhmm(done)+" UTC. Your label: ")

	e.resolver.answer(presetRR, Resolved{SubjectQualifiedID: presetRR, State: "WITHDRAWN", StateAt: &done})
	w = must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	eq(t, w.State, apigen.AgentWaitStateBroken.String())
	contains(t, deref(w.BrokenReason), "qits-ci-service-rr-12 is WITHDRAWN since")

	// A FINALIZED from before the declaration answers by look-back too.
	e.resolver.answer(presetRR, Resolved{})
	e.recent.add("ev-final", ReleaseRequestStateChanged, time.Now().Add(-time.Minute), requestPayload(presetRR, "FINALIZED"))
	w = must(e.s.Create(e.ctx(), id, rrPreset(t)))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(w.MatchedEventID), "ev-final")
}

func TestAProjectAgentsWaitRecordsTheOutcome(t *testing.T) {
	e := newEnv(t)
	w := must(e.paCreate(uuid.New(), newItem("3651"), rrPreset(t)))(t)
	e.requestMoves(t, "FAILED")
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, e.settled(w.ID), true)
	eq(t, deref(e.wait(w.ID).SubjectState), "FAILED")
}

// branchPayload is a BranchDeliveryChanged of ticket/qits-1.
func branchPayload(repo, step, everywhere string) string {
	return `{"branch":"ticket/qits-1","repository":"` + repo + `","step":"` + step + `","everywhere":"` + everywhere +
		`","qualifiedId":"` + repo + `-rr-3"}`
}

func TestABranchWaitWithoutARepositoryIgnoresAnOldFailureElsewhere(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-branch")
	// Another repository's delivery failed before the wait: old news, by look-back and by lookup.
	e.recent.add("ev-old-fail", BranchDeliveryChanged, time.Now().Add(-10*time.Minute), branchPayload("qits-ci-frontend", "FAILED", "JOINED"))
	failed := time.Now().Add(-10 * time.Minute)
	joined := time.Now().Add(-time.Minute)
	e.resolver.answer("ticket/qits-1", Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{
		{Repository: "qits-ci-frontend", Step: "FAILED", ChangedAt: &failed},
		{Repository: "qits-ci-service", Step: "JOINED", ChangedAt: &joined}}}})
	d := must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Until: "live"}))(t)
	w := must(e.s.Create(e.ctx(), id, d))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())

	// A failure after it is the answer.
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "ev-fail", BranchDeliveryChanged, &now, branchPayload("qits-ci-service", "FAILED", "JOINED")))(t)
	row := e.wait(w.ID)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(row.SubjectState), "FAILED", "the outcome it closed on")
	contains(t, e.pending(id), "Wait closed: ticket/qits-1 in qits-ci-service is FAILED (qits-ci-service-rr-3): ")
}

func TestABranchThatIsAlreadyLiveAnswersAtOnceNamingWhere(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-branch")
	live := time.Now().Add(-time.Hour)
	e.resolver.answer("ticket/qits-1", Resolved{Branch: &Branch{Everywhere: "LIVE", Deliveries: []Delivery{
		{Repository: "qits-ci-service", Step: "LIVE", QualifiedID: "qits-ci-service-rr-3", ChangedAt: &live}}}})
	d := must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Repository: "qits-ci-service", Until: "live"}))(t)
	w := must(e.s.Create(e.ctx(), id, d))(t)
	eq(t, w.State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id), "Wait closed: ticket/qits-1 in qits-ci-service is LIVE since "+hhmm(live)+" UTC (qits-ci-service-rr-3). Your label: ")
}
