package waits

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// Ported from Java EventPayloadCatalogTest, LiveEventFieldsTest and
// UnfollowedBranchesTest.

func cPre(p, v string) selection.Condition {
	return selection.Condition{Path: p, Op: selection.Prefix, Value: v}
}
func cHas(p string) selection.Condition { return selection.Condition{Path: p, Op: selection.Exists} }
func cNo(p string) selection.Condition  { return selection.Condition{Path: p, Op: selection.Absent} }

func one1(t testing.TB, event string, group ...selection.Condition) selection.Selection {
	t.Helper()
	if len(group) == 0 {
		return *pSel(t, event)
	}
	return *pSel(t, event, group)
}

func cRefused(t *testing.T, event string, group ...selection.Condition) string {
	t.Helper()
	r := ShippedCatalog().Refusal(one1(t, event, group...))
	if r == "" {
		t.Fatalf("expected a refusal for %s %+v", event, group)
	}
	return r
}

func cAdmitted(t *testing.T, event string, group ...selection.Condition) {
	t.Helper()
	if r := ShippedCatalog().Refusal(one1(t, event, group...)); r != "" {
		t.Fatalf("expected %s %+v admitted: %s", event, group, r)
	}
}

func has(t *testing.T, s, part string) {
	t.Helper()
	if !strings.Contains(s, part) {
		t.Fatalf("%q does not contain %q", s, part)
	}
}

// --- EventPayloadCatalogTest ---

func TestAnUnknownFieldIsRefusedWithTheClosestAndEveryField(t *testing.T) {
	pEq(t, cRefused(t, "ReleaseRequestStepChanged", pEx("repositoryId", "x")),
		"ReleaseRequestStepChanged carries no field 'repositoryId'; did you mean 'repoId'? Its fields:"+
			" attempt, changedAt, detail, exitCode, generation, jobId, leaseId, memoryMb, oomKilled, phase, pipelineId, projectId,"+
			" projectSlug, releaseRequestId, releaseRequestQualifiedId, repoId, repoName, sha, state, step, stepRunId, targetId, targetName, worktreeId.")
}

func TestTheHintPrefersACaseOnlyDifferenceThenTheSmallestEdit(t *testing.T) {
	has(t, cRefused(t, "ReleaseRequestStepChanged", pEx("StepRunId", "1")), "did you mean 'stepRunId'?")
	has(t, cRefused(t, "ReleaseRequestStepChanged", pEx("stat", "1")), "did you mean 'state'?")
	has(t, cRefused(t, "ReleaseRequestStepChanged", pEx("worktree", "1")), "did you mean 'worktreeId'?")
	has(t, cRefused(t, "ReleaseRequestStateChanged", pEx("repositoryId", "1")), "carries no field 'repositoryId'. Name 'repoName' and 'projectSlug' instead,")
	if r := cRefused(t, "ReleaseRequestStepChanged", pEx("zzzzzzzz", "1")); strings.Contains(r, "did you mean") {
		t.Fatal(r)
	}
}

func TestTheEnvelopeFieldsAreNoPayloadField(t *testing.T) {
	if r := cRefused(t, "AgentRemoved", cHas("occurredAt")); !strings.HasPrefix(r, "AgentRemoved carries no field 'occurredAt' (occurredAt rides the envelope") {
		t.Fatal(r)
	}
	cRefused(t, "AgentRemoved", pEx("eventId", "e"))
}

func TestAnUnknownFieldInsideAListElementNamesThatElementsFields(t *testing.T) {
	r := cRefused(t, "EntityTransitioned", pEx("entities[].state", "DONE"))
	if !strings.HasPrefix(r, "EntityTransitioned carries no field 'entities[].state'; did you mean 'entities[].status'?"+
		" The fields of 'entities[]': archetype, changedBy, changedByName, entityId,") {
		t.Fatal(r)
	}
}

func TestBracketsOnAFieldThatIsNoListAreRefused(t *testing.T) {
	has(t, cRefused(t, "ReleaseRequestStepChanged", pEx("state[]", "x")), "is not a list")
}

