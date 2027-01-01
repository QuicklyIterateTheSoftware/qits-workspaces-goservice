package waits

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
)

// qits-4928: the ids qits-release stops to send in its events. No new wait may name one, whatever the
// events carry; a wait stored before fires as long as they are sent.

const goesAway = "' is an internal id that goes away, so a wait may not name it any more. "

// retiredFields are the fields and what their refusal says to name instead.
var retiredFields = map[string]map[string]string{
	"ApprovalRequirementChanged": {
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repoId":           "Name 'repoName' and 'projectId' instead, for example repoName=qits-ci-service projectId=qits.",
	},
	"BranchDeliveryChanged": {
		"previousRequestId": "Name 'previousQualifiedId' instead, for example previousQualifiedId=qits-ci-service-rr-12.",
		"projectId":         "Name 'projectSlug' instead, for example projectSlug=qits.",
		"repoId":            "Name 'repository' and 'projectSlug' instead, for example repository=qits-ci-service projectSlug=qits.",
		"requestId":         "Name 'qualifiedId' instead, for example qualifiedId=qits-ci-service-rr-12.",
	},
	"ReleaseRequestAutomationChanged": {
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
	},
	"ReleaseRequestChanged": {
		"projectId":        "Name 'projectSlug' instead, for example projectSlug=qits.",
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repoId":           "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
	},
	"ReleaseRequestPhaseEnded": {
		"projectId": "Name 'projectSlug' instead, for example projectSlug=qits.",
	},
	"ReleaseRequestSourceMoved": {
		"fromRequestId": "Name 'fromQualifiedId' instead, for example fromQualifiedId=qits-ci-service-rr-12.",
		"projectId":     "Name 'projectSlug' instead, for example projectSlug=qits.",
		"repoId":        "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
		"toRequestId":   "Name 'toQualifiedId' instead, for example toQualifiedId=qits-ci-service-rr-12.",
	},
	"ReleaseRequestStalled": {
		"projectId":        "Name 'projectSlug' instead, for example projectSlug=qits.",
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repoId":           "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
	},
	"ReleaseRequestStateChanged": {
		"projectId":        "Name 'projectSlug' instead, for example projectSlug=qits.",
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repoId":           "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
	},
	"ReleaseRequestStepChanged": {
		"projectId":        "Name 'projectSlug' instead, for example projectSlug=qits.",
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repoId":           "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
		"targetId":         "Name 'targetName' instead, for example targetName=workstation.",
	},
	"ReleaseRequestThreadCommented": {
		"projectId": "Name 'projectSlug' instead, for example projectSlug=qits.",
		"repoId":    "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
		"requestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
	},
	"ReleaseRequestThreadResolved": {
		"projectId": "Name 'projectSlug' instead, for example projectSlug=qits.",
		"repoId":    "Name 'repoName' and 'projectSlug' instead, for example repoName=qits-ci-service projectSlug=qits.",
		"requestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
	},
	"SCMRelease": {
		"releaseRequestId": "Name 'releaseRequestQualifiedId' instead, for example releaseRequestQualifiedId=qits-ci-service-rr-12.",
		"repository":       "Name 'repositoryName' and 'projectId' instead, for example repositoryName=qits-ci-service projectId=qits.",
	},
	"SoftwareRelease": {
		"repository": "Name 'repoName' and 'projectId' instead, for example repoName=qits-ci-service projectId=qits.",
	},
}

func TestARetiredFieldIsRefusedThoughEventsCarryIt(t *testing.T) {
	for event, fields := range retiredFields {
		eqList(t, slices.Sorted(maps.Keys(ShippedCatalog().events[event].retired)), slices.Sorted(maps.Keys(fields)))
		for field, instead := range fields {
			e := newEnv(t)
			e.s.Settings.FieldWitnessWindow = 7 * 24 * time.Hour
			e.recent.add("e-1", event, time.Now().Add(-time.Minute), fmt.Sprintf(`{%q:"x","freshField":"y"}`, field))
			want := "Invalid selection: " + event + "'s '" + field + goesAway + instead
			for _, body := range []string{
				`[[{"path":%q,"op":"exact","value":"x"}]]`,
				`[[{"path":%q,"op":"exists"}]]`,
				`[[{"path":%q,"op":"absent"}]]`,
				`[[{"path":"freshField","op":"exact","value":"y"}],[{"path":"freshField","op":"exact","value":"y"},{"path":%q,"op":"prefix","value":"x"}]]`,
			} {
				_, err := e.s.declaration(e.ctx(), createBody{Selection: []byte(fmt.Sprintf(`{"event":%q,"when":`+body+`}`, event, field))})
				eq(t, status(err), http.StatusBadRequest)
				eq(t, err.Error(), want)
			}
		}
	}
	for event := range ShippedCatalog().events {
		if len(ShippedCatalog().events[event].retired) > 0 && retiredFields[event] == nil {
			t.Errorf("%s has retired fields that no test names", event)
		}
	}
}

