package selection

import (
	"strings"
	"testing"
)

// Ported from qits-eventstream's EventSelectionEvaluatorTest.

const (
	entityTransitioned = `{"occurredAt":"2026-10-10T10:00:00Z","actor":"agent:abc",
	 "entities":[
	   {"entityId":"e-1","number":"qits-122","projectId":"qits","kind":"TICKET","status":"IN_PROGRESS"},
	   {"entityId":"e-2","number":"qits-123","projectId":"qits","kind":"TICKET","status":"VERIFIED",
	    "previousStatus":"DONE","labels":["agents","waits"],"estimate":3,"blocked":false}
	 ]}`
	buildStatusChanged   = `{"runId":"run-42","status":"SUCCEEDED","previousStatus":"RUNNING","releaseRequestId":"rr-7","attempt":2}`
	buildStatusWithoutRR = `{"runId":"run-43","status":"FAILED","previousStatus":"RUNNING"}`
	releaseRequestState  = `{"releaseRequestId":"rr-7","projectId":"qits","state":"MERGED","previousState":"GATING","occurredAt":"2026-10-10T10:05:00Z"}`
)

func one(t *testing.T, event string, group ...Condition) Selection {
	t.Helper()
	return must(t)(New(event, [][]Condition{group}))
}

func matchET(t *testing.T, group ...Condition) bool {
	t.Helper()
	return Matches(one(t, "EntityTransitioned", group...), "EntityTransitioned", ParsePayload(entityTransitioned))
}

func TestOneEntityReachingTheStatusMatches(t *testing.T) {
	if !matchET(t, exact("entities[].number", "qits-123"), exact("entities[].status", "VERIFIED")) {
		t.Fatal()
	}
}

func TestTheTwoConditionsMustHoldOnTheSameElement(t *testing.T) {
	if matchET(t, exact("entities[].number", "qits-122"), exact("entities[].status", "VERIFIED")) {
		t.Fatal()
	}
}

func TestASingleArrayConditionNeedsSomeElement(t *testing.T) {
	if !matchET(t, exact("entities[].status", "IN_PROGRESS")) || !matchET(t, prefix("entities[].number", "qits-12")) ||
		matchET(t, exact("entities[].status", "OBSOLETE")) {
		t.Fatal()
	}
}

func TestWalkingIntoAnArrayWithoutBracketsIsAbsent(t *testing.T) {
	if matchET(t, exact("entities.status", "VERIFIED")) || matchET(t, exists("entities.status")) || !matchET(t, absent("entities.status")) {
		t.Fatal()
	}
}

func TestPresenceInsideElementsIsPerElement(t *testing.T) {
	if !matchET(t, exact("entities[].number", "qits-123"), exists("entities[].previousStatus")) ||
		matchET(t, exact("entities[].number", "qits-122"), exists("entities[].previousStatus")) ||
		!matchET(t, exact("entities[].number", "qits-122"), absent("entities[].previousStatus")) {
		t.Fatal()
	}
}

func TestAMissingOrEmptyArrayHasNoElementSoEvenAbsentFails(t *testing.T) {
	noField := one(t, "EntityTransitioned", absent("entities[].status"))
	if Matches(noField, "EntityTransitioned", ParsePayload(`{"entities":[]}`)) || Matches(noField, "EntityTransitioned", ParsePayload(`{}`)) {
		t.Fatal()
	}
	if !Matches(one(t, "EntityTransitioned", absent("entities")), "EntityTransitioned", ParsePayload(`{}`)) {
		t.Fatal()
	}
}

func TestAScalarArrayIsSearchedByItsElements(t *testing.T) {
	if !matchET(t, exact("entities[].labels[]", "waits")) || matchET(t, exact("entities[].labels[]", "ci")) ||
		!matchET(t, exact("entities[].number", "qits-123"), exact("entities[].labels[]", "agents")) ||
		matchET(t, exact("entities[].number", "qits-122"), exact("entities[].labels[]", "agents")) ||
		!matchET(t, exists("entities[].labels[]")) {
		t.Fatal()
	}
}

func TestNonStringsCompareByTheirJSONLiteral(t *testing.T) {
	if !matchET(t, exact("entities[].estimate", "3")) || !matchET(t, exact("entities[].blocked", "false")) ||
		matchET(t, exact("entities[].estimate", "3.0")) || !matchET(t, exact("entities[].labels", `["agents","waits"]`)) {
		t.Fatal()
	}
}

func TestATopLevelConditionAndAnArrayConditionCombine(t *testing.T) {
	if !matchET(t, prefix("actor", "agent:"), exact("entities[].status", "VERIFIED")) ||
		matchET(t, prefix("actor", "user:"), exact("entities[].status", "VERIFIED")) {
		t.Fatal()
	}
}

func TestAPathThroughAScalarIsAbsent(t *testing.T) {
	if matchET(t, exists("actor.name")) || matchET(t, exact("entities[].status[]", "VERIFIED")) {
		t.Fatal()
	}
}