func TestDescendingBelowASingleValueIsRefused(t *testing.T) {
	has(t, cRefused(t, "ReleaseRequestStepChanged", pEx("state.x", "y")), "'state' is a single value")
	has(t, cRefused(t, "ReleaseRequestStateChanged", pEx("branches[].name", "b")), "'branches[]' is a single value")
}

func TestPassingThroughAListWithoutBracketsIsRefused(t *testing.T) {
	has(t, cRefused(t, "EntityTransitioned", pEx("entities.status", "DONE")), "write 'entities[].status'")
}

func TestComparingAWholeListIsRefusedWithAHintToItsElements(t *testing.T) {
	has(t, cRefused(t, "ReleaseRequestStateChanged", pEx("branches", "ticket/x")), "write 'branches[]'")
	has(t, cRefused(t, "EntityTransitioned", cPre("entities", "x")), "'entities[].<field>' (archetype, ")
	has(t, cRefused(t, "EntityTransitioned", pEx("entities[]", "x")), "is an object")
}

func TestPresenceHoldsOnEveryDeclaredFieldIncludingABareList(t *testing.T) {
	cAdmitted(t, "EntityTransitioned", cNo("entities"))
	cAdmitted(t, "EntityTransitioned", cHas("entities"))
	cAdmitted(t, "EntityTransitioned", cHas("entities[]"))
	cAdmitted(t, "EntityTransitioned", cNo("entities[].parentId"))
	cAdmitted(t, "AgentRemoved", cNo("discardedBy"))
	cAdmitted(t, "ReleaseRequestStepChanged", cHas("releaseRequestQualifiedId"))
}

func TestListElementsAreReachedWithBrackets(t *testing.T) {
	cAdmitted(t, "ReleaseRequestStateChanged", pEx("branches[]", "ticket/qits-1849"))
	cAdmitted(t, "EntityCommented", pEx("mentions[]", "desk"))
	cAdmitted(t, "AgentWaitOpened", cPre("targetStates[]", "FIN"))
	cAdmitted(t, "EntityTransitioned", pEx("entities[].entityId", "e"), pEx("entities[].status", "VERIFIED"))
}

func TestThePresetPathsAreAdmitted(t *testing.T) {
	cAdmitted(t, "ReleaseRequestStateChanged", pEx("releaseRequestQualifiedId", "qits-qits-rr-1"), pEx("state", "FINALIZED"))
	cAdmitted(t, "ReleaseRequestStateChanged", pEx("releaseRequestId", "r")) // until no deployed CLI pact has it
	cAdmitted(t, "ReleaseRequestStepChanged", pEx("stepRunId", "11"), pEx("state", "SUCCEEDED"))
	cAdmitted(t, "EntityCommented", pEx("entityId", "e"), pEx("changedBy", "s"))
	cAdmitted(t, "BranchDeliveryChanged", pEx("branch", "ticket/x"), pEx("repository", "r"), pEx("step", "LIVE"), pEx("everywhere", "LIVE"))
	cAdmitted(t, "AgentRemoved", pEx("agentId", "a"))
	cAdmitted(t, "SCMRelease", pEx("repositoryName", "qits-qits"))
}

func TestAToggleCanBeWaitedFor(t *testing.T) {
	cAdmitted(t, "ToggleChanged", pEx("slug", "new-ui"), pEx("change", "RULES"), pEx("version", "3"), cHas("changedAt"))
	has(t, cRefused(t, "ToggleChanged", pEx("value", "true")), "Its fields: change, changedAt, slug, version.")
}

func TestEveryGroupIsChecked(t *testing.T) {
	s := pSel(t, "ReleaseRequestStepChanged", []selection.Condition{pEx("stepRunId", "11")}, []selection.Condition{pEx("stepRunId", "11"), pEx("repositoryName", "x")})
	has(t, ShippedCatalog().Refusal(*s), "'repositoryName'")
}

