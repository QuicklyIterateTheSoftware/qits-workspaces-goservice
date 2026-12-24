package waits

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java WaitBreaksTest.

var bNow = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

func bSeen(kind, state string, since *time.Time, targets ...string) *Broken {
	if targets == nil {
		targets = []string{}
	}
	return BreaksOnSeen(kind, targets, &Seen{Name: "it", State: state, Since: since}, bNow)
}

func bAgo(d time.Duration) *time.Time { t := bNow.Add(-d); return &t }

func TestAFinalStateThatIsNoTargetBreaksTheWait(t *testing.T) {
	for _, c := range []struct {
		kind, state, target string
		broken              bool
	}{
		{apigen.WaitSubjectKindReleaseRequest.String(), "FINALIZED", "RELEASED", true}, {apigen.WaitSubjectKindReleaseRequest.String(), "WITHDRAWN", "FINALIZED", true},
		{apigen.WaitSubjectKindReleaseRequest.String(), "OBSOLETE", "FINALIZED", true}, {apigen.WaitSubjectKindReleaseRequest.String(), "FINALIZED", "FINALIZED", false},
		{apigen.WaitSubjectKindReleaseRequest.String(), "PENDING", "FINALIZED", false}, {apigen.WaitSubjectKindReleaseRequest.String(), "RELEASED", "FINALIZED", false},
		{apigen.WaitSubjectKindCiRun.String(), "SUCCEEDED", "FAILED", true}, {apigen.WaitSubjectKindCiRun.String(), "SUPERSEDED", "SUCCEEDED", true},
		{apigen.WaitSubjectKindCiRun.String(), "RUNNING", "SUCCEEDED", false}, {apigen.WaitSubjectKindCiRun.String(), "LEASED", "SUCCEEDED", false},
		{apigen.WaitSubjectKindWorkItem.String(), "DONE", "VERIFIED", true}, {apigen.WaitSubjectKindWorkItem.String(), "DROPPED", "VERIFIED", true},
		{apigen.WaitSubjectKindWorkItem.String(), "VERIFYING", "VERIFIED", false}, {apigen.WaitSubjectKindBranch.String(), "LIVE", "FAILED", true},
		{apigen.WaitSubjectKindBranch.String(), "WITHDRAWN", "LIVE", true}, {apigen.WaitSubjectKindBranch.String(), "RELEASED", "LIVE", false},
		{apigen.WaitSubjectKindComments.String(), "DONE", "x", false}, {apigen.WaitSubjectKindOther.String(), "DONE", "x", false},
	} {
		b := bSeen(c.kind, c.state, bAgo(time.Minute), c.target)
		if (b != nil) != c.broken || (b != nil && b.Why != WhyFinal) {
			t.Errorf("%s %s waiting for %s: %+v", c.kind, c.state, c.target, b)
		}
	}
}

func TestAWaitWithNoTargetBreaksOnAnyFinalState(t *testing.T) {
	if b := bSeen(apigen.WaitSubjectKindCiRun.String(), "SUCCEEDED", &bNow); b == nil || b.Why != WhyFinal {
		t.Fatal(b)
	}
	if b := bSeen(apigen.WaitSubjectKindCiRun.String(), "RUNNING", &bNow); b != nil {
		t.Fatal(b)
	}
}

func TestAStuckStateBreaksTheWaitOnlyAfterThirtyMinutes(t *testing.T) {
	for _, c := range [][2]string{{apigen.WaitSubjectKindReleaseRequest.String(), "REJECTED"}, {apigen.WaitSubjectKindReleaseRequest.String(), "CONFLICTED"}, {apigen.WaitSubjectKindBranch.String(), "FAILED"}, {apigen.WaitSubjectKindBranch.String(), "CONFLICTED"}} {
		k, s := c[0], c[1]
		if bSeen(k, s, bAgo(29*time.Minute), "LIVE") != nil {
			t.Errorf("%v within the grace", c)
		}
		if b := bSeen(k, s, bAgo(StuckAfter), "LIVE"); b == nil || b.Why != WhyStuck {
			t.Errorf("%v at the grace: %+v", c, b)
		}
		if b := bSeen(k, s, bAgo(3*time.Hour), "LIVE"); b == nil || b.Why != WhyStuck {
			t.Errorf("%v: %+v", c, b)
		}
		if bSeen(k, s, bAgo(3*time.Hour), s) != nil {
			t.Errorf("%v waited for", c)
		}
		if bSeen(k, s, nil, "LIVE") != nil {
			t.Errorf("%v with no start", c)
		}
	}
}

