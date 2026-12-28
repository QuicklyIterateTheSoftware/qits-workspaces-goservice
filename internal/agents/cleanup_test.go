package agents_test

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java AgentServiceTest: a release making an agent obsolete,
// the cleanup sweep (D4-D7), removal, discard, provision failures and the
// slot release; and DeskMentionListenerTest.

// idleLongAgo makes the agent's last activity old enough for the sweep.
func (e *env) idleLongAgo(id string) {
	old := time.Now().Add(-time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) { a.LastActivityAt = &old })
}

func (e *env) cleanupAnswers(body string) {
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			return answer(200, body), nil
		}
		return nil, nil
	})
}

func TestAReleasedBranchMakesAVerifiedItemsAgentObsoleteAndTheSweepRemovesItOnceIdle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, slot := e.placed("w-released", "go")
	e.quiet(id, 0) // its turn is over
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("VERIFIED") })
	r, err := e.svc.ResolveReleasedBranch(ctx, repoID, "ticket/w-released", ptr("2026.101.120000"), ptr("abc"))
	if err != nil || !r.Resolved || !slices.Equal(r.AgentIds, []string{id}) {
		t.Fatalf("%+v %v", r, err)
	}
	if o := e.payloads(agents.EventObsolete); len(o) != 1 || o[0]["version"] != "2026.101.120000" {
		t.Fatalf("AgentObsolete %v", o)
	}
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("removed while recently active")
	}
	e.idleLongAgo(id)
	e.pass()
	row := e.row(id)
	if row.State != apigen.AgentStateRemoved.String() || row.RemovedAt == nil {
		t.Fatalf("not removed: %+v", row)
	}
	removed := e.payloads(agents.EventRemoved)
	if len(removed) != 1 || removed[0]["reason"] != agents.RemovedReleasedIdleClean {
		t.Fatalf("AgentRemoved %v", removed)
	}
	if len(e.daemon.callsTo(http.MethodDelete, id)) == 0 {
		t.Fatal("its worktrees were not removed")
	}
	if !slices.Contains(e.tokens.deletedIDs(), "tok-"+id) {
		t.Fatal("its token was not deleted")
	}
	e.pass()
	var discards []int64
	var announced []string
	e.life.read(func(f *fakeLife) { discards, announced = f.discards, f.removed })
	if !slices.Contains(discards, slot) || len(announced) != 1 || !strings.HasPrefix(announced[0], itoa(slot)+":") {
		t.Fatalf("the empty slot was not removed: %v %v", discards, announced)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestAnOpenItemsAgentStaysActiveAcrossAReleaseOfItsBranch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-open", "go")
	e.quiet(id, 0) // its turn is over
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
	r, err := e.svc.ResolveReleasedBranch(ctx, repoID, "ticket/w-open", ptr("v1"), nil)
	if err != nil || !r.Resolved || len(r.AgentIds) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if e.row(id).State != apigen.AgentStateActive.String() || e.row(id).BranchConsumedAt == nil {
		t.Fatal("an open item's agent stays active and is marked consumed")
	}
	if _, err := e.svc.MarkEntity(ctx, "w-open", agents.Facts{Status: ptr("VERIFIED")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("verified after the release: obsolete")
	}
	if none, _ := e.svc.ResolveReleasedBranch(ctx, repoID, "ticket/nobody", nil, nil); none.Resolved {
		t.Fatal("a branch nobody works on resolves nothing")
	}
}

func TestADispatchAfterTheReleaseClearsItsMarkAndRevivesAnObsoleteAgent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-revive", "go")
	e.quiet(id, 0) // its turn is over
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("VERIFIED") })
	_, _ = e.svc.ResolveReleasedBranch(ctx, repoID, "ticket/w-revive", ptr("v1"), nil)
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("not obsolete")
	}
	d := e.dispatch("w-revive", "more work")
	if d.Fresh || d.Agent.AgentID != id {
		t.Fatalf("not revived: %+v", d)
	}
	r := e.row(id)
	if r.State != apigen.AgentStateActive.String() || r.BranchConsumedAt != nil || r.ObsoleteAt != nil {
		t.Fatalf("row %+v", r)
	}
	e.pass()
	if !slices.Contains(e.daemon.turns(), "more work") {
		t.Fatalf("the revived agent did not hear the instruction: %v", e.daemon.turns())
	}
}

func TestADroppedItemsIdleCleanAgentIsRemovedWithoutARelease(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-dropped", "go")
	if _, err := e.svc.MarkEntity(ctx, "w-dropped", agents.Facts{Status: ptr("DROPPED")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	e.cleanupAnswers(`{"clean":true,"delivered":false,"dirty":[],"unpushed":[],"inRelease":[]}`)
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("a dropped item's agent is obsolete")
	}
	e.idleLongAgo(id)
	e.pass()
	removed := e.payloads(agents.EventRemoved)
	if e.row(id).State != apigen.AgentStateRemoved.String() || len(removed) != 1 || removed[0]["reason"] != agents.RemovedDroppedIdleClean {
		t.Fatalf("removed %v", removed)
	}
}

func TestLeftoverWorkIsHandedBackToTheAgentNeverDeleted(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-leftover", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
	})
	e.cleanupAnswers(`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper","branch":"ticket/w-leftover","commits":2}]}`)
	e.idleLongAgo(id)
	e.daemon.forget()
	e.pass()
	e.pass()
	r := e.row(id)
	if r.State != apigen.AgentStateObsolete.String() || r.CleanupPromptedAt == nil {
		t.Fatalf("row %+v", r)
	}
	said := strings.Join(e.daemon.turns(), "\n")
	if !strings.Contains(said, agents.CleanupPrompt) || !strings.Contains(said, "2 unpushed commit(s) in wrapper on ticket/w-leftover") {
		t.Fatalf("said %q", said)
	}
	if len(e.daemon.callsTo(http.MethodDelete, id)) != 0 {
		t.Fatal("leftover work was deleted")
	}
	e.idleLongAgo(id)
	e.setAgent(id, func(a *store.AgentWorktree) { a.CleanupPromptedAt = ptr(time.Now()) })
	e.daemon.forget()
	e.pass()
	if len(e.daemon.turns()) != 0 {
		t.Fatal("prompted again though it has not worked since")
	}
	deferred := e.payloads(agents.EventCleanupDeferred)
	if len(deferred) == 0 {
		t.Fatalf("no AgentCleanupDeferred: %v", e.events())
	}
}