func TestAnEventTheCatalogDoesNotNameIsRefused(t *testing.T) {
	pEq(t, cRefused(t, "SomeoneElsesEvent", pEx("anything.at[].all", "x")),
		"'SomeoneElsesEvent' is not an event the platform publishes. A new event needs an entry in event-fields.json first.")
	cRefused(t, "SomethingElseEntirely")
	if r := cRefused(t, "X"); strings.Contains(r, "did you mean") {
		t.Fatal(r)
	}
	cAdmitted(t, "ReleaseRequestStepChanged")
	// qits-ci's run events went with it (qits-4063).
	for _, gone := range []string{"BuildStatusChanged", "BuildSuccessful", "BuildFailed"} {
		cRefused(t, gone, pEx("runId", "r"))
	}
}

func TestAMisspelledEventNamesTheClosestEvent(t *testing.T) {
	pEq(t, cRefused(t, "ReleaseReqeustChanged", pEx("releaseRequestQualifiedId", "x")),
		"'ReleaseReqeustChanged' is not an event the platform publishes; did you mean 'ReleaseRequestChanged'?"+
			" A new event needs an entry in event-fields.json first.")
}

func TestReleaseRequestChangedIsChecked(t *testing.T) {
	if r := cRefused(t, "ReleaseRequestChanged", pEx("qualifiedId", "qits-qits-rr-1")); !strings.HasPrefix(r,
		"ReleaseRequestChanged carries no field 'qualifiedId'; did you mean 'releaseRequestQualifiedId'?") {
		t.Fatal(r)
	}
	cAdmitted(t, "ReleaseRequestChanged", pEx("releaseRequestQualifiedId", "qits-qits-rr-1"))
	cAdmitted(t, "ReleaseRequestChanged", pEx("downstreamTechnicalComponents[]", "qits-ci"))
}

func TestDeploymentActivesNavigationIsAListOfObjects(t *testing.T) {
	cAdmitted(t, "DeploymentActive", pEx("navigation[].slot", "main"))
	cAdmitted(t, "TargetLeaseChanged", pEx("oomScope", "node"))
	has(t, cRefused(t, "DeploymentActive", pEx("endpoints[].upstreamport", "80")), "did you mean 'endpoints[].upstreamPort'?")
}

func TestPeerRegisteredIsChecked(t *testing.T) {
	cAdmitted(t, "PeerRegistered", pEx("kind", "NODE"), pEx("targetId", "t"))
	has(t, cRefused(t, "PeerRegistered", pEx("peerLabel", "x")), "did you mean 'peerName'?")
}

func TestNamedAgentStateChangedIsChecked(t *testing.T) {
	cAdmitted(t, "NamedAgentStateChanged", pEx("agentName", "ui-builder"), pEx("state", "IDLE"))
	cAdmitted(t, "NamedAgentStateChanged", pEx("projectId", "p"))
	cAdmitted(t, "NamedAgentStateChanged", cHas("commandId"))
	has(t, cRefused(t, "NamedAgentStateChanged", pEx("name", "ui-builder")), "did you mean 'state'?")
}

func TestEntityAssignedIsChecked(t *testing.T) {
	cAdmitted(t, "EntityAssigned", pEx("assignee", "a"))
	cAdmitted(t, "EntityAssigned", cHas("previousAssignee"))
	cAdmitted(t, "EntityAssigned", pEx("assigneeType", "AGENT"), cHas("assigneeId"))
	cAdmitted(t, "EntityAssigned", cHas("previousAssigneeType"), cHas("previousAssigneeId"))
	has(t, cRefused(t, "EntityAssigned", pEx("assigned", "x")), "did you mean 'assignee'?")
}

func TestErrorIssueOpenedIsChecked(t *testing.T) {
	cAdmitted(t, "ErrorIssueOpened", pEx("serviceName", "qits-edge"))
	cAdmitted(t, "ErrorIssueOpened", cHas("fingerprint"), cHas("traceId"))
	has(t, cRefused(t, "ErrorIssueOpened", pEx("service", "qits-edge")), "did you mean 'serviceName'?")
	cRefused(t, "ErrorIssueOpened", cHas("dismissedAt"))
}