func TestTheFieldsThatStayAreAdmitted(t *testing.T) {
	cAdmitted(t, "ApprovalRequirementChanged", pEx("projectId", "qits"), pEx("releaseRequestQualifiedId", "x-rr-1"))
	cAdmitted(t, "SCMRelease", pEx("projectId", "qits"), pEx("repositoryName", "x"), pEx("releaseRequestQualifiedId", "x-rr-1"))
	cAdmitted(t, "SoftwareRelease", pEx("projectId", "qits"), pEx("repoId", "r"), pEx("repoName", "x"))
	cAdmitted(t, BranchDeliveryChanged, pEx("projectSlug", "qits"), pEx("repository", "x"), pEx("qualifiedId", "x-rr-2"), pEx("previousQualifiedId", "x-rr-1"))
}

// The hint for a name nobody has never leads to a retired field.
func TestAMisspelledRetiredFieldIsAnsweredWithWhatToNameInstead(t *testing.T) {
	has(t, cRefused(t, BranchDeliveryChanged, pEx("repositoryId", "x")), "did you mean 'repository'?")
	r := cRefused(t, BranchDeliveryChanged, pEx("requestid", "x"))
	has(t, r, "carries no field 'requestid'. Name 'qualifiedId' instead, for example qualifiedId=qits-ci-service-rr-12. Its fields: ")
}

// Declared before the deploy, a wait on a retired field is read, listed and fired by the event that
// carries it, for every holder.
func TestAWaitStoredOnARetiredFieldStillFires(t *testing.T) {
	e := newEnv(t)
	for event, fields := range retiredFields {
		for field := range fields {
			sel := pSel(t, event, []selection.Condition{pEx(field, "id-1")})
			agent := e.agent("w-" + event + field)
			project := uuid.New()
			agents := must(e.s.Create(e.ctx(), agent, decl("", sel, nil)))(t)
			desks := must(e.s.CreateForDesk(e.ctx(), of(project), decl("", sel, nil), ""))(t)
			contains(t, string(ViewOf(agents).Selection), field)
			now := time.Now()
			must(e.s.OnEvent(e.ctx(), uuid.NewString(), event, &now, fmt.Sprintf(`{%q:"another"}`, field)))(t)
			eq(t, e.wait(agents.ID).State, apigen.AgentWaitStateOpen.String(), event+"."+field)
			must(e.s.OnEvent(e.ctx(), uuid.NewString(), event, &now, fmt.Sprintf(`{%q:"id-1"}`, field)))(t)
			eq(t, e.wait(agents.ID).State, apigen.AgentWaitStateMatched.String(), event+"."+field)
			eq(t, e.wait(desks.ID).State, apigen.AgentWaitStateMatched.String(), event+"."+field)
		}
	}
}

// A preset wait as older versions stored it for a request named by its uuid: found by its lookup and by
// its event, and told with its outcome.
func TestAPresetStoredOnARequestsUUIDStillFires(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-old")
	d := rrPreset(t)
	for _, g := range d.Selection.When {
		g[0] = pEx("releaseRequestId", joinRequestID)
	}
	e.resolver.answer(joinRequestID, Resolved{SubjectQualifiedID: presetRR, State: "PENDING"})
	w := must(e.s.Create(e.ctx(), id, d))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(w.SubjectQualifiedID), presetRR)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "o-1", ReleaseRequestStateChanged, &now,
		`{"releaseRequestId":"`+joinRequestID+`","releaseRequestQualifiedId":"`+presetRR+`","state":"FAILED"}`))(t)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id), "Wait closed: "+presetRR+" is FAILED: ")
}

