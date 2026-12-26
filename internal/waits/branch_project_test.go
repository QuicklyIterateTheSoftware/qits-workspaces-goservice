package waits

// qits-5168: a branch wait on one project hears nothing of another project's repository of the same name.

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const sharedBranch = "ticket/qits-1"

// projectWait is an agent's wait on the branch until live, in the project qits.
func (e *env) projectWait(t *testing.T, repository string) store.AgentWait {
	t.Helper()
	d := must(BranchDeclaration(BranchPreset{Branch: sharedBranch, Repository: repository, ProjectSlug: "qits"}))(t)
	return must(e.s.Create(e.ctx(), e.agent("w-"+uuid.NewString()[:8]), d))(t)
}

// delivered is a step of the branch in the project's repository app.
func (e *env) delivered(t *testing.T, project, step string) {
	t.Helper()
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), uuid.NewString(), BranchDeliveryChanged, &now, fmt.Sprintf(
		`{"projectSlug":%q,"repository":"app","branch":%q,"step":%q,"everywhere":%q}`, project, sharedBranch, step, step)))(t)
}

func TestAnotherProjectsStepDoesNotEndABranchWait(t *testing.T) {
	e := newEnv(t)
	for _, end := range []string{"LIVE", "FAILED", "CONFLICTED"} {
		named, anywhere := e.projectWait(t, "app"), e.projectWait(t, "")
		for _, step := range []string{"FAILED", "CONFLICTED", "WITHDRAWN", "LIVE"} {
			e.delivered(t, "ledger", step)
		}
		for _, w := range []store.AgentWait{named, anywhere} {
			w = e.wait(w.ID)
			eq(t, w.State, apigen.AgentWaitStateOpen.String())
			eq(t, deref(w.SubjectState), "")
		}
		e.delivered(t, "qits", end)
		for _, w := range []store.AgentWait{named, anywhere} {
			w = e.wait(w.ID)
			eq(t, w.State, apigen.AgentWaitStateMatched.String())
			eq(t, deref(w.SubjectState), end)
		}
	}
}

func TestTheLookupOfABranchWaitReadsItsProject(t *testing.T) {
	e := newEnv(t)
	at := time.Now().Add(-time.Hour)
	in := func(project, step string) Delivery {
		return Delivery{Repository: "app", ProjectSlug: project, Step: step, ChangedAt: &at}
	}
	asked := sharedBranch + "@qits"
	// Every project's lookup reads the least advanced step of them all.
	e.resolver.answer(sharedBranch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{in("ledger", "LIVE"), in("qits", "JOINED")}}})
	e.resolver.answer(asked, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{in("qits", "JOINED")}}})
	for _, repository := range []string{"app", ""} {
		w := e.projectWait(t, repository)
		eq(t, w.State, apigen.AgentWaitStateOpen.String(), "live in another project only")
		eq(t, deref(w.SubjectState), "JOINED")
	}
	e.resolver.answer(sharedBranch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{in("ledger", "JOINED"), in("qits", "LIVE")}}})
	e.resolver.answer(asked, Resolved{Branch: &Branch{Everywhere: "LIVE", Deliveries: []Delivery{in("qits", "LIVE")}}})
	for _, repository := range []string{"app", ""} {
		eq(t, e.projectWait(t, repository).State, apigen.AgentWaitStateMatched.String(), "live here, whatever holds elsewhere")
	}
}

// Only a preset wait read at everywhere is asked for in its project: a slug that a hand-written selection
// names was never checked, and qits-release refuses one it does not know.
func TestOnlyEverywhereIsAskedForInOneProject(t *testing.T) {
	e := newEnv(t)
	e.projectWait(t, "app")
	sel := must(BranchDeclaration(BranchPreset{Branch: sharedBranch, ProjectSlug: "nobody"}))(t).Selection
	must(e.s.Create(e.ctx(), e.agent("w-raw"), Declaration{Selection: sel}))(t)
	eq(t, len(e.resolver.lookupsOf(sharedBranch)), 2)
	e.projectWait(t, "")
	eq(t, len(e.resolver.lookupsOf(sharedBranch)), 2)
	eq(t, len(e.resolver.lookupsOf(sharedBranch+"@qits")), 1)
}