func TestWorkInAReleaseWaitsForTheDefaultBranchAndAsksNothing(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-in-release", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
	})
	e.cleanupAnswers(`{"clean":true,"delivered":false,"inRelease":[{"repository":"wrapper","branch":"ticket/w-in-release","commits":1}]}`)
	e.idleLongAgo(id)
	e.daemon.forget()
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() || len(e.daemon.turns()) != 0 {
		t.Fatal("work in a release is waited for, silently")
	}
}

func TestAnAgentBusyInTheBackgroundIsNeitherRemovedNorPrompted(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-busy", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
	})
	e.cleanupAnswers(`{"clean":false,"busy":true,"dirty":["x"]}`)
	e.idleLongAgo(id)
	e.daemon.forget()
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() || len(e.daemon.turns()) != 0 || len(e.daemon.callsTo(http.MethodDelete, id)) != 0 {
		t.Fatal("a busy agent was touched")
	}
}

func TestAnAgentItsDaemonNoLongerKnowsIsRemoved(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-forgotten", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
	})
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/cleanup-check") {
			return answer(404, `{"message":"No such agent"}`), nil
		}
		return nil, nil
	})
	e.idleLongAgo(id)
	e.pass()
	if p := e.payloads(agents.EventRemoved); e.row(id).State != apigen.AgentStateRemoved.String() || p[0]["reason"] != agents.RemovedUnknownToDaemon {
		t.Fatalf("removed %v", p)
	}
}

// Any other 404 says nothing of the agent: it stays, the check is made again, and once the daemon
// names the agent as unknown it is removed (qits-4382).
func TestACleanupCheckAnsweredByAnother404RemovesNothing(t *testing.T) {
	for _, body := range []string{"404 page not found\n", `{"message":"No such endpoint"}`, "",
		`{"code":"AGENT_NOT_STARTED","message":"Agent x is not started in this workspace; POST agent-worktrees starts it"}`} {
		e := newEnv(t)
		id, _ := e.placed("w-misrouted", "go")
		e.setAgent(id, func(a *store.AgentWorktree) {
			a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
		})
		said := body
		e.daemon.on(func(c call) (*daemonhostAnswer, error) {
			if strings.HasSuffix(c.path, "/cleanup-check") {
				return answer(404, said), nil
			}
			return nil, nil
		})
		e.idleLongAgo(id)
		e.pass()
		if e.row(id).State != apigen.AgentStateObsolete.String() || len(e.payloads(agents.EventRemoved)) != 0 {
			t.Fatalf("%q removed the agent unchecked", body)
		}
		if p := e.payloads(agents.EventCleanupDeferred); len(p) != 1 || p[0]["reason"] != agents.DeferredCheckUnanswered {
			t.Fatalf("%q: deferred %v", body, p)
		}
		said = `{"message":"No such agent"}`
		e.pass()
		if e.row(id).State != apigen.AgentStateRemoved.String() {
			t.Fatalf("%q: an agent its daemon does not know was not removed after", body)
		}
	}
}

// A removal answered AGENT_NOT_STARTED removed nothing, and says the worktrees may be there: the agent
// stays. NO_SUCH_AGENT, or the sentence of a daemon that sends no code, says there is nothing left to
// remove (qits-4385).
func TestARemovalOfAnAgentThatIsOnlyNotStartedRemovesNothing(t *testing.T) {
	const notStarted = `"message":"Agent x is not started in this workspace; POST agent-worktrees starts it"}`
	for body, removed := range map[string]bool{
		`{"code":"AGENT_NOT_STARTED",` + notStarted: false,
		`{"code":"NO_SUCH_AGENT",` + notStarted:     true,
		`{` + notStarted:                            true,
	} {
		e := newEnv(t)
		id, _ := e.placed("w-not-started", "go")
		e.setAgent(id, func(a *store.AgentWorktree) {
			a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
		})
		e.daemon.on(func(c call) (*daemonhostAnswer, error) {
			switch {
			case strings.HasSuffix(c.path, "/cleanup-check"):
				return answer(200, `{"clean":true}`), nil
			case c.method == http.MethodDelete:
				return answer(404, body), nil
			}
			return nil, nil
		})
		e.idleLongAgo(id)
		e.pass()
		if got := e.row(id).State == apigen.AgentStateRemoved.String(); got != removed {
			t.Errorf("%s: removed %v, want %v", body, got, removed)
		}
		if p := e.payloads(agents.EventCleanupDeferred); !removed && (len(p) != 1 || p[0]["reason"] != agents.DeferredRemovalUnanswered) {
			t.Errorf("%s: deferred %v", body, p)
		}
	}
}

func TestANonClosingStatusRemovesNothing(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-not-closed", "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("IMPLEMENTING")
	})
	e.idleLongAgo(id)
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("removed with its item open")
	}
}

