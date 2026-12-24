package waits

import (
	"reflect"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// Ported from Java WaitSubjectsTest.

func pEx(p, v string) selection.Condition {
	return selection.Condition{Path: p, Op: selection.Exact, Value: v}
}

func pSel(t testing.TB, event string, groups ...[]selection.Condition) *selection.Selection {
	t.Helper()
	s, err := selection.New(event, groups)
	if err != nil {
		t.Fatal(err)
	}
	return &s
}

// perState is one group per state, the shape the CLI's presets write.
func pPerState(t testing.TB, event, refPath, ref, statePath string, states ...string) *selection.Selection {
	var groups [][]selection.Condition
	for _, s := range states {
		groups = append(groups, []selection.Condition{pEx(refPath, ref), pEx(statePath, s)})
	}
	return pSel(t, event, groups...)
}

func pPayload(raw string) any { return selection.ParsePayload(raw) }

func pState(t *testing.T, subject *Subject, name, raw string, refs ...string) string {
	t.Helper()
	s, ok := StateIn(subject, name, pPayload(raw), refs)
	if !ok {
		return "<none>"
	}
	return s
}

func pEq(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestTheReleaseRequestPresetNamesTheRequestAndItsEndStates(t *testing.T) {
	s := ParseSubject(pPerState(t, ReleaseRequestStateChanged, "releaseRequestQualifiedId", "qits-qits-rr-12", "state",
		"FINALIZED", "REJECTED", "FAILED", "WITHDRAWN", "OBSOLETE"))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindReleaseRequest.String(), Ref: "qits-qits-rr-12",
		TargetStates: []string{"FINALIZED", "REJECTED", "FAILED", "WITHDRAWN", "OBSOLETE"}})
}

func TestARequestNamedByItsUUIDIsARequestToo(t *testing.T) {
	s := ParseSubject(pPerState(t, ReleaseRequestStateChanged, "releaseRequestId", "u-1", "state", "FINALIZED"))
	pEq(t, []string{s.Kind, s.Ref}, []string{apigen.WaitSubjectKindReleaseRequest.String(), "u-1"})
}

func TestAStepWaitNamesTheStepRunAndItsStates(t *testing.T) {
	pEq(t, ParseSubject(pPerState(t, ReleaseRequestStepChanged, "stepRunId", "11", "state", "SUCCEEDED", "FAILED")),
		Subject{Kind: apigen.WaitSubjectKindCiRun.String(), Ref: "11", TargetStates: []string{"SUCCEEDED", "FAILED"}})
	pEq(t, ParseSubject(pSel(t, ReleaseRequestStepChanged, []selection.Condition{pEx("stepRunId", "11")})),
		Subject{Kind: apigen.WaitSubjectKindCiRun.String(), Ref: "11", TargetStates: []string{}})
}

func TestTheRetiredQitsCIEventsNameNoSubject(t *testing.T) {
	for _, e := range []string{"BuildStatusChanged", "BuildSuccessful", "BuildFailed"} {
		pEq(t, ParseSubject(pSel(t, e, []selection.Condition{pEx("runId", "r-1")})).Kind, apigen.WaitSubjectKindOther.String())
	}
}

func TestTheWorkPresetNamesTheItemAndItsStatus(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, EntityTransitioned, []selection.Condition{pEx("entities[].entityId", "e-1"), pEx("entities[].status", "VERIFIED")})),
		Subject{Kind: apigen.WaitSubjectKindWorkItem.String(), Ref: "e-1", TargetStates: []string{"VERIFIED"}})
}

func TestACommentWaitNamesItsItemsThread(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, EntityCommented, []selection.Condition{pEx("entityId", "e-1")})),
		Subject{Kind: apigen.WaitSubjectKindComments.String(), Ref: "e-1", TargetStates: []string{}})
}