func TestErrorIssueRegressedIsChecked(t *testing.T) {
	cAdmitted(t, "ErrorIssueRegressed", pEx("serviceName", "qits-edge"), pEx("regressions", "2"))
	cAdmitted(t, "ErrorIssueRegressed", cHas("dismissedAt"))
	cAdmitted(t, "ErrorIssueRegressed", pEx("occurrences", "10"))
	has(t, cRefused(t, "ErrorIssueRegressed", pEx("regression", "2")), "did you mean 'regressions'?")
}

func TestTheFieldsQits3214FoundMissingAreAdmitted(t *testing.T) {
	cAdmitted(t, "TargetLeaseChanged", cHas("projectId"))
	cAdmitted(t, "TargetLeaseChanged", pEx("projectId", "qits"), pEx("targetName", "w"))
	for _, d := range []string{"DeploymentQueued", "DeploymentStarted", "DeploymentActive", "DeploymentFailed"} {
		cAdmitted(t, d, pEx("projectId", "qits"))
	}
	cAdmitted(t, "EntityCommented", pEx("authorName", "developer"))
	cAdmitted(t, "EntityCommented", pEx("rootEntityId", "e"))
	cAdmitted(t, "SoftwareRelease", pEx("releaseRequestQualifiedId", "qits-qits-rr-1"))
	cAdmitted(t, "SoftwareRelease", pEx("deployHold", "true"))
	cAdmitted(t, "SCMRelease", pEx("deployHold", "true"))
}

func TestDeploymentSkippedIsAdmitted(t *testing.T) {
	cAdmitted(t, "DeploymentSkipped", pEx("applicationName", "qits-ci"), pEx("version", "1.1.0"))
	cAdmitted(t, "DeploymentSkipped", pEx("projectId", "qits"), cHas("detail"))
}

func TestTheEventsQits3226FoundUncataloguedAreAdmitted(t *testing.T) {
	cAdmitted(t, "EntityCreated", pEx("qualifiedId", "qits-1"), pEx("projectId", "qits"))
	cAdmitted(t, "EntityCreated", pEx("rootEntityId", "e"), pEx("changedByName", "developer"))
	cAdmitted(t, "ProcessRunChanged", pEx("runId", "r"), pEx("status", "SUCCEEDED"))
	cAdmitted(t, "ProcessRunChanged", pEx("dryRun", "true"), cHas("finishedAt"))
	cAdmitted(t, "ProcessRunStepChanged", pEx("stepId", "build"), pEx("kind", "k"))
	cAdmitted(t, "TargetDeleted", pEx("targetName", "w"))
	cAdmitted(t, "TargetDeleted", pEx("targetId", "t"))
	cAdmitted(t, "ApplicationRollbackRequested", pEx("applicationName", "qits-ci"), cHas("projectId"))
	cAdmitted(t, "EntityBlockChanged", pEx("blocked", "true"), pEx("neededBy[]", "x"))
	has(t, cRefused(t, "EntityBlockChanged", pEx("neededBy", "x")), "is a list")
	has(t, cRefused(t, "TargetDeleted", cHas("occurredAt")), "rides the envelope")
}

func TestARenamedTargetAndASuggestedConnectionAreAdmitted(t *testing.T) {
	cAdmitted(t, "TargetRenamed", pEx("targetId", "t"), pEx("targetName", "new"), pEx("previousName", "old"))
	has(t, cRefused(t, "TargetRenamed", cHas("eventId")), "rides the envelope")
	cAdmitted(t, "NodeDirectConnectionSuggested", pEx("suggestionId", "s"), pEx("callerId", "a"), pEx("callerName", "laptop"),
		pEx("calleeId", "b"), pEx("calleeName", "nas"), pEx("address", "192.0.2.7"), pEx("port", "27813"), cHas("roundTripMicros"))
	has(t, cRefused(t, "NodeDirectConnectionSuggested", cHas("caller")), "carries no field")
}

