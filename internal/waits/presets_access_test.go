package waits_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// qits-3651: the create door declares a branch wait from {branch, repository, until} and a
// release request wait from {releaseRequest}, for every holder.

func conditions(t *testing.T, r answer) []string {
	t.Helper()
	var out []string
	for _, g := range r.json(t)["selection"].(map[string]any)["when"].([]any) {
		var cs []string
		for _, c := range g.([]any) {
			m := c.(map[string]any)
			cs = append(cs, m["path"].(string)+"="+m["value"].(string))
		}
		out = append(out, strings.Join(cs, " "))
	}
	return out
}

func TestTheAgentDeclaresABranchWaitByItsBranch(t *testing.T) {
	a := agentFixture(t)
	me := a.as(t, a.subject, "qits:agent")
	r := a.do(t, http.MethodPost, a.waits(), me, map[string]any{"branch": "ticket/qits-1", "repository": "qits-ci-service",
		"until": "live", "timeout": "PT3H"})
	want(t, r, 201)
	b := r.json(t)
	if b["label"] != "branch ticket/qits-1 live in qits-ci-service" || b["subjectKind"] != "BRANCH" ||
		b["subjectRef"] != "ticket/qits-1" || b["state"] != "OPEN" {
		t.Fatalf("%s", r.body)
	}
	if got := conditions(t, r); len(got) != 4 || got[0] != "branch=ticket/qits-1 repository=qits-ci-service step=LIVE" ||
		got[3] != "branch=ticket/qits-1 repository=qits-ci-service step=WITHDRAWN" {
		t.Fatalf("%v", got)
	}
	// The body's label wins over the preset's.
	r = a.do(t, http.MethodPost, a.waits(), me, map[string]any{"branch": "ticket/qits-1", "until": "released", "label": "mine"})
	want(t, r, 201)
	if r.json(t)["label"] != "mine" || conditions(t, r)[0] != "branch=ticket/qits-1 everywhere=RELEASED" {
		t.Fatalf("%s", r.body)
	}
}

func TestTheDeskDeclaresAReleaseRequestWaitByTheRequest(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	r := s.do(t, http.MethodPost, deskWaits(project), asDesk(t, s, project), map[string]any{"releaseRequest": "qits-ci-service-rr-12"})
	want(t, r, 201)
	b := r.json(t)
	if b["label"] != "release request qits-ci-service-rr-12 to end" || b["subjectKind"] != "RELEASE_REQUEST" {
		t.Fatalf("%s", r.body)
	}
	targets := b["targetStates"].([]any)
	if len(targets) != 4 || targets[0] != "FINALIZED" || targets[1] != "REJECTED" || targets[2] != "CONFLICTED" ||
		targets[3] != "FAILED" {
		t.Fatalf("%s", r.body)
	}
}

func TestAProjectAgentsBranchWaitIsHeldForTheItemItsBranchNames(t *testing.T) {
	s := startAPI(t)
	project := uuid.NewString()
	ticket := waits.WorkItem{ID: uuid.NewString(), QualifiedID: "qits-3651", Archetype: "TICKET", ProjectID: project}
	s.items.add(ticket)
	me := asProjectAgent(t, s, developer, project)
	r := s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"branch": "ticket/qits-3651",
		"repository": "qits-workspaces-goservice", "until": "live"})
	want(t, r, 201)
	if b := r.json(t); b["work"] != "qits-3651" || b["label"] != "branch ticket/qits-3651 live in qits-workspaces-goservice" {
		t.Fatalf("%s", r.body)
	}
	// A branch that names no item still needs `work`.
	r = s.do(t, http.MethodPost, projectAgentWaits, me, map[string]any{"branch": "feature/x", "until": "live"})
	want(t, r, 400)
	if r.message(t) != "a project agent's wait names its work item: work" {
		t.Errorf("%s", r.body)
	}
}

func TestAPresetIsRefusedWithTheReason(t *testing.T) {
	a := agentFixture(t)
	me := a.as(t, a.subject, "qits:agent")
	for _, c := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"branch": "ticket/qits-1", "releaseRequest": "x-rr-1"},
			"A wait is on a branch or on a release request, not both: give `branch` or `releaseRequest`."},
		{map[string]any{"releaseRequest": "x-rr-1", "selection": sel("ReleaseRequestStateChanged", "state", "exact", "FAILED")},
			"`branch` and `releaseRequest` compose the selection themselves; give them or `selection`, not both."},
		{map[string]any{"repository": "r", "timeout": "PT1H"}, "`repository` and `until` belong to a branch wait; name its `branch`."},
		{map[string]any{"branch": "ticket/qits-1", "until": "soon"}, "until must be joined, released, live or failed, not 'soon'."},
		{map[string]any{"releaseRequest": "12"}, "'12' is neither a release request's id (qits-ci-service-rr-12) nor a" +
			" whole uuid. A wait matches it exactly, so the start of a uuid is not enough; `qits release-request list`" +
			" shows the ids."},
		{map[string]any{"branch": "ticket/qits-1", "timeout": "P2D"}, "A timeout may be at most PT24H"},
	} {
		r := a.do(t, http.MethodPost, a.waits(), me, c.body)
		want(t, r, 400)
		contains(t, r.message(t), c.want)
	}
	r := a.do(t, http.MethodPost, a.waits(), me, map[string]any{"branch": map[string]any{"name": "x"}})
	want(t, r, 400)
}
