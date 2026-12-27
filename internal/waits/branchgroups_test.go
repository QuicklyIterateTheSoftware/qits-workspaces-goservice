package waits

// qits-5122: a lookup matches a wait only when one of its groups is met as a
// whole, never on one group's state in another group's repository.

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	gBranch = "ticket/qits-5117"
	gHere   = "qits-release-service"
	gThere  = "qits-artifacts-goservice"
)

// on is a group on gBranch: path=value conditions.
func on(conditions ...string) []selection.Condition {
	g := []selection.Condition{pEx("branch", gBranch)}
	for _, c := range conditions {
		path, value, _ := strings.Cut(c, "=")
		g = append(g, pEx(path, value))
	}
	return g
}

func ticketWait(t *testing.T) *selection.Selection {
	return pSel(t, BranchDeliveryChanged, on("step=LIVE", "repository="+gHere), on("step=FAILED"), on("step=CONFLICTED"))
}

func gRow(repository, step string, ago time.Duration) Delivery {
	return Delivery{Repository: repository, repoID: "id-" + repository, ProjectSlug: "qits", Step: step,
		QualifiedID: repository + "-rr-1", ChangedAt: ptr(time.Now().Add(-ago).Truncate(time.Second))}
}

func (e *env) ledger(everywhere string, rows ...Delivery) {
	e.resolver.answer(gBranch, Resolved{Branch: &Branch{Everywhere: everywhere, Deliveries: rows}})
}

// lookAgain has the wait declared long ago and its lookup due.
func (e *env) lookAgain(w store.AgentWait) store.AgentWait {
	e.t.Helper()
	e.exec("update agent_wait set created_at = $2, subject_resolved_at = $3 where id = $1", w.ID,
		time.Now().Add(-31*time.Minute), time.Now().Add(-24*time.Hour))
	e.s.ResolveUnresolved(e.ctx())
	return e.wait(w.ID)
}

func (e *env) moves(t *testing.T, repository, step string) {
	t.Helper()
	now := time.Now()
	must(e.s.OnEvent(e.ctx(), "ev-"+repository+step, BranchDeliveryChanged, &now,
		`{"branch":"`+gBranch+`","repository":"`+repository+`","step":"`+step+`"}`))(t)
}

func TestABranchLiveInAnotherRepositoryIsNoMatch(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-groups")
	here := gRow(gHere, "JOINED", 20*time.Minute)
	e.ledger("JOINED", here, gRow(gThere, "LIVE", 10*time.Minute))
	w := must(e.s.Create(e.ctx(), id, decl("x", ticketWait(t), nil)))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, e.pending(id), "")
	eq(t, deref(w.SubjectState), "JOINED", "the state in the repository it names")
	eq(t, w.SubjectStateAt.Equal(*here.ChangedAt), true)

	e.moves(t, gThere, "LIVE")
	eq(t, deref(e.wait(w.ID).SubjectState), "JOINED", "nor does its event say the wait's state")

	live := gRow(gHere, "LIVE", 0)
	e.ledger("LIVE", gRow(gThere, "LIVE", 10*time.Minute), live)
	row := e.lookAgain(w)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	contains(t, e.pending(id), gBranch+" is already LIVE since "+hhmm(*live.ChangedAt)+" UTC, as looked up")
	accounted := must(e.q.ListWaitDeliveries(e.ctx(), w.ID))(t)
	eq(t, len(accounted), 1)
	eq(t, accounted[0].Repository, gHere)
}

func TestADesksAndAProjectAgentsWaitAreReadPerGroupToo(t *testing.T) {
	e, project := newEnv(t), uuid.New()
	e.ledger("JOINED", gRow(gHere, "JOINED", 20*time.Minute), gRow(gThere, "LIVE", 10*time.Minute))
	eq(t, must(e.s.CreateForDesk(e.ctx(), of(project), decl("x", ticketWait(t), nil), ""))(t).State, apigen.AgentWaitStateOpen.String())
	eq(t, must(e.paCreate(project, newItem("5117"), decl("x", ticketWait(t), nil)))(t).State, apigen.AgentWaitStateOpen.String())
}