// Every selection a preset composes names catalogued fields only, so none that goes away.
func TestThePresetsNameNoRetiredField(t *testing.T) {
	ds := []Declaration{rrPreset(t), must(MembershipDeclaration("ticket/qits-1", "r", "qits"))(t), ThreadDeclaration("t-1", presetRR)}
	for _, until := range []string{UntilJoined, UntilReleased, UntilLive, UntilFailed} {
		for _, repository := range []string{"", "r"} {
			for _, project := range []string{"", "qits"} {
				ds = append(ds, must(BranchDeclaration(BranchPreset{Branch: "ticket/qits-1", Repository: repository, ProjectSlug: project, Until: until}))(t))
			}
		}
	}
	for _, d := range ds {
		if r := ShippedCatalog().Refusal(*d.Selection); r != "" {
			t.Errorf("%s: %s", *d.Label, r)
		}
	}
}

func TestABrokenRetiredListIsRefused(t *testing.T) {
	const events = `{"events":{"E":{"a":"scalar"}},"retired":`
	if _, err := ParseCatalog([]byte(events + `{"E":{"b":["a=1"]}}}`)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`3`, `{"X":{"b":["a=1"]}}`, `{"E":{"a":["a=1"]}}`, `{"E":{"b":[]}}`, `{"E":{"b":["c=1"]}}`, `{"E":{"b":["a"]}}`} {
		if _, err := ParseCatalog([]byte(events + raw + `}`)); err == nil {
			t.Errorf("%s was read", raw)
		}
	}
}

// An event that is sent no more is refused with what to do instead, also while qits-events still
// keeps some that were sent before (qits-5566).
func TestAnEventThatIsSentNoMoreIsRefused(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "AgentUsageRecorded", lNow.Add(-5*time.Minute), `{"model":"m"}`)
	want := "'AgentUsageRecorded' is not sent any more. What an agent used is summed up:" +
		" GET /workspaces/api/agents/{id}/usage. To wait for the end of an agent's turn, name AgentActivityChanged."
	pEq(t, lCheck(t, log, "AgentUsageRecorded"), want)
	pEq(t, lCheck(t, log, "AgentUsageRecorded", pEx("model", "m")), want)
	for name := range ShippedCatalog().unsent {
		if ShippedCatalog().Knows(name) {
			t.Errorf("%s is both catalogued and sent no more", name)
		}
	}
}

// qits-5566: what is no event any more, though qits-events still keeps some of them.
func TestTheEventsQits5566EndedAreRefused(t *testing.T) {
	for event, instead := range map[string]string{
		"ProcessRunStepChanged":         "name ProcessRunChanged with its runId and status.",
		"ReleaseRequestCheckoutChanged": "ReleaseRequestPhaseEnded, or for the request with ReleaseRequestStateChanged.",
		"TargetUsageChanged":            "qits targets usage.",
	} {
		log := &fakeRecent{}
		log.add("e1", event, lNow.Add(-5*time.Minute), `{"state":"x"}`)
		for _, r := range []string{lCheck(t, log, event), lCheck(t, log, event, pEx("state", "x"))} {
			has(t, r, "'"+event+"' is not sent any more. ")
			has(t, r, instead)
		}
	}
}

// qits-5603: the events that only the open pages read. Each refusal says what to use instead.
func TestTheEventsThatOnlyThePagesReadAreRefused(t *testing.T) {
	for event, instead := range map[string]string{
		"AgentCleanupDeferred":   "AgentRemoved",
		"AgentStopped":           "EntityBlockChanged",
		"AgentWaitChanged":       "BranchDeliveryChanged",
		"AgentWaitOpened":        "AgentWaitClosed",
		"DeploymentQueued":       "DeploymentSkipped",
		"DeploymentStarted":      "DeploymentActive",
		"EnvironmentChanged":     "qits deployments environments",
		"EnvironmentCreated":     "qits deployments environments",
		"EnvironmentDeleted":     "qits deployments environments",
		"NamedAgentStateChanged": "AgentActivityChanged",
		"ProjectAgentWaitClosed": "qits wait list",
		"ProjectAgentWaitNotice": "qits wait list",
		"RefinementRoomChanged":  "EntityTransitioned",
		"WorkspaceStopped":       "WorkspaceRemoved",
	} {
		log := &fakeRecent{}
		log.add("e1", event, lNow.Add(-5*time.Minute), `{"projectId":"qits"}`)
		for _, r := range []string{lCheck(t, log, event), lCheck(t, log, event, pEx("projectId", "qits"))} {
			has(t, r, "'"+event+"' is not sent any more. ")
			has(t, r, instead)
		}
		// What it names instead can be waited for.
		if strings.HasPrefix(instead, "qits ") {
			continue
		}
		if !ShippedCatalog().Knows(instead) {
			t.Errorf("%s names %s, which nobody can wait for", event, instead)
		}
	}
}

