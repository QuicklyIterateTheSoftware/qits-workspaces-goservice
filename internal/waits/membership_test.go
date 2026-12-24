package waits

// qits-3636: an agent's branch in a release request carries its own outcome
// wait, declared from the add's JOINED.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

type memberItems struct {
	mu    sync.Mutex
	items map[string]WorkItem
}

func (f *memberItems) FindWorkItem(_ context.Context, ref string) (WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.items[ref]
	return i, ok, nil
}

// memberEnv is an env whose qits-projects knows one ticket, qits-2573, of
// project.
func memberEnv(t *testing.T) (*env, uuid.UUID, item) {
	e := newEnv(t)
	project, it := uuid.New(), newItem("2573")
	e.s.WorkItems = &memberItems{items: map[string]WorkItem{it.qid: {ID: it.id.String(), QualifiedID: it.qid,
		Archetype: "TICKET", ProjectID: project.String(), ProjectSlug: "qits"}}}
	return e, project, it
}

const memberRepoID = "00000000-0000-4000-8000-0000000000aa"

// step is a BranchDeliveryChanged of the branch in qits-ci-service, now.
func (e *env) step(t *testing.T, branch, step, addedBy string) int {
	t.Helper()
	payload := fmt.Sprintf(`{"projectSlug":"qits","repoId":%q,"repository":"qits-ci-service","branch":%q,"step":%q`,
		memberRepoID, branch, step)
	if addedBy != "" {
		payload += fmt.Sprintf(`,"addedBy":%q`, addedBy)
	}
	now := time.Now()
	return must(e.s.OnEvent(e.ctx(), uuid.NewString(), BranchDeliveryChanged, &now, payload+"}"))(t)
}

func (e *env) projectAgentWaits(t *testing.T, project uuid.UUID, it item, state *string) []store.AgentWait {
	return must(e.s.ListForProjectAgent(e.ctx(), paSubject, project, &workids.Ref{QualifiedID: it.qid}, state))(t)
}

func TestAProjectAgentsJoinDeclaresItsBranchWait(t *testing.T) {
	e, project, it := memberEnv(t)
	if !e.s.Selects(e.ctx(), BranchDeliveryChanged) || !e.s.Selects(e.ctx(), EntityTransitioned) {
		t.Fatal("taken with no wait open: an add declares one")
	}
	e.step(t, "ticket/qits-2573", "JOINED", paSubject)

	open := e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))
	eq(t, len(open), 1)
	w := open[0]
	eq(t, w.Label, "branch ticket/qits-2573 live in qits-ci-service")
	eq(t, deref(w.SubjectKind), apigen.WaitSubjectKindBranch.String())
	eq(t, deref(w.SubjectRef), "ticket/qits-2573")
	eq(t, deref(w.WorkQualifiedID), it.qid)
	eq(t, deref(w.ProjectSlug), "qits")
	eq(t, w.ExpiresAt.Sub(w.CreatedAt), MaxTimeout)
	d := must(MembershipDeclaration("ticket/qits-2573", "qits-ci-service", "qits", ""))(t)
	eq(t, *w.Selection, d.Selection.JSON())
	eq(t, deref(w.Preset), PresetBranch)
	eq(t, deref(e.reporter.last(t, it.id.String()).WaitingOn), w.Label)
}

func TestAWorkspaceAgentsJoinDeclaresItsBranchWait(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-9")
	e.step(t, "ticket/qits-9", "JOINED", deref(e.row(agent).CommissionedTokenSubject))

	open := must(e.s.List(e.ctx(), agent, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)
	eq(t, len(open), 1)
	eq(t, open[0].Label, "branch ticket/qits-9 live in qits-ci-service")
	eq(t, deref(open[0].SubjectKind), apigen.WaitSubjectKindBranch.String())
}

func TestAMoveOrAHandOnKeepsTheOneWaitAndASecondJoinAddsNone(t *testing.T) {
	e, project, it := memberEnv(t)
	e.step(t, "ticket/qits-2573", "JOINED", paSubject)
	e.step(t, "ticket/qits-2573", "MOVED", "")         // a move, or the hand-on after a failed release
	e.step(t, "ticket/qits-2573", "JOINED", "")        // a refold
	e.step(t, "ticket/qits-2573", "JOINED", paSubject) // asked again
	e.step(t, "ticket/qits-2573", "RELEASED", "")      // progress, not the outcome of a deployable

	all := e.projectAgentWaits(t, project, it, nil)
	eq(t, len(all), 1, "one wait, never a second")
	eq(t, all[0].State, apigen.AgentWaitStateOpen.String())

	e.step(t, "ticket/qits-2573", "LIVE", "")
	eq(t, e.wait(all[0].ID).State, apigen.AgentWaitStateMatched.String())
	p := payloadOf[projectAgentWaitClosed](t, e.bus.of(NameProjectAgentWaitClosed, all[0].ID)[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(p.Outcome), "LIVE")
}

func TestAHandDeclaredBranchWaitIsTheMembershipWait(t *testing.T) {
	e, project, it := memberEnv(t)
	by := must(MembershipDeclaration("ticket/qits-2573", "qits-ci-service", "", ""))(t)
	must(e.paCreate(project, it, by))(t)
	e.step(t, "ticket/qits-2573", "JOINED", paSubject)
	eq(t, len(e.projectAgentWaits(t, project, it, nil)), 1, "the hand-declared one already covers it")

	// Another repository is another membership.
	payload := fmt.Sprintf(`{"projectSlug":"qits","repository":"qits-ci-frontend","branch":"ticket/qits-2573","step":"JOINED","addedBy":%q}`, paSubject)
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "e-2", BranchDeliveryChanged, &now, payload))(t)
	eq(t, len(e.projectAgentWaits(t, project, it, nil)), 2)
}