func TestAChangeOfTheNodesIsAdmitted(t *testing.T) {
	cAdmitted(t, "NodesChanged")
	cAdmitted(t, "NodesChanged", pEx("nodes[].changes[]", "joined"), pEx("nodes[].nodeId", "n"))
	has(t, cRefused(t, "NodesChanged", pEx("nodes[].changes", "joined")), "write 'nodes[].changes[]'")
	has(t, cRefused(t, "NodesChanged", pEx("nodes[].name", "laptop")), "carries no field 'nodes[].name'")

	// Both conditions have to hold for the same node.
	joined := one1(t, "NodesChanged", pEx("nodes[].nodeId", "n"), pEx("nodes[].changes[]", "joined"))
	for payload, want := range map[string]bool{
		`{"nodes":[{"changes":["report"],"nodeId":"m"},{"changes":["invitation","joined"],"nodeId":"n"}]}`: true,
		`{"nodes":[{"changes":["joined"],"nodeId":"m"},{"changes":["report"],"nodeId":"n"}]}`:              false,
	} {
		if got := selection.MatchesPayload(joined, selection.ParsePayload(payload)); got != want {
			t.Errorf("%s: %v", payload, got)
		}
	}
}

func TestANeedOutsideTheWorkItemsIsAdmitted(t *testing.T) {
	cAdmitted(t, "WorkNeedMet", pEx("kind", "RELEASE_REQUEST"), pEx("releaseRequest", "qprgs-rr-199"))
	cAdmitted(t, "WorkNeedMet", pEx("kind", "BRANCH"), pEx("neededProject", "qits"), pEx("repository", "r"), pEx("branch", "ticket/x"))
	cAdmitted(t, "WorkNeedMet", pEx("kind", "DATE"), cHas("at"))
}

func TestABrokenCatalogIsRefused(t *testing.T) {
	for _, raw := range []string{`not json`, `{"E":"x"}`, `{"E":{"a":3}}`, `{"E":{"a":[]}}`} {
		if _, err := ParseCatalog([]byte(raw)); err == nil {
			t.Errorf("%s was read", raw)
		}
	}
}

// --- LiveEventFieldsTest ---

var lNow = time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)

const lCap = 7 * 24 * time.Hour

func lCheck(t *testing.T, log RecentEvents, event string, group ...selection.Condition) string {
	t.Helper()
	return FieldRefusal(t.Context(), ShippedCatalog(), log, lCap, one1(t, event, group...), lNow, nil)
}

func TestAFieldTheCatalogueLacksIsAdmittedOnARecentPayloadCarryingIt(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "ReleaseRequestStepChanged", lNow.Add(-5*time.Minute), `{"repoId":"r","freshField":"x"}`)
	pEq(t, lCheck(t, log, "ReleaseRequestStepChanged", pEx("freshField", "x")), "")
	pEq(t, lCheck(t, log, "ReleaseRequestStepChanged", pEx("repoId", "r"), cHas("freshField")), "")
}

func TestTheWindowsWidenUntilAWitnessIsFound(t *testing.T) {
	log := &fakeRecent{}
	log.add("old", "ReleaseRequestStepChanged", lNow.Add(-72*time.Hour), `{"freshField":"x"}`)
	pEq(t, lCheck(t, log, "ReleaseRequestStepChanged", cHas("freshField")), "")
	pEq(t, log.askedAt, []time.Time{lNow.Add(-time.Hour), lNow.Add(-24 * time.Hour), lNow.Add(-lCap)})
}

func TestAPayloadOlderThanTheWindowWitnessesNothing(t *testing.T) {
	log := &fakeRecent{}
	log.add("ancient", "ReleaseRequestStepChanged", lNow.Add(-8*24*time.Hour), `{"freshField":"x"}`)
	if lCheck(t, log, "ReleaseRequestStepChanged", cHas("freshField")) == "" {
		t.Fatal()
	}
}

func TestAnUnwitnessedPathKeepsTheCataloguesRefusal(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "ReleaseRequestStepChanged", lNow.Add(-5*time.Minute), `{"repoId":"r"}`)
	s := one1(t, "ReleaseRequestStepChanged", pEx("repositoryName", "r"))
	pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), log, lCap, s, lNow, nil), ShippedCatalog().Refusal(s))
}