// A wait stored by a version before has another repository's state recorded.
func TestAWaitStoredWithAnotherRepositorysStateMatchesOnItsOwn(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-groups")
	here, there := gRow(gHere, "JOINED", 20*time.Minute), gRow(gThere, "LIVE", 10*time.Minute)
	e.ledger("JOINED", here, there)
	w := must(e.s.Create(e.ctx(), id, decl("x", ticketWait(t), nil)))(t)
	e.exec("update agent_wait set subject_state = 'LIVE', subject_state_at = $2 where id = $1", w.ID, *there.ChangedAt)
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateOpen.String())
	here = gRow(gHere, "LIVE", 0)
	e.ledger("LIVE", here, there)
	row := e.lookAgain(w)
	eq(t, row.State, apigen.AgentWaitStateMatched.String())
	eq(t, row.SubjectStateAt.Equal(*here.ChangedAt), true, "the time is its own repository's")
}

func TestABranchLookupMeetsAGroupOnlyAsAWhole(t *testing.T) {
	here := func(step string) Delivery { return gRow(gHere, step, 20*time.Minute) }
	there := func(step string) Delivery { return gRow(gThere, step, 10*time.Minute) }
	type groups = [][]selection.Condition
	ticket := ticketWait(t).When
	each := groups{on("step=LIVE", "repository="+gHere), on("step=FAILED", "repository="+gThere)}
	absent := append(on("step=FAILED"), selection.Condition{Path: "failure", Op: selection.Absent})
	for name, c := range map[string]struct {
		groups     groups
		everywhere string
		rows       []Delivery
		state      string
		met        string // the repositories, oldest first
	}{
		"live elsewhere":               {ticket, "JOINED", []Delivery{here("JOINED"), there("LIVE")}, "JOINED", ""},
		"live elsewhere, unknown here": {ticket, "LIVE", []Delivery{there("LIVE")}, "", ""},
		"live here":                    {ticket, "JOINED", []Delivery{here("LIVE"), there("JOINED")}, "LIVE", gHere},
		"failed elsewhere":             {ticket, "JOINED", []Delivery{here("JOINED"), there("FAILED")}, "FAILED", gThere},
		"each in the other's state":    {each, "JOINED", []Delivery{here("FAILED"), there("LIVE")}, "", ""},
		"both met":                     {each, "JOINED", []Delivery{here("LIVE"), there("FAILED")}, "FAILED", gHere + " " + gThere},

		"by the repository's id":  {groups{on("step=LIVE", "repoId=id-"+gHere)}, "LIVE", []Delivery{here("LIVE")}, "LIVE", gHere},
		"by another's id":         {groups{on("step=LIVE", "repoId=id-"+gHere)}, "LIVE", []Delivery{there("LIVE")}, "LIVE", ""},
		"by a row nobody knows":   {groups{on("step=LIVE", "repoId=id-"+gHere)}, "LIVE", []Delivery{{Repository: gHere, Step: "LIVE"}}, "LIVE", ""},
		"no absence of an id":     {groups{append(on("step=LIVE"), selection.Condition{Path: "repoId", Op: selection.Absent})}, "LIVE", []Delivery{{Repository: gHere, Step: "LIVE"}}, "LIVE", ""},
		"by its project":          {groups{on("step=LIVE", "projectSlug=qits")}, "LIVE", []Delivery{here("LIVE")}, "LIVE", gHere},
		"by another project":      {groups{on("step=LIVE", "projectSlug=other")}, "LIVE", []Delivery{here("LIVE")}, "", ""},
		"by a project not known":  {groups{on("step=LIVE", "projectSlug=qits")}, "LIVE", []Delivery{{Repository: gHere, Step: "LIVE"}}, "LIVE", ""},
		"a condition no row has":  {groups{on("step=LIVE", "version=1")}, "LIVE", []Delivery{here("LIVE")}, "LIVE", ""},
		"an absence no row tells": {groups{absent}, "JOINED", []Delivery{here("FAILED")}, "FAILED", ""},
		"no target state":         {groups{on(), on("step=LIVE")}, "JOINED", []Delivery{here("JOINED")}, "JOINED", ""},

		"everywhere":                     {groups{on("everywhere=LIVE"), on("step=FAILED")}, "LIVE", []Delivery{here("LIVE"), there("LIVE")}, "LIVE", gHere + " " + gThere},
		"everywhere, one failed":         {groups{on("everywhere=LIVE"), on("step=FAILED")}, "JOINED", []Delivery{here("LIVE"), there("FAILED")}, "JOINED", ""},
		"everywhere is no step":          {groups{on("everywhere=LIVE"), on("step=JOINED")}, "JOINED", []Delivery{here("FAILED")}, "JOINED", ""},
		"everywhere or a step here":      {groups{on("everywhere=LIVE"), on("step=LIVE", "repository="+gHere)}, "JOINED", []Delivery{here("LIVE"), there("JOINED")}, "LIVE", gHere},
		"everywhere or a step not there": {groups{on("everywhere=LIVE"), on("step=RELEASED", "repository="+gHere)}, "RELEASED", []Delivery{here("LIVE"), there("RELEASED")}, "RELEASED", ""},
		"everywhere, unknown here":       {groups{on("everywhere=LIVE", "repository="+gHere)}, "LIVE", []Delivery{there("LIVE")}, "LIVE", ""},
	} {
		t.Run(name, func(t *testing.T) {
			read, met := BranchReading(pSel(t, BranchDeliveryChanged, c.groups...), &Branch{Everywhere: c.everywhere, Deliveries: c.rows})
			var in []string
			for _, d := range met {
				in = append(in, d.Repository)
			}
			pEq(t, []string{read.State, strings.Join(in, " ")}, []string{c.state, c.met})
		})
	}
	if read, met := BranchReading(nil, &Branch{Deliveries: []Delivery{here("LIVE")}}); read.State != "LIVE" || met != nil {
		t.Fatal("an unreadable selection has a state and meets nothing", read, met)
	}
}