func TestTheLookBackOfABranchWaitReadsItsProject(t *testing.T) {
	e := newEnv(t)
	live := func(id, project string, ago time.Duration) {
		e.recent.add(id, BranchDeliveryChanged, time.Now().Add(-ago), fmt.Sprintf(
			`{"projectSlug":%q,"repository":"app","branch":%q,"step":"LIVE","everywhere":"LIVE"}`, project, sharedBranch))
	}
	live("theirs", "ledger", time.Minute)
	eq(t, e.projectWait(t, "app").State, apigen.AgentWaitStateOpen.String())
	live("ours", "qits", 2*time.Minute)
	eq(t, deref(e.projectWait(t, "app").MatchedEventID), "ours")
}

func TestAJoinInAnotherProjectIsNotToldToABranchWait(t *testing.T) {
	e := newEnv(t)
	in := func(project, request string) Delivery {
		return Delivery{Repository: joinRepo, ProjectSlug: project, Step: "JOINED", QualifiedID: request}
	}
	rows := []Delivery{in("ledger", joinRequest), in("qits", "qits-ci-service-rr-9")}
	e.resolver.answer(sharedBranch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: rows}})
	e.resolver.answer(sharedBranch+"@qits", Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: rows[1:]}})
	w := e.projectWait(t, "")
	e.add(t, "theirs", "ticket/qits-99", joinRequest, otherAdder)
	eq(t, e.pending(*w.AgentID), "")
	e.add(t, "ours", "ticket/qits-98", "qits-ci-service-rr-9", otherAdder)
	contains(t, e.pending(*w.AgentID), "ticket/qits-98 joined qits-ci-service-rr-9")
}

// A wait names the project of what it is on (qits-5418), which may be another than its holder's.
func TestAWaitNamesTheProjectOfItsSubject(t *testing.T) {
	e := newEnv(t)
	at := time.Now().Add(-time.Hour)
	project := func(id uuid.UUID) string {
		t.Helper()
		w := e.wait(id)
		eq(t, deref(heldView(w).SubjectProjectSlug), deref(w.SubjectProjectSlug))
		return deref(w.SubjectProjectSlug)
	}
	const request = "ledger-app-rr-1"
	sel := must(ReleaseRequestDeclaration(request))(t)
	w := must(e.s.Create(e.ctx(), e.agent("w-request"), sel))(t)
	eq(t, project(w.ID), "", "not looked up yet")
	e.resolver.answer(request, Resolved{SubjectQualifiedID: request, ProjectSlug: "ledger", State: "PENDING", StateAt: &at})
	e.s.resolveSubject(e.ctx(), w.ID, time.Now())
	eq(t, project(w.ID), "ledger")
	e.resolver.answer(request, Resolved{SubjectQualifiedID: request, State: "PENDING", StateAt: &at})
	e.s.resolveSubject(e.ctx(), w.ID, time.Now().Add(time.Hour))
	eq(t, project(w.ID), "ledger", "an answer without it keeps the one known")

	in := func(projects ...string) Resolved {
		b := &Branch{Everywhere: "JOINED"}
		for _, p := range projects {
			b.Deliveries = append(b.Deliveries, Delivery{Repository: "app-" + p, ProjectSlug: p, Step: "JOINED", ChangedAt: &at})
		}
		return Resolved{Branch: b}
	}
	e.resolver.answer(sharedBranch+"@qits", in("qits"))
	eq(t, project(e.projectWait(t, "").ID), "qits", "the project that the selection names")
	b := must(e.s.Create(e.ctx(), e.agent("w-branch"), must(BranchDeclaration(BranchPreset{Branch: sharedBranch}))(t)))(t)
	for i, c := range []struct {
		in   []string
		want string
	}{{[]string{"ledger", "ledger"}, "ledger"}, {[]string{"ledger", "qits"}, ""}, {[]string{"ledger", ""}, ""}, {nil, ""}} {
		e.resolver.answer(sharedBranch, in(c.in...))
		e.s.resolveSubject(e.ctx(), b.ID, time.Now().Add(time.Duration(i+1)*time.Hour))
		eq(t, project(b.ID), c.want, fmt.Sprint(c.in))
	}
}