func TestTheOutcomeClosesTheWait(t *testing.T) {
	for _, outcome := range []string{"FAILED", "CONFLICTED", "WITHDRAWN"} {
		t.Run(outcome, func(t *testing.T) {
			e, project, it := memberEnv(t)
			e.step(t, "ticket/qits-2573", "JOINED", paSubject)
			w := e.projectAgentWaits(t, project, it, nil)[0]
			e.step(t, "ticket/qits-2573", outcome, "")
			eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
			// The close says which outcome it was (qits-3651).
			p := payloadOf[projectAgentWaitClosed](t, e.bus.of(NameProjectAgentWaitClosed, w.ID)[0].Payload)
			eq(t, deref(p.Outcome), outcome)
		})
	}
}

// qits-5074: a branch may join in another project than its agent's. qits-release here answers a
// read that names a project with that project's rows only.
func TestAJoinInAnotherProjectHoldsItsWaitUntilTheOutcome(t *testing.T) {
	e, project, it := memberEnv(t)
	other := uuid.NewString()
	r, p := resolverOn(t, map[string]func(*http.Request) (int, string){
		"/release/api/branch-deliveries": func(q *http.Request) (int, string) {
			if of := q.URL.Query().Get("project"); of != "" && of != other {
				return 200, `{"everywhere":null,"deliveries":[]}`
			}
			return 200, `{"everywhere":"JOINED","deliveries":[{"repository":"public-public","step":"JOINED",` +
				`"qualifiedId":"ppubp-rr-1","changedAt":"` + time.Now().UTC().Format(time.RFC3339) + `"}]}`
		},
	})
	e.s.Resolver = r
	step := func(step, addedBy string) {
		now := time.Now()
		must(e.s.OnEvent(e.ctx(), uuid.NewString(), BranchDeliveryChanged, &now, fmt.Sprintf(
			`{"projectId":%q,"repoId":%q,"repository":"public-public","branch":"ticket/qits-2573","step":%q,"addedBy":%q}`,
			other, memberRepoID, step, addedBy)))(t)
	}
	step("JOINED", paSubject)
	open := e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))
	eq(t, len(open), 1)

	e.exec("update agent_wait set created_at = $2, subject_resolved_at = $3 where id = $1", open[0].ID,
		time.Now().Add(-31*time.Minute), time.Now().Add(-24*time.Hour))
	asked := len(p.all())
	e.s.ResolveUnresolved(e.ctx())
	eq(t, len(p.all()), asked+1, "looked up again")
	eq(t, e.wait(open[0].ID).State, apigen.AgentWaitStateOpen.String(), "the ledger follows it")

	step("LIVE", "")
	eq(t, e.wait(open[0].ID).State, apigen.AgentWaitStateMatched.String())
}

func TestADroppedItemCancelsItsBranchWaitsOnly(t *testing.T) {
	e, project, it := memberEnv(t)
	e.step(t, "ticket/qits-2573", "JOINED", paSubject)
	branch := e.projectAgentWaits(t, project, it, nil)[0]
	other := must(e.paCreate(project, it, decl("run 7", runEnds(t, "7"), nil)))(t)

	payload := fmt.Sprintf(`{"entities":[{"entityId":%q,"status":"DROPPED"}]}`, it.id)
	must(e.s.OnEvent(e.ctx(), "t-1", EntityTransitioned, nil, payload))(t)

	eq(t, e.wait(branch.ID).State, apigen.AgentWaitStateCancelled.String())
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, branch.ID)), 1)
	eq(t, e.wait(other.ID).State, apigen.AgentWaitStateOpen.String())
	must(e.s.OnEvent(e.ctx(), "t-1", EntityTransitioned, nil, payload))(t)
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, branch.ID)), 1, "a second delivery changes nothing")
}

func TestNobodyElseHoldsAMembershipWait(t *testing.T) {
	e, project, it := memberEnv(t)
	e.step(t, "ticket/qits-2573", "JOINED", "dev-qits-maintenance")
	e.step(t, "ticket/qits-2573", "JOINED", "ab9c11c9-c970-4068-9016-fdba1978eb04")
	e.step(t, "ticket/qits-2573", "JOINED", "")
	e.step(t, "feature/x", "JOINED", paSubject)
	eq(t, len(e.projectAgentWaits(t, project, it, nil)), 0)

	stale := time.Now().Add(-2 * membershipFresh)
	payload := fmt.Sprintf(`{"repository":"qits-ci-service","branch":"ticket/qits-2573","step":"JOINED","addedBy":%q}`, paSubject)
	must(e.s.OnEvent(e.ctx(), "old", BranchDeliveryChanged, &stale, payload))(t)
	eq(t, len(e.projectAgentWaits(t, project, it, nil)), 0, "an old add is news long past")
}

func TestABranchNamesItsItem(t *testing.T) {
	for branch, want := range map[string]string{
		"ticket/qits-3636":         "qits-3636",
		"epic/qits-1-x":            "qits-1",
		"ticket/my-proj-12-second": "my-proj-12",
		"feature/qits-1":           "",
		"ticket/qits":              "",
	} {
		got := ""
		if m := itemOfBranch.FindStringSubmatch(branch); m != nil {
			got = m[1]
		}
		eq(t, got, want, branch)
	}
}