func TestGroupsNamingDifferentSubjectsAreOther(t *testing.T) {
	s := ParseSubject(pSel(t, ReleaseRequestStepChanged, []selection.Condition{pEx("stepRunId", "1"), pEx("state", "SUCCEEDED")},
		[]selection.Condition{pEx("stepRunId", "2"), pEx("state", "SUCCEEDED")}))
	pEq(t, []string{s.Kind, s.Ref}, []string{apigen.WaitSubjectKindOther.String(), ""})
}

func TestAGroupWithoutTheRefIsOther(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, ReleaseRequestStepChanged, []selection.Condition{pEx("stepRunId", "1")}, []selection.Condition{pEx("state", "SUCCEEDED")})).Kind, apigen.WaitSubjectKindOther.String())
}

func TestAPrefixOnTheRefIsOther(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, ReleaseRequestStepChanged, []selection.Condition{{Path: "stepRunId", Op: selection.Prefix, Value: "1"}})).Kind, apigen.WaitSubjectKindOther.String())
}

func TestAnUnknownEventIsOther(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, "SCMRelease", []selection.Condition{pEx("repositoryName", "x")})).Kind, apigen.WaitSubjectKindOther.String())
	pEq(t, ParseSubject(pSel(t, ReleaseRequestStepChanged)).Kind, apigen.WaitSubjectKindOther.String())
	pEq(t, ParseSubject(nil).Kind, apigen.WaitSubjectKindOther.String())
}

func TestAnEmptyRefIsStillTheRef(t *testing.T) {
	pEq(t, ParseSubject(pSel(t, ReleaseRequestStepChanged, []selection.Condition{pEx("stepRunId", "")})).Kind, apigen.WaitSubjectKindCiRun.String())
}

func TestARequestEventSaysItsStateWhenItNamesTheSubjectByEitherID(t *testing.T) {
	ev := `{"releaseRequestId":"u-1","releaseRequestQualifiedId":"x-rr-1","state":"RELEASED"}`
	pEq(t, pState(t, nil, ReleaseRequestStateChanged, ev, "x-rr-1"), "RELEASED")
	pEq(t, pState(t, nil, ReleaseRequestStateChanged, ev, "x", "u-1", ""), "RELEASED")
	pEq(t, pState(t, nil, ReleaseRequestStateChanged, ev, "other"), "<none>")
}

func TestStepEventsSayTheStepRunsState(t *testing.T) {
	// qits-release sends the step run's id as a number.
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `{"stepRunId":11,"state":"RUNNING"}`, "11"), "RUNNING")
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `{"stepRunId":11,"state":"FAILED"}`, "11"), "FAILED")
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `{"stepRunId":12,"state":"FAILED"}`, "11"), "<none>")
	pEq(t, pState(t, nil, "BuildFailed", `{"runId":"r-1","status":"FAILED"}`, "r-1"), "<none>")
}

func TestAnEntityTransitionSaysTheNamedEntitysStatus(t *testing.T) {
	ev := `{"entities":[{"entityId":"e-2","status":"DONE"},{"entityId":"e-1","status":"VERIFIED"}]}`
	pEq(t, pState(t, nil, EntityTransitioned, ev, "e-1"), "VERIFIED")
	pEq(t, pState(t, nil, EntityTransitioned, ev, "e-3"), "<none>")
}

func TestACommentCarriesNoState(t *testing.T) {
	pEq(t, pState(t, nil, EntityCommented, `{"entityId":"e-1"}`, "e-1"), "<none>")
}

func TestAPayloadThatIsNoObjectCarriesNoState(t *testing.T) {
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `["11"]`, "11"), "<none>")
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `garbage`, "11"), "<none>")
	pEq(t, pState(t, nil, ReleaseRequestStepChanged, `{"stepRunId":11,"state":"FAILED"}`), "<none>")
}