func TestAnObsoleteAgentNeverPlacedOrWhoseWorkspaceIsGoneIsRemoved(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	never := e.dispatch("w-never", "go").Agent.AgentID
	e.setAgent(never, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.RunState = apigen.AgentStateObsolete.String(), ptr("DONE"), apigen.AgentRunStateStopped.String()
	})
	gone, slot := e.placedOn(t, "w-gone")
	e.setAgent(gone, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.RunState = apigen.AgentStateObsolete.String(), ptr("DONE"), apigen.AgentRunStateStopped.String()
	})
	e.setWorkspace(slot, func(w *store.Workspace) { w.Status = apigen.WorkspaceStatusAbandoned.String() })
	e.pass()
	reasons := map[string]any{}
	for _, p := range e.payloads(agents.EventRemoved) {
		reasons[p["agentId"].(string)] = p["reason"]
	}
	if reasons[never] != agents.RemovedObsoleteNeverPlaced || reasons[gone] != agents.RemovedObsoleteWorkspaceGone {
		t.Fatalf("reasons %v", reasons)
	}
}

func TestAPersonsDiscardRefusesLeftoverWorkOrABusyAgentUnlessForced(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, slot := e.placed("w-discard", "go")
	e.cleanupAnswers(`{"clean":false,"dirty":["x"]}`)
	_, err := e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeLeftoverWork {
		t.Fatalf("code %s", r.Code)
	}
	e.cleanupAnswers(`{"clean":true,"busy":true}`)
	_, err = e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeBusy ||
		r.Message != "The agent is busy (a turn or background work); discard with force to stop it anyway." {
		t.Fatalf("%+v", r)
	}
	for _, c := range []struct {
		state, says string
		background  *bool
	}{
		{apigen.AgentActivityStateBusy.String(), "is in a turn", nil},
		{apigen.AgentActivityStateIdle.String(), "has background work running (a subagent, a monitor or a background shell)", ptr(true)},
		{apigen.AgentActivityStateIdle.String(), "is busy (a turn or background work)", nil},
	} {
		e.sent(slot, daemonproto.AgentActivity{AgentID: &id, CommandID: e.row(id).CommandID, State: &c.state,
			BackgroundWork: c.background, At: time.Now().UnixMilli()})
		_, err = e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
		if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeBusy || r.Message != "The agent "+c.says+"; discard with force to stop it anyway." {
			t.Fatalf("%s: %+v", c.says, r)
		}
		// The lifecycle's refusal of a recreate asks the same.
		if got := e.svc.Port().Working(e.row(id)).String(); got != c.says {
			t.Fatalf("the port says %q, want %q", got, c.says)
		}
	}
	e.daemon.setLive(slot, false)
	_, err = e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeUnreachable {
		t.Fatalf("code %s", r.Code)
	}
	subject := e.row(id).CommissionedTokenSubject
	if subject == nil || *subject == "" {
		t.Fatal("a placed agent holds its token")
	}
	a, err := e.svc.Discard(ctx, uuid.MustParse(id), true, "alice")
	if err != nil || a.State.String() != apigen.AgentStateRemoved.String() {
		t.Fatalf("%+v %v", a, err)
	}
	removed := e.payloads(agents.EventRemoved)
	if len(removed) != 1 || removed[0]["reason"] != agents.RemovedDiscarded || removed[0]["discardedBy"] != "alice" {
		t.Fatalf("AgentRemoved %v", removed)
	}
	// qits-3639: the subject the removal nulled rides the event.
	if removed[0]["tokenSubject"] != *subject || e.row(id).CommissionedTokenSubject != nil {
		t.Fatalf("AgentRemoved tokenSubject %v, row %v", removed[0]["tokenSubject"], e.row(id).CommissionedTokenSubject)
	}
	if again, err := e.svc.Discard(ctx, uuid.MustParse(id), false, "alice"); err != nil || again.State.String() != apigen.AgentStateRemoved.String() {
		t.Fatal("a second discard answers the removed agent")
	}
}

func TestAPersonsDiscardOfAnAgentItsDaemonForgotNeedsNoForce(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-forgot", "go")
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/cleanup-check") {
			return answer(404, `{"message":"No such agent"}`), nil
		}
		return nil, nil
	})
	if a, err := e.svc.Discard(context.Background(), uuid.MustParse(id), false, ""); err != nil || a.State.String() != apigen.AgentStateRemoved.String() {
		t.Fatalf("%+v %v", a, err)
	}
	if p := e.payloads(agents.EventRemoved); p[0]["discardedBy"] != nil {
		t.Fatalf("no caller named: %v", p[0])
	}
}

func TestDiscardingAWaitingAgentTellsQitsProjectsItNoLongerWaitsOnce(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-waiting-discard", "go")
	e.frame(slot, id, apigen.AgentActivityStateWaiting.String(), "Stop", ptr(true))
	before := len(e.projects.reports())
	if _, err := e.svc.Discard(context.Background(), uuid.MustParse(id), true, "alice"); err != nil {
		t.Fatal(err)
	}
	after := e.projects.reports()[before:]
	if len(after) != 1 || after[0].Waiting.Waiting {
		t.Fatalf("reports %+v", after)
	}
	quiet := e.dispatch("w-not-waiting", "go")
	before = len(e.projects.reports())
	if _, err := e.svc.Discard(context.Background(), uuid.MustParse(quiet.Agent.AgentID), true, "alice"); err != nil {
		t.Fatal(err)
	}
	if n := len(e.projects.reports()) - before; n != 0 {
		t.Fatalf("an agent that does not wait reported %d", n)
	}
}

func TestAFreshDispatchTellsQitsProjectsTheAgentDoesNotWaitAndARepressSaysNothing(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	e.dispatch("w-fresh-report", "go")
	reports := e.projects.reports()
	if len(reports) != 1 || reports[0].Waiting.Waiting || reports[0].workID != "w-fresh-report" {
		t.Fatalf("reports %+v", reports)
	}
	e.dispatch("w-fresh-report", "go")
	if len(e.projects.reports()) != 1 {
		t.Fatal("a repress reported again")
	}
}

