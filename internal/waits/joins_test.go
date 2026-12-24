package waits

// qits-3651: another branch joining the request a preset wait waits on tells
// its holder once, and the wait stays open.

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	joinRequest   = "qits-ci-service-rr-7"
	joinRequestID = "0193a7c2-0000-7000-8000-000000000007"
	otherAdder    = "tok-project-agent-qits-other"
)

// add is an add's JOINED of the branch into the request, in qits-ci-service.
func (e *env) add(t *testing.T, eventID, branch, request, addedBy string) {
	t.Helper()
	payload := fmt.Sprintf(`{"projectSlug":"qits","repoId":%q,"repository":"qits-ci-service","branch":%q,"step":"JOINED",`+
		`"requestId":%q,"qualifiedId":%q`, memberRepoID, branch, joinRequestID, request)
	if addedBy != "" {
		payload += fmt.Sprintf(`,"addedBy":%q`, addedBy)
	}
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), eventID, BranchDeliveryChanged, &now, payload+"}"))(t)
}

// inRequest makes qits-projects say the branch is in the request in
// qits-ci-service.
func (e *env) inRequest(branch, request string) {
	e.resolver.answer(branch, Resolved{Branch: &Branch{Everywhere: "JOINED", Deliveries: []Delivery{
		{Repository: "qits-ci-service", Step: "JOINED", QualifiedID: request}}}})
}

// joinedWait is the project agent's membership wait on ticket/qits-2573, in
// joinRequest.
func joinedWait(t *testing.T) (*env, uuid.UUID, item, store.AgentWait) {
	e, project, it := memberEnv(t)
	e.inRequest("ticket/qits-2573", joinRequest)
	e.step(t, "ticket/qits-2573", "JOINED", paSubject)
	open := e.projectAgentWaits(t, project, it, ptr(apigen.AgentWaitStateOpen.String()))
	eq(t, len(open), 1)
	return e, project, it, open[0]
}

func TestAnotherBranchJoiningTellsTheProjectAgentOnceAndTheWaitStaysOpen(t *testing.T) {
	e, project, it, w := joinedWait(t)
	e.add(t, "j-1", "ticket/qits-99", joinRequest, otherAdder)

	notices := e.bus.of(NameProjectAgentWaitNotice, w.ID)
	eq(t, len(notices), 1)
	p := payloadOf[projectAgentWaitNotice](t, notices[0].Payload)
	eq(t, p.ProjectID, project.String())
	eq(t, p.AgentSubject, paSubject)
	eq(t, p.WorkID, it.id.String())
	eq(t, deref(p.WorkQualifiedID), it.qid)
	eq(t, p.Label, w.Label)
	eq(t, p.Kind, NoticeJoined)
	eq(t, p.Branch, "ticket/qits-99")
	eq(t, p.Repository, "qits-ci-service")
	eq(t, p.ReleaseRequestQualifiedID, joinRequest)
	eq(t, p.ReleaseRequestID, joinRequestID)
	eq(t, p.MatchedEventID, "j-1")
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String(), "a notice is no close")
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 0)

	// The same sources again: a redelivery, the add asked again, a refold.
	e.add(t, "j-1", "ticket/qits-99", joinRequest, otherAdder)
	e.add(t, "j-2", "ticket/qits-99", joinRequest, otherAdder)
	e.add(t, "j-3", "ticket/qits-99", joinRequest, "")
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 1, "each joined branch is told once")

	// A second branch is news of its own.
	e.add(t, "j-4", "ticket/qits-100", joinRequest, otherAdder)
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 2)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())

	// The outcome still closes it.
	e.step(t, "ticket/qits-2573", "LIVE", "")
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateMatched.String())
}

func TestTheWaitsOwnBranchIsNeverAnnounced(t *testing.T) {
	e, _, _, w := joinedWait(t)
	e.add(t, "own-1", "ticket/qits-2573", joinRequest, otherAdder) // its own branch, added again by somebody
	e.add(t, "own-2", "ticket/qits-99", joinRequest, paSubject)    // a branch the holder added itself
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 0)
}

func TestOnlyAJoinOfTheWaitsRequestIsAnnounced(t *testing.T) {
	e, _, _, w := joinedWait(t)
	e.add(t, "x-1", "ticket/qits-99", "qits-ci-service-rr-8", otherAdder) // another request
	e.add(t, "x-2", "ticket/qits-98", joinRequest, "")                    // a refold names nobody
	payload := fmt.Sprintf(`{"repository":"qits-ci-frontend","branch":"ticket/qits-97","step":"JOINED",`+
		`"qualifiedId":%q,"addedBy":%q}`, joinRequest, otherAdder) // another repository's delivery
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "x-3", BranchDeliveryChanged, &now, payload))(t)
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 0)

	// The branch moved on to another request: the old one's joins are not its news.
	e.inRequest("ticket/qits-2573", "qits-ci-service-rr-9")
	e.add(t, "x-4", "ticket/qits-96", joinRequest, otherAdder)
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 0)
}

func TestAWaitDeclaredByItsSelectionHearsNoJoin(t *testing.T) {
	e, project, it := memberEnv(t)
	e.inRequest("ticket/qits-2573", joinRequest)
	sel := pSel(t, BranchDeliveryChanged, []selection.Condition{pEx("branch", "ticket/qits-2573"), pEx("step", "LIVE")})
	w := must(e.paCreate(project, it, decl("raw", sel, nil)))(t)
	e.add(t, "r-1", "ticket/qits-99", joinRequest, otherAdder)
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 0)
}

func TestAReleaseRequestWaitHearsOfAJoin(t *testing.T) {
	e, project, it := memberEnv(t)
	d := must(ReleaseRequestDeclaration(joinRequest))(t)
	w := must(e.paCreate(project, it, d))(t)
	e.add(t, "q-1", "ticket/qits-99", joinRequest, otherAdder)
	e.add(t, "q-2", "ticket/qits-99", joinRequest, otherAdder)
	eq(t, len(e.bus.of(NameProjectAgentWaitNotice, w.ID)), 1)
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
}

func TestAWorkspaceAgentHearsOfAJoinAsATurn(t *testing.T) {
	e := newEnv(t)
	agent := e.agent("qits-9")
	e.inRequest("ticket/qits-9", joinRequest)
	e.step(t, "ticket/qits-9", "JOINED", deref(e.row(agent).CommissionedTokenSubject))
	w := must(e.s.List(e.ctx(), agent, nil, ptr(apigen.AgentWaitStateOpen.String())))(t)[0]
	before := e.pending(agent)

	e.add(t, "w-1", "ticket/qits-99", joinRequest, otherAdder)
	e.add(t, "w-1", "ticket/qits-99", joinRequest, otherAdder)
	eq(t, e.pending(agent), joinWith(before, `Your wait "branch ticket/qits-9 live in qits-ci-service" is still open:`+
		` ticket/qits-99 joined `+joinRequest+`.`))
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
}

func joinWith(before, turn string) string {
	if before == "" {
		return turn
	}
	return before + "\n\n" + turn
}