func TestTheRefusalNamesTheConditionStillWithoutAWitness(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "ReleaseRequestStepChanged", lNow.Add(-5*time.Minute), `{"freshField":"x"}`)
	r := lCheck(t, log, "ReleaseRequestStepChanged", cHas("freshField"), pEx("stat", "1"))
	has(t, r, "'stat'")
	has(t, r, "did you mean 'state'?")
}

func TestAnUncataloguedEventIsAdmittedWhenPublishedWithEverySelectedPath(t *testing.T) {
	log := &fakeRecent{}
	log.add("n1", "BrandNewEvent", lNow.Add(-5*time.Minute), `{"items":[{"name":"a"}],"kind":"k"}`)
	pEq(t, lCheck(t, log, "BrandNewEvent"), "")
	pEq(t, lCheck(t, log, "BrandNewEvent", pEx("items[].name", "a"), pEx("kind", "k")), "")
	has(t, lCheck(t, log, "BrandNewEvent", pEx("other", "a")), "not an event the platform publishes")
}

func TestAnUnpublishedUncataloguedEventIsRefusedAsBefore(t *testing.T) {
	s := one1(t, "ReleaseRequestStepChangd")
	r := FieldRefusal(t.Context(), ShippedCatalog(), &fakeRecent{}, lCap, s, lNow, nil)
	pEq(t, r, ShippedCatalog().Refusal(s))
	has(t, r, "did you mean 'ReleaseRequestStepChanged'?")
}

func TestThePathIsWalkedAsTheMatcherWalksIt(t *testing.T) {
	log := &fakeRecent{}
	log.add("n1", "BrandNewEvent", lNow.Add(-5*time.Minute), `{"items":[{"name":"a"}],"tags":["t"],"meta":{"by":"x"},"gone":null}`)
	pEq(t, lCheck(t, log, "BrandNewEvent", pEx("meta.by", "x")), "")
	pEq(t, lCheck(t, log, "BrandNewEvent", pEx("tags[]", "t")), "")
	pEq(t, lCheck(t, log, "BrandNewEvent", cHas("items")), "")
	for what, c := range map[string]selection.Condition{
		"exact never matches a list": pEx("items", "a"), "nor an object": pEx("meta", "a"),
		"a list needs []": pEx("items.name", "a"), "[] needs a list": pEx("meta[].by", "a"), "a null is no field": cHas("gone"),
	} {
		if lCheck(t, log, "BrandNewEvent", c) == "" {
			t.Error(what)
		}
	}
}

func TestAnUnreadableLogLeavesTheCataloguesRefusal(t *testing.T) {
	log := &fakeRecent{failure: errors.New("qits-events is down")}
	s := one1(t, "ReleaseRequestStepChanged", cHas("freshField"))
	pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), log, lCap, s, lNow, nil), ShippedCatalog().Refusal(s))
}

func TestNoLogIsTheCatalogueAlone(t *testing.T) {
	s := one1(t, "ReleaseRequestStepChanged", cHas("freshField"))
	pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), nil, lCap, s, lNow, nil), ShippedCatalog().Refusal(s))
	pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), nil, lCap, one1(t, "ReleaseRequestStepChanged", pEx("repoId", "r")), lNow, nil), "")
	// A zero window turns the live check off.
	log := &fakeRecent{}
	log.add("e1", "ReleaseRequestStepChanged", lNow.Add(-time.Minute), `{"freshField":"x"}`)
	pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), log, 0, s, lNow, nil), ShippedCatalog().Refusal(s))
}

func TestAnAdmittedSelectionNeverReadsTheLog(t *testing.T) {
	log := &fakeRecent{}
	pEq(t, lCheck(t, log, "ReleaseRequestStepChanged", pEx("repoId", "r")), "")
	if len(log.askedAt) != 0 {
		t.Fatal(log.askedAt)
	}
}

func TestTheWindowsAreCappedAtTheConfiguredOne(t *testing.T) {
	h, d := time.Hour, 24*time.Hour
	if !reflect.DeepEqual(windowsUpTo(lCap), []time.Duration{h, d, 7 * d}) ||
		!reflect.DeepEqual(windowsUpTo(6*h), []time.Duration{h, 6 * h}) ||
		!reflect.DeepEqual(windowsUpTo(30*d), []time.Duration{h, d, 7 * d, 30 * d}) {
		t.Fatal()
	}
}