func TestAnAgentWhoseWorkspaceNeverCameUpIsQueuedForAnotherAndSaysWhy(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-failed-slot", "go")
	slot := *d.Agent.WorkspaceRowID
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), ptr("the image could not be pulled")
	})
	e.leaseWaits()
	e.pass()
	r := e.row(d.Agent.AgentID)
	if r.WorkspaceID != nil && *r.WorkspaceID == slot && r.RunState == apigen.AgentRunStateRunning.String() {
		t.Fatalf("still placed on the failed slot: %+v", r)
	}
	if r.ProvisionFailures != 1 {
		t.Fatalf("failures %d", r.ProvisionFailures)
	}
	q := e.payloads(agents.EventRequeued)
	if len(q) != 1 || q[0]["reason"] != agents.RequeuedWorkspaceFailed || !strings.Contains(q[0]["detail"].(string), "the image could not be pulled") {
		t.Fatalf("AgentRequeued %v", q)
	}
}

func TestAnAgentWhoseWorkspacesKeepFailingTheSameWayIsStoppedAndItsItemBlocked(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.ProvisionFailureLimit = 2 })
	d := e.dispatch("w-keeps-failing", "go")
	id := d.Agent.AgentID
	for i := range 2 {
		r := e.row(id)
		if r.WorkspaceID == nil {
			slot := e.slot(apigen.WorkspaceRuntimeStatusStopped.String())
			e.setAgent(id, func(a *store.AgentWorktree) { a.WorkspaceID, a.RunState = &slot, apigen.AgentRunStateRunning.String() })
			r = e.row(id)
		}
		e.setWorkspace(*r.WorkspaceID, func(w *store.Workspace) {
			w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), ptr("the image could not be pulled")
		})
		e.leaseWaits()
		e.pass()
		if i == 0 && e.row(id).RunState == apigen.AgentRunStateStopped.String() {
			t.Fatal("stopped at the first failure")
		}
		if i == 0 {
			// The slot it is kept for is discarded, so the next failure is
			// another slot's.
			if r := e.row(id); r.WorkspaceID != nil {
				e.setAgent(id, func(a *store.AgentWorktree) { a.WorkspaceID, a.RunState = nil, apigen.AgentRunStateQueued.String() })
			}
		}
	}
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("not stopped at the limit: %+v", r)
	}
	if b := e.projects.blocked(); len(b) != 1 || !strings.HasPrefix(b[0], "w-keeps-failing: ") {
		t.Fatalf("blocks %v", b)
	}
}

func TestAStoppedAgentFreesItsSlotAndTheSlotGivesItsLeaseBackAfterTheGrace(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
	id, slot := e.placed("w-release-slot", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	var stops []int64
	e.life.read(func(f *fakeLife) { stops = f.stops })
	if len(stops) != 0 {
		t.Fatal("stopped inside the grace")
	}
	time.Sleep(80 * time.Millisecond)
	e.pass()
	e.life.read(func(f *fakeLife) { stops = f.stops })
	if !slices.Contains(stops, slot) {
		t.Fatalf("the lease was not given back: %v", stops)
	}
	e.leaseWaits()
	next := e.dispatch("w-takes-the-slot", "go")
	if next.Agent.WorkspaceRowID == nil || *next.Agent.WorkspaceRowID != slot {
		t.Fatalf("a stopped agent holds no slot: %+v", next.Agent)
	}
}

// finishedIn is an OBSOLETE, idle RUNNING agent of a DONE item in a RUNNING slot
// whose cleanup check keeps deferring (its work is in a release), as
// qits-3883's agent was (qits-3965).
func (e *env) finishedIn(workID string) (string, int64) {
	e.t.Helper()
	id, slot := e.placed(workID, "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.RunState, a.PendingText = apigen.AgentStateObsolete.String(), ptr("DONE"), apigen.AgentRunStateRunning.String(), nil
	})
	e.cleanupAnswers(`{"clean":true,"delivered":false,"inRelease":[{"repository":"wrapper","branch":"ticket/` + workID + `","commits":1}]}`)
	e.idleLongAgo(id)
	return id, slot
}

func (e *env) starts(slot int64) int {
	n := 0
	e.life.read(func(f *fakeLife) {
		for _, id := range f.starts {
			if id == slot {
				n++
			}
		}
	})
	return n
}

// qits-3965: a stopped slot whose only agent is finished stayed stopped for
// a pass at most; the cleanup sweep started it again for its check, it
// queued for a lease and took the next free one, with nobody to work in it.
func TestAStoppedSlotOfAFinishedAgentIsNeverStartedAgainAndItsAgentDiscardsWithoutForce(t *testing.T) {
	e := newEnv(t)
	id, slot := e.finishedIn("w-finished-stopped")
	e.pass()
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("its work is in a release: the sweep waits")
	}
	// A person stops the slot: no lease, no daemon.
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID, w.TargetID = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
	})
	e.daemon.setLive(slot, false)
	before := e.starts(slot)
	for range 3 {
		e.pass()
	}
	if n := e.starts(slot) - before; n != 0 {
		t.Fatalf("the stopped slot of a finished agent was started again %d time(s)", n)
	}
	if w := e.workspace(slot); w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || w.LeaseID != nil {
		t.Fatalf("the slot queued for a lease: %+v", w)
	}
	a, err := e.svc.Discard(context.Background(), uuid.MustParse(id), false, "alice")
	if err != nil || a.State.String() != apigen.AgentStateRemoved.String() {
		t.Fatalf("a plain discard of a finished agent on a stopped slot: %+v %v", a, err)
	}
}