func TestFinalStatesPerKind(t *testing.T) {
	for _, c := range []struct {
		kind, state string
		final       bool
	}{
		{apigen.WaitSubjectKindReleaseRequest.String(), "FINALIZED", true}, {apigen.WaitSubjectKindReleaseRequest.String(), "OBSOLETE", true},
		{apigen.WaitSubjectKindReleaseRequest.String(), "REJECTED", false}, {apigen.WaitSubjectKindReleaseRequest.String(), "RELEASED", false},
		{apigen.WaitSubjectKindCiRun.String(), "SUCCEEDED", true}, {apigen.WaitSubjectKindCiRun.String(), "FAILED", true}, {apigen.WaitSubjectKindCiRun.String(), "SKIPPED", true},
		{apigen.WaitSubjectKindCiRun.String(), "SUPERSEDED", true}, {apigen.WaitSubjectKindCiRun.String(), "OWED", true},
		{apigen.WaitSubjectKindCiRun.String(), "QUEUED", false}, {apigen.WaitSubjectKindCiRun.String(), "STARTING", false}, {apigen.WaitSubjectKindCiRun.String(), "LEASED", false},
		{apigen.WaitSubjectKindCiRun.String(), "RUNNING", false}, {apigen.WaitSubjectKindCiRun.String(), "ENDING", false},
		{apigen.WaitSubjectKindWorkItem.String(), "DROPPED", true}, {apigen.WaitSubjectKindWorkItem.String(), "VERIFIED", false},
		{apigen.WaitSubjectKindComments.String(), "DONE", false}, {apigen.WaitSubjectKindOther.String(), "DONE", false}, {apigen.WaitSubjectKindReleaseRequest.String(), "", false},
		{apigen.WaitSubjectKindBranch.String(), "LIVE", true}, {apigen.WaitSubjectKindBranch.String(), "WITHDRAWN", true}, {apigen.WaitSubjectKindBranch.String(), "JOINED", false},
		{apigen.WaitSubjectKindBranch.String(), "RELEASED", false},
	} {
		if IsFinal(c.kind, c.state) != c.final {
			t.Errorf("%s %s", c.kind, c.state)
		}
	}
}

func TestTheBranchPresetNamesTheBranchAndItsSteps(t *testing.T) {
	s := ParseSubject(pPerState(t, BranchDeliveryChanged, "branch", "ticket/qits-1615", "step", "LIVE", "WITHDRAWN"))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindBranch.String(), Ref: "ticket/qits-1615", TargetStates: []string{"LIVE", "WITHDRAWN"}, StatePath: "step"})
}

func TestABranchWaitMayAlsoNameTheRepository(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-1615"),
		pEx("repository", "qits-workspaces-service"), pEx("step", "LIVE")}))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindBranch.String(), Ref: "ticket/qits-1615", TargetStates: []string{"LIVE"}, StatePath: "step",
		Repository: "qits-workspaces-service"})
}

func TestABranchWaitMayNameEverywhereInsteadOfStep(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("everywhere", "LIVE")}))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindBranch.String(), Ref: "ticket/qits-1615", TargetStates: []string{"LIVE"}, StatePath: "everywhere"})
}

func TestAnEarlyFireBranchWaitUsesStepInEveryGroup(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("step", "JOINED")},
		[]selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("step", "CONFLICTED")}))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindBranch.String(), Ref: "ticket/qits-1615", TargetStates: []string{"JOINED", "CONFLICTED"}, StatePath: "step"})
}

func TestABranchWaitMixingStepAndEverywhereIsStillBranch(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("step", "JOINED")},
		[]selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("everywhere", "LIVE")}))
	pEq(t, s, Subject{Kind: apigen.WaitSubjectKindBranch.String(), Ref: "ticket/qits-1615", TargetStates: []string{"JOINED", "LIVE"}, StatePath: "everywhere"})
}

func TestAGroupNamingAnotherBranchIsOther(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-1615"), pEx("step", "LIVE")},
		[]selection.Condition{pEx("branch", "ticket/qits-1616"), pEx("step", "LIVE")}))
	pEq(t, []string{s.Kind, s.Ref}, []string{apigen.WaitSubjectKindOther.String(), ""})
}

func TestABranchEventSaysItsStepWhenItNamesTheBranch(t *testing.T) {
	ev := `{"branch":"ticket/qits-1615","repository":"qits-workspaces-service","step":"LIVE"}`
	pEq(t, pState(t, nil, BranchDeliveryChanged, ev, "ticket/qits-1615"), "LIVE")
	pEq(t, pState(t, nil, BranchDeliveryChanged, ev, "ticket/other"), "<none>")
}