func TestOnlyRequestsAndBranchesGetStuck(t *testing.T) {
	if IsStuck(apigen.WaitSubjectKindCiRun.String(), "FAILED") || IsStuck(apigen.WaitSubjectKindWorkItem.String(), "REJECTED") || IsStuck(apigen.WaitSubjectKindBranch.String(), "REJECTED") || !IsStuck(apigen.WaitSubjectKindReleaseRequest.String(), "REJECTED") {
		t.Fatal()
	}
}

func TestTheReasonNamesTheStateSinceWhenTheRequestAndTheDetail(t *testing.T) {
	since := time.Date(2026, 11, 8, 10, 42, 31, 0, time.UTC)
	b := BreaksOnSeen(apigen.WaitSubjectKindReleaseRequest.String(), []string{"FINALIZED"}, &Seen{Name: "qits-x-rr-3", State: "REJECTED", Since: &since,
		Detail: quotedDetail("Automation \"golden\" failed\nsee run")}, bNow)
	if b == nil || b.Reason != `qits-x-rr-3 is REJECTED since 10:42 UTC: "Automation \"golden\" failed\nsee run"` {
		t.Fatalf("%+v", b)
	}
}

func TestADetailIsCutShortAndABlankOneIsNone(t *testing.T) {
	if quotedDetail("  \t") != "" {
		t.Fatal()
	}
	long := quotedDetail(strings.Repeat("x", 500))
	if javaLen(long) != maxDetail+2 || !strings.HasSuffix(long, "…\"") {
		t.Fatal(long)
	}
}

func TestA404BreaksEveryKindThatIsLookedUp(t *testing.T) {
	for _, k := range []string{apigen.WaitSubjectKindReleaseRequest.String(), apigen.WaitSubjectKindCiRun.String(), apigen.WaitSubjectKindWorkItem.String(), apigen.WaitSubjectKindComments.String(), apigen.WaitSubjectKindBranch.String()} {
		b := BreaksOnNotFound(k, "step run 108974123", "qits-release knows no step run 108974123.")
		if b == nil || b.Why != WhyNotFound || b.Reason != "step run 108974123 does not exist: qits-release knows no step run 108974123" {
			t.Fatalf("%s: %+v", k, b)
		}
	}
	if BreaksOnNotFound(apigen.WaitSubjectKindOther.String(), "x", "no") != nil || BreaksOnNotFound(apigen.WaitSubjectKindTimer.String(), "x", "no") != nil {
		t.Fatal()
	}
	if b := BreaksOnNotFound(apigen.WaitSubjectKindCiRun.String(), "run x", ""); b == nil || b.Reason != "run x does not exist" {
		t.Fatal(b)
	}
}

const bBranch = "ticket/qits-1961"

func bGroup(path, state, repo string) []selection.Condition {
	g := []selection.Condition{pEx("branch", bBranch)}
	if repo != "" {
		g = append(g, pEx("repository", repo))
	}
	return append(g, pEx(path, state))
}

func bBranchWait(t *testing.T, path string, targets, early []string, repo string) Subject {
	return ParseSubject(bBranchSel(t, path, targets, early, repo))
}

func bBranchSel(t *testing.T, path string, targets, early []string, repo string) *selection.Selection {
	var groups [][]selection.Condition
	for _, s := range targets {
		groups = append(groups, bGroup(path, s, repo))
	}
	for _, s := range early {
		groups = append(groups, bGroup("step", s, repo))
	}
	return pSel(t, BranchDeliveryChanged, groups...)
}

func bRow(repo, step string, ago time.Duration) Delivery {
	run := ""
	if step == "FAILED" {
		run = "run-7"
	}
	return Delivery{Repository: repo, Step: step, QualifiedID: repo + "-rr-3", RunID: run, ChangedAt: bAgo(ago)}
}