// qits-3965: a slot whose agents are all finished and idle gives its lease
// back after the grace, as one whose agents are all STOPPED does.
func TestAFinishedAgentsSlotGivesItsLeaseBackAfterTheGrace(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
	id, slot := e.finishedIn("w-finished-release")
	e.pass()
	var stops []int64
	e.life.read(func(f *fakeLife) { stops = f.stops })
	if len(stops) != 0 {
		t.Fatal("stopped inside the grace")
	}
	time.Sleep(80 * time.Millisecond)
	e.pass()
	e.life.read(func(f *fakeLife) { stops = f.stops })
	if !slices.Contains(stops, slot) {
		t.Fatalf("a finished agent's slot did not give its lease back: %v", stops)
	}
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("giving the lease back removes no agent")
	}
}

// A finished agent with a turn to hear keeps its slot.
func TestAFinishedAgentWithATurnToHearKeepsItsSlot(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
	id, slot := e.finishedIn("w-finished-turn")
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = ptr("clean up") })
	e.pass()
	time.Sleep(80 * time.Millisecond)
	e.pass()
	var stops []int64
	e.life.read(func(f *fakeLife) { stops = f.stops })
	if slices.Contains(stops, slot) {
		t.Fatal("the slot of an agent with a turn to hear gave its lease back")
	}
}

func TestDeskMentionsStampTheItemsAgents(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	d := e.dispatch("01a250f3-0000-7000-8000-0000000a0001", "go")
	listener := e.svc.Listeners()[0]
	if listener.ConsumerID != agents.DeskMentionsID || !slices.Equal(listener.Names, []string{agents.NameEntityCommented}) {
		t.Fatalf("listener %+v", listener)
	}
	send := func(payload string) {
		t.Helper()
		f := eventstream.Frame{ID: uuid.NewString(), Name: agents.NameEntityCommented, OccurredAt: time.Now(),
			Payload: payload}
		if err := listener.Handle(context.Background(), pgx.Tx(nil), f); err != nil {
			t.Fatal(err)
		}
		e.idle()
	}
	send(`{"entityId":"01a250f3-0000-7000-8000-0000000a0001","mentions":["alice"]}`)
	if e.row(d.Agent.AgentID).DeskAskedAt != nil {
		t.Fatal("a comment naming no desk stamps nothing")
	}
	send(`{"entityId":"01a250f3-0000-7000-8000-0000000a0001","mentions":[" Desk "],"commentedAt":"2026-12-01T10:00:00Z"}`)
	r := e.row(d.Agent.AgentID)
	if r.DeskAskedAt == nil || !r.DeskAskedAt.Equal(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("deskAskedAt %v", r.DeskAskedAt)
	}
	send(`not json`)
	send(`{"entityId":"01a250f3-0000-7000-8000-0000000a0002","mentions":["desk"]}`)
}

func TestTheLifecyclePortKicksAndReevaluates(t *testing.T) {
	e := newEnv(t)
	var port lifecycle.Agents = e.svc.Port()
	port.Kick()
	port.Unqueued(1, "nothing")
	port.LoginsChanged()
	e.idle()
}

// obsoleteRunningIn is an OBSOLETE but still RUNNING agent of a DONE item,
// idle long enough, whose cleanup check answers body: qits-4159's agent
// (qits-4223).
func (e *env) obsoleteRunningIn(workID, body string) (string, int64) {
	e.t.Helper()
	id, slot := e.placed(workID, "go")
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.RunState, a.PendingText = apigen.AgentStateObsolete.String(), ptr("DONE"), apigen.AgentRunStateRunning.String(), nil
	})
	e.cleanupAnswers(body)
	e.idleLongAgo(id)
	return id, slot
}

func (e *env) stoppedSlots() []int64 {
	var stops []int64
	e.life.read(func(f *fakeLife) { stops = slices.Clone(f.stops) })
	return stops
}

// qits-4223: an idle OBSOLETE agent the sweep leaves in place, its work in a
// release that will never reach main, is stopped, and its slot gives its
// lease back after the grace. Every pass covers it, so one already stuck
// OBSOLETE and RUNNING is caught the same way.
func TestAnIdleObsoleteAgentWhoseWorkIsInAReleaseIsStoppedAndItsSlotGivesItsLeaseBack(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
	id, slot := e.obsoleteRunningIn("w-obsolete-in-release",
		`{"clean":true,"delivered":false,"inRelease":[{"repository":"qits-release-service","branch":"ticket/w-obsolete-in-release","commits":1}]}`)
	e.daemon.forget()
	e.pass()
	r := e.row(id)
	if r.State != apigen.AgentStateObsolete.String() || r.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("an idle obsolete agent left in place keeps running: %+v", r)
	}
	if len(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)) != 1 {
		t.Fatal("its harness was not stopped on its daemon")
	}
	if len(e.daemon.callsTo(http.MethodDelete, id)) != 0 {
		t.Fatal("work in a release was deleted")
	}
	stopped := e.payloads(agents.EventStopped)
	if len(stopped) != 1 || stopped[0]["agentId"] != id || stopped[0]["by"] != "the cleanup sweep" ||
		stopped[0]["previous"] != apigen.AgentRunStateRunning.String() {
		t.Fatalf("AgentStopped %v", stopped)
	}
	if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) == 0 ||
		deferred[len(deferred)-1]["reason"] != agents.DeferredInRelease {
		t.Fatalf("AgentCleanupDeferred %v", deferred)
	}
	if slices.Contains(e.stoppedSlots(), slot) {
		t.Fatal("stopped inside the grace")
	}
	time.Sleep(80 * time.Millisecond)
	e.pass()
	if !slices.Contains(e.stoppedSlots(), slot) {
		t.Fatalf("the slot did not give its lease back: %v", e.stoppedSlots())
	}
	if e.row(id).State != apigen.AgentStateObsolete.String() {
		t.Fatal("giving the lease back removes no agent")
	}
	if n := len(e.payloads(agents.EventStopped)); n != 1 {
		t.Fatalf("stopped %d times", n)
	}
}