func TestConditionsThroughTheSameArraysShareElementsAtEveryLevel(t *testing.T) {
	payload := ParsePayload(`{"a":[{"id":"x","b":[{"c":1,"d":"no"},{"c":2,"d":"yes"}]},{"id":"y","b":[{"c":1,"d":"yes"}]}]}`)
	holds := func(g ...Condition) bool { return MatchesPayload(one(t, "E", g...), payload) }
	if !holds(exact("a[].id", "x"), exact("a[].b[].c", "2"), exact("a[].b[].d", "yes")) ||
		holds(exact("a[].id", "x"), exact("a[].b[].c", "1"), exact("a[].b[].d", "yes")) ||
		!holds(exact("a[].id", "y"), exact("a[].b[].c", "1"), exact("a[].b[].d", "yes")) {
		t.Fatal()
	}
}

func TestARunReachingAFinalStatusMatchesOneOfTheGroups(t *testing.T) {
	s := must(t)(New("BuildStatusChanged", [][]Condition{
		{exact("runId", "run-42"), exact("status", "SUCCEEDED")}, {exact("runId", "run-42"), exact("status", "FAILED")}}))
	if !Matches(s, "BuildStatusChanged", ParsePayload(buildStatusChanged)) || Matches(s, "BuildStatusChanged", ParsePayload(buildStatusWithoutRR)) {
		t.Fatal()
	}
	if MatchedGroup(s, ParsePayload(buildStatusChanged)) != 0 || MatchedGroup(s, ParsePayload(buildStatusWithoutRR)) != -1 {
		t.Fatal()
	}
}

func TestTheNameMustBeExact(t *testing.T) {
	s := one(t, "BuildStatusChanged", exact("runId", "run-42"))
	if Matches(s, "BuildStatusChange", ParsePayload(buildStatusChanged)) || Matches(s, "buildstatuschanged", ParsePayload(buildStatusChanged)) {
		t.Fatal()
	}
}

func TestPresenceAndAbsenceOfAField(t *testing.T) {
	forReleases := one(t, "BuildStatusChanged", exists("releaseRequestId"))
	notForReleases := one(t, "BuildStatusChanged", absent("releaseRequestId"))
	if !Matches(forReleases, "BuildStatusChanged", ParsePayload(buildStatusChanged)) ||
		Matches(forReleases, "BuildStatusChanged", ParsePayload(buildStatusWithoutRR)) ||
		!Matches(notForReleases, "BuildStatusChanged", ParsePayload(buildStatusWithoutRR)) {
		t.Fatal()
	}
}

func TestAJSONNullIsAbsent(t *testing.T) {
	p := ParsePayload(`{"runId":"run-1","releaseRequestId":null}`)
	if MatchesPayload(one(t, "B", exists("releaseRequestId")), p) || !MatchesPayload(one(t, "B", absent("releaseRequestId")), p) {
		t.Fatal()
	}
}

func TestNumbersCompareAsText(t *testing.T) {
	if !MatchesPayload(one(t, "B", exact("attempt", "2")), ParsePayload(buildStatusChanged)) {
		t.Fatal()
	}
}

func TestAnUnconditionalSelectionMatchesEveryEventOfTheName(t *testing.T) {
	any := must(t)(New("BuildStatusChanged", nil))
	if !Matches(any, "BuildStatusChanged", ParsePayload(buildStatusChanged)) || !Matches(any, "BuildStatusChanged", ParsePayload("")) ||
		Matches(any, "BuildSuccessful", ParsePayload(buildStatusChanged)) {
		t.Fatal()
	}
}

func TestAFinalStateOfTheRequestMatches(t *testing.T) {
	final := must(t)(ParseText("ReleaseRequestStateChanged", []string{
		"releaseRequestId=rr-7 state=MERGED", "releaseRequestId=rr-7 state=REJECTED", "releaseRequestId=rr-7 state=WITHDRAWN"}))
	if !Matches(final, "ReleaseRequestStateChanged", ParsePayload(releaseRequestState)) {
		t.Fatal()
	}
	other := strings.ReplaceAll(releaseRequestState, "rr-7", "rr-8")
	gating := strings.ReplaceAll(releaseRequestState, `"MERGED"`, `"GATING"`)
	if Matches(final, "ReleaseRequestStateChanged", ParsePayload(other)) || Matches(final, "ReleaseRequestStateChanged", ParsePayload(gating)) {
		t.Fatal()
	}
}

func TestAPayloadThatIsNotJSONHasNoPaths(t *testing.T) {
	if ParsePayload("not json {") != nil || ParsePayload("") != nil || ParsePayload("   ") != nil {
		t.Fatal()
	}
	if !Matches(one(t, "E", absent("x")), "E", ParsePayload("garbage")) || Matches(one(t, "E", exists("x")), "E", ParsePayload("garbage")) {
		t.Fatal()
	}
}

func TestAnArrayPayloadHasNoObjectPaths(t *testing.T) {
	if MatchesPayload(one(t, "E", exists("a")), ParsePayload(`[{"a":1}]`)) {
		t.Fatal()
	}
}

// An untrusted payload past MaxPayload is no tree: only an absent path holds.
func TestAPayloadOverTheBoundIsNoTree(t *testing.T) {
	big := `{"a":"` + strings.Repeat("x", MaxPayload) + `"}`
	if ParsePayload(big) != nil {
		t.Fatal("a payload over the bound was read")
	}
	if Matches(one(t, "E", exists("a")), "E", ParsePayload(big)) {
		t.Fatal()
	}
}