func bOn(s Subject, b *Branch, declaredAgo time.Duration) *Broken {
	return BreaksOnBranch(&s, "branch "+bBranch, s.TargetStates, b, bNow.Add(-declaredAgo), bNow)
}

func TestABranchWithNoDeliveryBreaksThirtyMinutesAfterTheDeclaration(t *testing.T) {
	live := bBranchWait(t, "everywhere", []string{"LIVE"}, []string{"FAILED", "CONFLICTED", "WITHDRAWN"}, "")
	none := &Branch{}
	if bOn(live, none, 29*time.Minute) != nil {
		t.Fatal("the ledger may not have it yet")
	}
	b := bOn(live, none, 31*time.Minute)
	if b == nil || b.Why != WhyUnfollowed || b.Reason != "branch ticket/qits-1961 has no delivery 31 min after the wait was declared:"+
		" the delivery ledger does not follow it, so no BranchDeliveryChanged is coming" {
		t.Fatalf("%+v", b)
	}
	inCI := bBranchWait(t, "step", []string{"LIVE"}, nil, "qits-ci-service")
	elsewhere := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("qits-ci-frontend", "JOINED", 40*time.Minute)}}
	missing := bOn(inCI, elsewhere, time.Hour)
	if missing == nil || missing.Why != WhyUnfollowed || !strings.Contains(missing.Reason, "has no delivery in qits-ci-service 1 h 0 min after") {
		t.Fatalf("%+v", missing)
	}
}

func TestARepositoryWaitReadsItsOwnRow(t *testing.T) {
	inCI := bBranchWait(t, "step", []string{"LIVE"}, nil, "qits-ci-service")
	failedHere := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("qits-ci-service", "FAILED", 45*time.Minute),
		bRow("qits-ci-frontend", "LIVE", 5*time.Minute)}}
	b := bOn(inCI, failedHere, time.Hour)
	if b == nil || b.Why != WhyStuck || b.Reason != "branch ticket/qits-1961 in qits-ci-service is FAILED since 11:15 UTC in qits-ci-service-rr-3: run run-7" {
		t.Fatalf("%+v", b)
	}
	inFrontend := bBranchWait(t, "step", []string{"LIVE"}, nil, "qits-ci-frontend")
	if bOn(inFrontend, failedHere, time.Hour) != nil {
		t.Fatal("its own row is LIVE: a match")
	}
	stillJoined := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("qits-ci-frontend", "JOINED", 3*time.Hour)}}
	if bOn(inFrontend, stillJoined, 4*time.Hour) != nil {
		t.Fatal("JOINED is neither")
	}
}

func TestAnEverywhereWaitReadsEverywhereAndBreaksOnARowStuckForTheGrace(t *testing.T) {
	live := bBranchWait(t, "everywhere", []string{"LIVE"}, nil, "")
	failed := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("qits-ci-service", "FAILED", 40*time.Minute),
		bRow("qits-ci-frontend", "JOINED", 50*time.Minute)}}
	b := bOn(live, failed, time.Hour)
	if b == nil || b.Why != WhyStuck || !strings.Contains(b.Reason, "in qits-ci-service is FAILED since 11:20 UTC in qits-ci-service-rr-3: run run-7") {
		t.Fatalf("%+v", b)
	}
	justFailed := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("qits-ci-service", "FAILED", 10*time.Minute)}}
	if bOn(live, justFailed, time.Hour) != nil {
		t.Fatal("within the grace")
	}
	if bOn(live, &Branch{Everywhere: "RELEASED", Deliveries: []Delivery{bRow("a", "RELEASED", 2*time.Hour)}}, 3*time.Hour) != nil {
		t.Fatal("on its way")
	}
	joined := bBranchWait(t, "everywhere", []string{"JOINED"}, nil, "")
	over := bOn(joined, &Branch{Everywhere: "LIVE", Deliveries: []Delivery{bRow("a", "LIVE", 2*time.Minute)}}, time.Hour)
	if over == nil || over.Why != WhyFinal || over.Reason != "branch ticket/qits-1961 is LIVE since 11:58 UTC" {
		t.Fatalf("%+v", over)
	}
	withdrawn := &Branch{Deliveries: []Delivery{bRow("a", "WITHDRAWN", 3*time.Minute)}}
	if b := bOn(live, withdrawn, time.Hour); b == nil || b.Why != WhyFinal {
		t.Fatalf("%+v", b)
	}
}