// qits-4223: an agent prompted to clean up its leftover work that has not
// worked since is stopped, not left running for good.
func TestAnIdleObsoleteAgentPromptedForLeftoverWorkIsStoppedOnceIdle(t *testing.T) {
	e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
	id, slot := e.obsoleteRunningIn("w-obsolete-leftover",
		`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[]}`)
	e.setAgent(id, func(a *store.AgentWorktree) { a.CleanupPromptedAt = ptr(time.Now().Add(-30 * time.Minute)) })
	e.daemon.forget()
	e.pass()
	r := e.row(id)
	if r.State != apigen.AgentStateObsolete.String() || r.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("a prompted, idle obsolete agent keeps running: %+v", r)
	}
	if len(e.daemon.turns()) != 0 || len(e.daemon.callsTo(http.MethodDelete, id)) != 0 {
		t.Fatal("prompted again or its leftover work deleted")
	}
	if s := e.payloads(agents.EventStopped); len(s) != 1 || s[0]["by"] != "the cleanup sweep" {
		t.Fatalf("AgentStopped %v", s)
	}
	time.Sleep(80 * time.Millisecond)
	e.pass()
	if !slices.Contains(e.stoppedSlots(), slot) {
		t.Fatalf("the slot did not give its lease back: %v", e.stoppedSlots())
	}
}

// qits-4223: a first leftover-work prompt is a turn to hear: the agent gets
// it and is not stopped while it is pending.
func TestAnObsoleteAgentWithLeftoverWorkGetsItsPromptBeforeAnyStop(t *testing.T) {
	e := newEnv(t)
	id, _ := e.obsoleteRunningIn("w-obsolete-first-prompt", `{"clean":false,"dirty":["qits-ci-service"],"unpushed":[]}`)
	e.daemon.forget()
	e.pass()
	r := e.row(id)
	if r.CleanupPromptedAt == nil || r.RunState == apigen.AgentRunStateStopped.String() {
		t.Fatalf("not prompted first: %+v", r)
	}
	if len(e.payloads(agents.EventStopped)) != 0 {
		t.Fatal("stopped before it heard its prompt")
	}
}

// qits-4223: an OBSOLETE agent that is busy, has a turn to hear or was
// active lately keeps running, and its slot keeps its lease.
func TestAnObsoleteAgentThatIsBusyOrHasATurnToHearIsNotStopped(t *testing.T) {
	inRelease := func(w string) string {
		return `{"clean":true,"delivered":false,"inRelease":[{"repository":"wrapper","branch":"ticket/` + w + `","commits":1}]}`
	}
	cases := map[string]func(e *env, id string, slot int64) string{
		"harness busy": func(e *env, id string, slot int64) string {
			e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
			e.idleLongAgo(id)
			return inRelease("w-busy-harness")
		},
		"busy in the background": func(e *env, id string, slot int64) string {
			return `{"clean":false,"busy":true,"dirty":["x"]}`
		},
		"turn pending": func(e *env, id string, slot int64) string {
			e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = ptr("clean up") })
			return inRelease("w-turn-pending")
		},
		"recently active": func(e *env, id string, slot int64) string {
			e.setAgent(id, func(a *store.AgentWorktree) { a.LastActivityAt = ptr(time.Now()) })
			return inRelease("w-recently-active")
		},
	}
	for name, setUp := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(c *configAgents) { c.StoppedSlotReleaseAfter = 50 * time.Millisecond })
			id, slot := e.obsoleteRunningIn("w-not-stopped", inRelease("w-not-stopped"))
			e.cleanupAnswers(setUp(e, id, slot))
			e.pass()
			time.Sleep(80 * time.Millisecond)
			e.pass()
			if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || r.State != apigen.AgentStateObsolete.String() {
				t.Fatalf("touched: %+v", r)
			}
			if len(e.payloads(agents.EventStopped)) != 0 {
				t.Fatal("announced stopped")
			}
			if slices.Contains(e.stoppedSlots(), slot) {
				t.Fatal("its slot gave its lease back")
			}
		})
	}
}

// A cleanup check that cannot be read never cleans up, and the reason is named (qits-4372).
func TestACleanupCheckThatCannotBeReadLeavesTheAgent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-unread-check", "go")
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			return nil, &daemonhost.Unread{Method: "GET", Path: c.path, Status: 200, Err: daemonhost.ErrTooLarge}
		}
		return nil, nil
	})
	const reason = "over the limit of 16777216 bytes"
	_, err := e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
	if r := refusal(t, err, 409); r.Code != agents.CodeUnreachable || !strings.Contains(r.Message, reason) {
		t.Fatalf("%+v", r)
	}
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.ObsoleteAt = apigen.AgentStateObsolete.String(), ptr("VERIFIED"), ptr(time.Now())
	})
	e.idleLongAgo(id)
	e.pass()
	if row := e.row(id); row.State != apigen.AgentStateObsolete.String() || len(e.daemon.callsTo(http.MethodDelete, id)) != 0 {
		t.Fatalf("cleaned up: %+v", row)
	}
	deferred := e.payloads(agents.EventCleanupDeferred)
	if len(deferred) == 0 || !strings.Contains(deferred[len(deferred)-1]["detail"].(string), reason) {
		t.Fatalf("%v", deferred)
	}
	// The force the refusal names stops the harness: its daemon is there.
	if _, err := e.svc.Discard(ctx, uuid.MustParse(id), true, "alice"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(id); row.State != apigen.AgentStateRemoved.String() || len(e.daemon.callsTo(http.MethodDelete, id)) != 1 {
		t.Fatalf("not removed: %+v", row)
	}
}