// --- UnfollowedBranchesTest ---

func uRefused(t *testing.T, c selection.Condition) string {
	t.Helper()
	r := UnfollowedRefusal(one1(t, BranchDeliveryChanged, c))
	if r == "" {
		t.Fatalf("expected a refusal for %+v", c)
	}
	return r
}

func TestAMaintenanceBumpBranchIsRefused(t *testing.T) {
	r := uRefused(t, pEx("branch", "maintenance/automations/dependency-bump/x"))
	if !strings.HasPrefix(r, "BranchDeliveryChanged is never announced for 'maintenance/automations/dependency-bump/x':"+
		" the delivery ledger follows only") {
		t.Fatal(r)
	}
	has(t, r, "ReleaseRequestStateChanged")
	has(t, r, "'repoName=<repository> projectSlug=<project> state=FINALIZED' --when 'repoName=<repository> projectSlug=<project> state=REJECTED'")
	if strings.Contains(r, "branches[]") {
		t.Fatal(r)
	}
}

func TestMaintenanceBranchOnAReleaseRequestIsRefused(t *testing.T) {
	for _, c := range []selection.Condition{pEx("branches[]", "maintenance/automations/dependency-bump/x"),
		cPre("branches[]", "maintenance/"), cPre("branches[]", "maintenance")} {
		r := UnfollowedRefusal(one1(t, ReleaseRequestStateChanged, c))
		if !strings.HasPrefix(r, "No release request names a '"+c.Value+"' branch:") {
			t.Errorf("%+v: %q", c, r)
		}
		has(t, r, "qits release-request dependencies")
		has(t, r, "'repoName=<repository> projectSlug=<project> state=FINALIZED' --when 'repoName=<repository> projectSlug=<project> state=REJECTED'")
	}
	s := pSel(t, ReleaseRequestStateChanged, []selection.Condition{pEx("repoName", "x")}, []selection.Condition{cPre("branches[]", "maintenance/")})
	has(t, UnfollowedRefusal(*s), "No release request names a 'maintenance/'")
}

func TestReleaseRequestWaitsWithoutMaintenanceAreAdmitted(t *testing.T) {
	for _, s := range []selection.Selection{
		one1(t, ReleaseRequestStateChanged, pEx("branches[]", "ticket/qits-1")),
		one1(t, ReleaseRequestStateChanged, cPre("branches[]", "ticket/")),
		one1(t, ReleaseRequestStateChanged, pEx("repoName", "x"), pEx("state", "FINALIZED")),
	} {
		if r := UnfollowedRefusal(s); r != "" {
			t.Errorf("%+v: %s", s, r)
		}
	}
}

func TestUnfollowedBranchesAreRefused(t *testing.T) {
	for _, c := range []selection.Condition{pEx("branch", "release/x"), pEx("branch", "main"), pEx("branch", "refs/tags/v1"),
		pEx("branch", "2026.1108.163532"), cPre("branch", "maintenance/"), cPre("branch", "release/")} {
		uRefused(t, c)
	}
}

func TestFollowedBranchesAreAdmitted(t *testing.T) {
	for _, s := range []selection.Selection{
		one1(t, BranchDeliveryChanged, pEx("branch", "ticket/qits-1")),
		one1(t, BranchDeliveryChanged, pEx("branch", "feature/x")),
		one1(t, BranchDeliveryChanged, cPre("branch", "ticket/")),
		one1(t, BranchDeliveryChanged, cHas("branch")),
		one1(t, BranchDeliveryChanged, pEx("repository", "qits-qits")),
		one1(t, "SCMRelease", pEx("branch", "maintenance/x")),
	} {
		if r := UnfollowedRefusal(s); r != "" {
			t.Errorf("%+v: %s", s, r)
		}
	}
}

func TestARefusedBranchInASecondWhenGroupIsStillRefused(t *testing.T) {
	s := pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("repository", "qits-qits")}, []selection.Condition{pEx("branch", "main")})
	has(t, UnfollowedRefusal(*s), "'main'")
}