func TestAnUnscopedStepWaitBreaksOnlyWhenEveryRowEndedOrIsStuck(t *testing.T) {
	released := bBranchWait(t, "step", []string{"RELEASED"}, nil, "")
	oneOpen := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("a", "FAILED", time.Hour), bRow("b", "JOINED", time.Hour)}}
	if bOn(released, oneOpen, 2*time.Hour) != nil {
		t.Fatal("b may still get there")
	}
	allOver := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("a", "FAILED", time.Hour), bRow("b", "LIVE", 30*time.Minute)}}
	b := bOn(released, allOver, 2*time.Hour)
	if b == nil || b.Reason != "branch ticket/qits-1961 in b is LIVE since 11:30 UTC in b-rr-3 (and the delivery in each of"+
		" its other 1 repositories has ended or is stuck too)" {
		t.Fatalf("%+v", b)
	}
	oneTarget := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("a", "FAILED", time.Hour), bRow("b", "RELEASED", time.Hour)}}
	if bOn(released, oneTarget, 2*time.Hour) != nil {
		t.Fatal("a target row is a match")
	}
}

func TestABranchLookupIsReadAsTheWaitReadsItsEvents(t *testing.T) {
	branch := &Branch{Everywhere: "JOINED", Deliveries: []Delivery{bRow("a", "JOINED", 30*time.Minute),
		bRow("b", "FAILED", 20*time.Minute), bRow("c", "RELEASED", 10*time.Minute)}}
	every := bBranchSel(t, "everywhere", []string{"LIVE"}, []string{"FAILED"}, "")
	e, _ := BranchReading(every, branch)
	if e.State != "JOINED" || e.StateAt == nil || !e.StateAt.Equal(bNow.Add(-30*time.Minute)) || e.SubjectID != "" {
		t.Fatalf("%+v", e)
	}
	inB := bBranchSel(t, "step", []string{"LIVE"}, nil, "b")
	pEq(t, bState(inB, branch), "FAILED")
	unscoped := bBranchSel(t, "step", []string{"FAILED"}, nil, "")
	pEq(t, bState(unscoped, branch), "FAILED")
	newest := bBranchSel(t, "step", []string{"LIVE"}, nil, "")
	pEq(t, bState(newest, branch), "RELEASED")
	pEq(t, bState(inB, &Branch{}), "")
}

func bState(sel *selection.Selection, b *Branch) string {
	read, _ := BranchReading(sel, b)
	return read.State
}

func TestRowsWithNoTimeSortFirst(t *testing.T) {
	b := &Branch{Deliveries: []Delivery{bRow("a", "JOINED", time.Minute), {Repository: "b", Step: "PUSHED"}}}
	rows := BranchRows(nil, b)
	pEq(t, []string{rows[0].Repository, rows[1].Repository}, []string{"b", "a"})
	if BranchRows(nil, nil) != nil {
		t.Fatal()
	}
}

// Ported from Java WaitHolderTest.
func TestEachHolderIsNamedByItsKindThenItsIDs(t *testing.T) {
	agent := uuid.MustParse("5a1759ed-aede-4886-ab92-69a28f125a28")
	project := uuid.MustParse("8273c743-e0bb-4d93-90d4-391aa10d9151")
	subject := "tok-project-agent-qits-developer"
	pEq(t, waitHolder(store.AgentWait{AgentID: &agent}), "agent "+agent.String())
	pEq(t, waitHolder(store.AgentWait{DeskProjectID: &project}), "desk "+project.String())
	pEq(t, waitHolder(store.AgentWait{ProjectAgentSubject: &subject, ProjectAgentProjectID: &project, WorkQualifiedID: ptr("qits-2573")}),
		"project-agent "+subject+" for qits-2573")
	pEq(t, waitHolder(store.AgentWait{ProjectAgentSubject: &subject}), "project-agent "+subject)
}