// The daemon goes by its agent directories, and one that this service forgot would hide the last agent (qits-5499).
func TestTheDaemonIsToldWhenTheLastAgentOfAWorkspaceGoes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	other, _ := e.placed("w-other", "go")
	id, slot := e.obsoleteRunningIn("w-last", `{"clean":true,"delivered":true}`)
	e.setAgent(other, func(a *store.AgentWorktree) { a.WorkspaceID, a.StartedWorkspaceID = &slot, &slot })
	e.cleanupAnswers(`{"clean":false,"dirty":["/workspace/base/nodes","qits (agent gone)"],"whole":true}`)
	discard := func() (string, error) {
		_, err := e.svc.Discard(ctx, uuid.MustParse(id), false, "alice")
		calls := e.daemon.callsTo(http.MethodGet, id+"/cleanup-check")
		return calls[len(calls)-1].query, err
	}
	if query, err := discard(); err == nil || query != "" {
		t.Fatalf("with another agent there the daemon was asked %q: %v", query, err)
	}
	e.setAgent(other, func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })
	query, err := discard()
	if r := refusal(t, err, http.StatusConflict); query != "whole=true" || r.Code != agents.CodeLeftoverWork ||
		!strings.Contains(r.Message, "or the rest of the workspace, which ends with this agent, hold work that never reached the git host: uncommitted changes in /workspace/base/nodes, qits (agent gone)") {
		t.Fatalf("the last one, asked %q: %+v", query, r)
	}
	// The sweep says the same, with the check and with the removal.
	e.cleanupAnswers(`{"clean":true,"delivered":true,"whole":true}`)
	before := len(e.daemon.callsTo(http.MethodGet, id+"/cleanup-check"))
	e.pass()
	if checks := e.daemon.callsTo(http.MethodGet, id+"/cleanup-check")[before:]; len(checks) != 1 || checks[0].query != "whole=true" {
		t.Fatalf("the sweep checked %+v", checks)
	}
	removals := e.daemon.callsTo(http.MethodDelete, id)
	if e.row(id).State != apigen.AgentStateRemoved.String() || len(removals) != 1 || removals[0].query != "whole=true" {
		t.Fatalf("the sweep: %s %+v", e.row(id).State, removals)
	}
}

// retiredStandingFixture creates a standing agent placed and started on its dedicated slot, then
// returns the agent row, slot ID, and the backing standingProjects so tests can retire it.
func retiredStandingFixture(t *testing.T) (*env, *standingProjects, store.AgentWorktree, int64) {
	t.Helper()
	sp := &standingProjects{
		fakeProjects: newProjects(),
		projects: []agents.ProjectDecl{{
			Slug: "qits", Name: "Qits",
			StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "Standing dev"}},
		}},
		repos: map[string][]lifecycle.Repository{
			"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}},
		},
	}
	e := newEnvWith(t, func(s *agents.Service) {
		s.Projects = sp
		s.AgentConfigs = fakeAgentConfigs{prompt: "init"}
	})
	ctx := context.Background()
	e.svc.ReconcileStandingAgents(ctx)
	e.pass()
	active, err := e.q.ListActiveStandingAgents(ctx)
	if err != nil || len(active) != 1 || active[0].WorkspaceID == nil {
		t.Fatalf("standing agent not placed: %+v %v", active, err)
	}
	slot := *active[0].WorkspaceID
	e.up(slot)
	e.pass()
	sa := e.row(active[0].ID.String())
	if sa.StartedWorkspaceID == nil || *sa.StartedWorkspaceID != slot {
		t.Fatalf("standing agent not started on slot %d: %+v", slot, sa)
	}
	return e, sp, sa, slot
}

func TestRetiredStandingWorkspaceWithLeftoverWorkStopsDeletionAndReportsIt(t *testing.T) {
	e, sp, sa, slot := retiredStandingFixture(t)
	e.cleanupAnswers(`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper","branch":"ticket/qits-1","commits":2}],"whole":true}`)

	sp.mu.Lock()
	sp.projects[0].StandingAgents = nil
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()

	// Must NOT be discarded.
	w := e.workspace(slot)
	if w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("dirty retired standing workspace was discarded: %+v", w)
	}
	if w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("expected dirty retired standing workspace to be stopped, got %s", w.RuntimeStatus)
	}
	var stops []int64
	e.life.read(func(f *fakeLife) { stops = append([]int64(nil), f.stops...) })
	if !slices.Contains(stops, slot) {
		t.Fatalf("expected Lifecycle.Stop for slot %d, got %v", slot, stops)
	}
	if errText := deref(w.RuntimeError); !strings.Contains(errText, "qits-ci-service") ||
		!strings.Contains(errText, "2 unpushed commit(s) in wrapper on ticket/qits-1") ||
		!strings.Contains(errText, "qits agents discard --force "+sa.ID.String()) {
		t.Fatalf("unexpected runtime_error: %q", errText)
	}
	deferred := e.payloads(agents.EventCleanupDeferred)
	if len(deferred) != 1 || deferred[0]["reason"] != agents.DeferredLeftoverWorkStopped {
		t.Fatalf("expected single LEFTOVER_WORK_STOPPED event, got %v", deferred)
	}

	// Next pass (now STOPPED with daemon disconnected): stays blocked without clobbering runtime_error or emitting a duplicate event.
	e.daemon.setLive(slot, false)
	e.pass()
	if got := e.payloads(agents.EventCleanupDeferred); len(got) != 1 {
		t.Fatalf("unexpected extra AgentCleanupDeferred after stopping dirty slot: %v", got)
	}
	if deref(e.workspace(slot).RuntimeError) != deref(w.RuntimeError) {
		t.Fatalf("runtime_error overwritten: %q", deref(e.workspace(slot).RuntimeError))
	}
}