func TestAWaitOnTwoRepositoriesBreaksOnlyWhenNoGroupCanBeMet(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-groups")
	either := pSel(t, BranchDeliveryChanged, on("step=LIVE", "repository="+gHere), on("step=RELEASED", "repository="+gThere))
	third := gRow("qits-ci-service", "JOINED", time.Hour)
	e.ledger("JOINED", third, gRow(gThere, "JOINED", 10*time.Minute))
	w := must(e.s.Create(e.ctx(), id, decl("x", either, nil)))(t)
	eq(t, e.lookAgain(w).State, apigen.AgentWaitStateOpen.String(), "unknown in one, on its way in the other")
	e.ledger("JOINED", third)
	row := e.lookAgain(w)
	eq(t, row.State, apigen.AgentWaitStateBroken.String(), "a repository no group names keeps no hope")
	contains(t, deref(row.BrokenReason), "branch "+gBranch+" has no delivery in "+gHere+" 31 min after")

	e.ledger("LIVE", gRow(gHere, "WITHDRAWN", 10*time.Minute), gRow(gThere, "LIVE", 10*time.Minute))
	row = must(e.s.Create(e.ctx(), id, decl("y", either, nil)))(t)
	eq(t, row.State, apigen.AgentWaitStateBroken.String())
	contains(t, deref(row.BrokenReason), "branch "+gBranch+" in "+gHere+" is WITHDRAWN")
}

func TestAWaitOnTwoRepositoriesCoversNoThird(t *testing.T) {
	w := func(s *selection.Selection) []store.AgentWait {
		return []store.AgentWait{{State: apigen.AgentWaitStateOpen.String(), SubjectKind: ptr(apigen.WaitSubjectKindBranch.String()), SubjectRef: ptr(gBranch), Selection: ptr(s.JSON())}}
	}
	either := w(pSel(t, BranchDeliveryChanged, on("step=LIVE", "repository="+gHere), on("step=LIVE", "repository="+gThere)))
	for repository, covered := range map[string]bool{gHere: true, gThere: true, "qits-ci-service": false} {
		eq(t, covering(either, gBranch, Delivery{Repository: repository}) != nil, covered, repository)
	}
	eq(t, covering(w(ticketWait(t)), gBranch, Delivery{Repository: gThere}) != nil, true, "it hears of a failure there")
}

// The other kinds name one subject, and their groups too are met as a whole.
func TestALookupConfirmsNoConditionItDoesNotRead(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-groups")
	const request = "qits-x-rr-5122"
	e.resolver.answer(request, Resolved{SubjectID: "u-1", SubjectQualifiedID: request, State: "FAILED", StateAt: ptr(time.Now())})
	name, failed := pEx("releaseRequestQualifiedId", request), pEx("state", "FAILED")
	narrowed := sel(t, ReleaseRequestStateChanged, group(name, failed, pEx("previousState", "RELEASED")), group(name, pEx("state", "FINALIZED")))
	eq(t, must(e.s.Create(e.ctx(), id, decl("x", narrowed, nil)))(t).State, apigen.AgentWaitStateOpen.String())
	plain := sel(t, ReleaseRequestStateChanged, group(name, failed), group(name, pEx("state", "FINALIZED")))
	eq(t, must(e.s.Create(e.ctx(), id, decl("y", plain, nil)))(t).State, apigen.AgentWaitStateMatched.String())
}