func pLiveEverywhere(t *testing.T, b string) *selection.Selection {
	return pSel(t, BranchDeliveryChanged,
		[]selection.Condition{pEx("branch", b), pEx("everywhere", "LIVE")},
		[]selection.Condition{pEx("branch", b), pEx("step", "FAILED")},
		[]selection.Condition{pEx("branch", b), pEx("step", "CONFLICTED")},
		[]selection.Condition{pEx("branch", b), pEx("step", "WITHDRAWN")})
}

func pLiveIn(t *testing.T, b, repo string) *selection.Selection {
	var groups [][]selection.Condition
	for _, step := range []string{"LIVE", "FAILED", "CONFLICTED", "WITHDRAWN"} {
		groups = append(groups, []selection.Condition{pEx("branch", b), pEx("repository", repo), pEx("projectId", "p-1"), pEx("step", step)})
	}
	return pSel(t, BranchDeliveryChanged, groups...)
}

func TestAnEverywhereWaitReadsEverywhereNotOneRepositorysStep(t *testing.T) {
	s := ParseSubject(pLiveEverywhere(t, "ticket/qits-1736"))
	pEq(t, []string{s.StatePath, s.Repository}, []string{"everywhere", ""})
	pEq(t, s.TargetStates, []string{"LIVE", "FAILED", "CONFLICTED", "WITHDRAWN"})
	ref := "ticket/qits-1736"
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"a","step":"LIVE","everywhere":"PUSHED"}`, ref), "PUSHED")
	allLive := `{"branch":"ticket/qits-1736","repository":"b","step":"LIVE","everywhere":"LIVE"}`
	pEq(t, pState(t, &s, BranchDeliveryChanged, allLive, ref), "LIVE")
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"a","step":"FAILED","everywhere":null}`, ref), "<none>")
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"a","step":"LIVE"}`, ref), "<none>")
	pEq(t, pState(t, &s, BranchDeliveryChanged, allLive, "ticket/other"), "<none>")
}

func TestARepositoryScopedWaitReadsOnlyItsRepositorysStep(t *testing.T) {
	s := ParseSubject(pLiveIn(t, "ticket/qits-1736", "a"))
	pEq(t, []string{s.StatePath, s.Repository}, []string{"step", "a"})
	ref := "ticket/qits-1736"
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"b","step":"LIVE","everywhere":"PUSHED"}`, ref), "<none>")
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"a","step":"JOINED","everywhere":"PUSHED"}`, ref), "JOINED")
}

func TestGroupsDisagreeingOnTheRepositoryLeaveNoRepositoryFilter(t *testing.T) {
	s := ParseSubject(pSel(t, BranchDeliveryChanged,
		[]selection.Condition{pEx("branch", "ticket/qits-1736"), pEx("repository", "a"), pEx("step", "LIVE")},
		[]selection.Condition{pEx("branch", "ticket/qits-1736"), pEx("repository", "b"), pEx("step", "LIVE")}))
	pEq(t, []string{s.StatePath, s.Repository}, []string{"step", ""})
	pEq(t, pState(t, &s, BranchDeliveryChanged, `{"branch":"ticket/qits-1736","repository":"b","step":"LIVE"}`, "ticket/qits-1736"), "LIVE")
}

func TestOtherKindsCarryNoBranchReading(t *testing.T) {
	s := ParseSubject(pPerState(t, ReleaseRequestStepChanged, "stepRunId", "11", "state", "SUCCEEDED"))
	pEq(t, []string{s.StatePath, s.Repository}, []string{"", ""})
}

func TestAStoredKindReadsBack(t *testing.T) {
	pEq(t, KindOf(nil), "")
	pEq(t, KindOf(ptr("CI_RUN")), apigen.WaitSubjectKindCiRun.String())
	pEq(t, KindOf(ptr("SOMETHING_NEW")), apigen.WaitSubjectKindOther.String())
}