func TestRetiredStandingWorkspaceBusyHarnessIsYieldedAndRetriedUntilClean(t *testing.T) {
	e, sp, sa, slot := retiredStandingFixture(t)
	busy := true
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			if busy {
				return answer(200, `{"clean":false,"busy":true,"dirty":["x"]}`), nil
			}
			return answer(200, `{"clean":true,"dirty":[],"unpushed":[],"inRelease":[],"whole":true}`), nil
		}
		return nil, nil
	})
	e.daemon.forget()

	sp.mu.Lock()
	sp.projects[0].StandingAgents = nil
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()

	if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusActive.String() || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
		t.Fatalf("busy retired standing workspace should stay ACTIVE/RUNNING while yielding: %+v", w)
	}
	if yields := e.daemon.callsTo(http.MethodPost, sa.ID.String()+"/yield"); len(yields) < 2 {
		t.Fatalf("expected yield on retirement and again on busy check, got %d", len(yields))
	}
	if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) != 1 || deferred[0]["reason"] != agents.DeferredBusyInBackground {
		t.Fatalf("expected BUSY_IN_BACKGROUND deferred event, got %v", deferred)
	}

	// Once idle and clean, the next pass discards the workspace.
	busy = false
	e.pass()
	if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusAbandoned.String() {
		t.Fatalf("expected clean retired standing workspace to be discarded, got %s", w.Status)
	}
}

func TestRetiredStandingWorkspaceFailsClosedWhenNotWholeOrStopped(t *testing.T) {
	t.Run("not whole", func(t *testing.T) {
		e, sp, _, slot := retiredStandingFixture(t)
		e.cleanupAnswers(`{"clean":true,"dirty":[],"unpushed":[],"inRelease":[],"whole":false}`)
		sp.mu.Lock()
		sp.projects[0].StandingAgents = nil
		sp.mu.Unlock()
		e.svc.ReconcileStandingAgents(context.Background())
		e.idle()
		if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusActive.String() {
			t.Fatalf("non-whole check should fail closed, got %s", w.Status)
		}
		if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) != 1 || deferred[0]["reason"] != agents.DeferredCheckUnanswered {
			t.Fatalf("expected CHECK_UNANSWERED, got %v", deferred)
		}
	})

	t.Run("stopped daemon disconnected", func(t *testing.T) {
		e, sp, sa, slot := retiredStandingFixture(t)
		e.daemon.setLive(slot, false)
		e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String() })

		sp.mu.Lock()
		sp.projects[0].StandingAgents = nil
		sp.mu.Unlock()
		e.svc.ReconcileStandingAgents(context.Background())
		e.idle()

		w := e.workspace(slot)
		if w.Status != apigen.WorkspaceStatusActive.String() {
			t.Fatalf("stopped retired standing workspace was deleted unchecked: %+v", w)
		}
		if errText := deref(w.RuntimeError); !strings.Contains(errText, "daemon is not connected") ||
			!strings.Contains(errText, "qits agents discard --force "+sa.ID.String()) {
			t.Fatalf("unexpected runtime_error on stopped slot: %q", errText)
		}
		if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) != 1 || deferred[0]["reason"] != agents.DeferredDaemonNotConnected {
			t.Fatalf("expected DAEMON_NOT_CONNECTED, got %v", deferred)
		}
		// Deduplicated on subsequent passes.
		e.pass()
		if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) != 1 {
			t.Fatalf("expected deduplicated DAEMON_NOT_CONNECTED, got %v", deferred)
		}
	})

	t.Run("never started is discarded immediately", func(t *testing.T) {
		sp := &standingProjects{
			fakeProjects: newProjects(),
			projects: []agents.ProjectDecl{{
				Slug: "qits", Name: "Qits",
				StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "Standing dev"}},
			}},
			repos: map[string][]lifecycle.Repository{
				"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}},
			},
		}
		e := newEnvWith(t, func(s *agents.Service) {
			s.Projects = sp
			s.AgentConfigs = fakeAgentConfigs{prompt: "init"}
		})
		ctx := context.Background()
		e.svc.ReconcileStandingAgents(ctx)
		e.pass()
		active, _ := e.q.ListActiveStandingAgents(ctx)
		slot := *active[0].WorkspaceID
		// Never started (daemon not live, StartedWorkspaceID == nil).
		sp.mu.Lock()
		sp.projects[0].StandingAgents = nil
		sp.mu.Unlock()
		e.svc.ReconcileStandingAgents(ctx)
		e.idle()
		if w := e.workspace(slot); w.Status != apigen.WorkspaceStatusAbandoned.String() {
			t.Fatalf("never-started retired standing workspace should be discarded immediately, got %s", w.Status)
		}
	})
}

func TestCleanUpRetiredStandingSkipsWorkerWorkspaces(t *testing.T) {
	e := newWorkers(t)
	w, slot := e.atWork()
	// Mark the worker agent REMOVED while leaving the worker row un-ended (no closeWorker yet).
	e.setAgent(w.ID, func(a *store.AgentWorktree) {
		a.State = apigen.AgentStateRemoved.String()
		a.RunState = apigen.AgentRunStateStopped.String()
	})
	// Stop daemon so closeWorker won't discard via another path, and fail the removal announcement to keep worker row open.
	e.daemon.setLive(slot, false)
	if _, err := e.db.Exec(context.Background(), "update worker set ending_at = now(), ending_by = 'alice', ended_at = now() where agent_id = $1", w.ID); err != nil {
		t.Fatal(err)
	}
	e.pass()
	// Worker workspace is marked IsWorkerWorkspace == true, so cleanUpRetiredStanding must not touch it.
	if got := e.workspace(slot); got.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("cleanUpRetiredStanding touched worker workspace %d: %+v", slot, got)
	}
	if deferred := e.payloads(agents.EventCleanupDeferred); len(deferred) != 0 {
		t.Fatalf("cleanUpRetiredStanding emitted deferred event for worker workspace: %v", deferred)
	}
}