// nodes-104: only the open pages read it. The refusal names events that can be waited for.
func TestAWaitOnNodesChangedIsRefused(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "NodesChanged", lNow.Add(-5*time.Minute), `{"nodes":[{"changes":["report"],"nodeId":"n"}]}`)
	want := "'NodesChanged' is not sent any more. How the nodes are is read: qits nodes list." +
		" For a target that is renamed or deleted, name TargetRenamed or TargetDeleted."
	pEq(t, lCheck(t, log, "NodesChanged"), want)
	pEq(t, lCheck(t, log, "NodesChanged", pEx("nodes[].nodeId", "n")), want)
	for _, instead := range []string{"TargetRenamed", "TargetDeleted"} {
		if !ShippedCatalog().Knows(instead) {
			t.Errorf("nobody can wait for %s", instead)
		}
	}
}

// qits-6096: legacy UI Builder pitches are retired in favour of the element picker and F7 pitch workflow.
func TestAWaitOnPitchChangedIsRefused(t *testing.T) {
	log := &fakeRecent{}
	log.add("e1", "PitchChanged", lNow.Add(-5*time.Minute), `{"pitchId":"p","projectId":"qits"}`)
	want := "'PitchChanged' is not sent any more. Legacy UI Builder pitches are retired (qits-6096)" +
		" in favour of the unified element-picker and F7 pitch workflow (qits agents images list / qits agents images pitch)." +
		" To wait for an agent's turn, name AgentActivityChanged."
	pEq(t, lCheck(t, log, "PitchChanged"), want)
	pEq(t, lCheck(t, log, "PitchChanged", pEx("pitchId", "p")), want)
	if !ShippedCatalog().Knows("AgentActivityChanged") {
		t.Error("nobody can wait for AgentActivityChanged")
	}
}

// The end of a turn can still be waited for, by its state or by any; only its begin is sent no more (qits-5603).
func TestOnlyTheBeginOfATurnIsRefused(t *testing.T) {
	check := func(activity string, when ...selection.Condition) string {
		log := &fakeRecent{}
		log.add("e1", "AgentActivityChanged", lNow.Add(-5*time.Minute), `{"agentId":"a","activity":"`+activity+`"}`)
		return lCheck(t, log, "AgentActivityChanged", when...)
	}
	pEq(t, check("BUSY"), "")
	pEq(t, check("BUSY", pEx("agentId", "a")), "")
	for _, activity := range []string{"IDLE", "WAITING", "ENDED"} {
		pEq(t, check(activity, pEx("agentId", "a"), pEx("activity", activity)), "")
	}
	r := check("BUSY", pEx("agentId", "a"), pEx("activity", "BUSY"))
	has(t, r, "AgentActivityChanged is not sent with activity=BUSY any more. ")
	has(t, r, "activity=IDLE, activity=WAITING and activity=ENDED stay")
}

func TestAStateThatIsSentNoMoreIsRefused(t *testing.T) {
	for event, states := range map[string]map[string]bool{ // true: refused
		"ReleaseRequestAutomationChanged": {"RUNNING": true, "SUPERSEDED": true, "WAITING": true, "DEFERRED": true, "NOT_APPLICABLE": true,
			"REQUESTED": true, "FRESH": false, "COMMITTED": false, "FAILED": false},
		"TargetLeaseChanged": {"QUEUED": true, "GRANTED": true, "RUNNING": true, "ENDING": true, "EXITED": false, "FAILED": false, "ENDED": false},
	} {
		for state, refused := range states {
			log := &fakeRecent{}
			log.add("e1", event, lNow.Add(-5*time.Minute), fmt.Sprintf(`{"state":%q}`, state))
			r := lCheck(t, log, event, pEx("state", state))
			if !refused {
				pEq(t, r, "")
				continue
			}
			has(t, r, event+" is not sent with state="+state+" any more. ")
			has(t, r, "state=FAILED")
			has(t, r, "each in a group (--when) of its own.")
			// A good group beside it does not help: the other one would never match.
			two := pSel(t, event, []selection.Condition{pEx("state", "FAILED")}, []selection.Condition{pEx("state", state)})
			pEq(t, FieldRefusal(t.Context(), ShippedCatalog(), log, lCap, *two, lNow, nil), r)
		}
	}
}
