package agents_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java AgentServiceTest: turns, the daemon's frames,
// harness exits, nudges and the stale-idle repair.

// frame sends an activity frame of agent from row's daemon.
func (e *env) frame(row int64, agentID, state, hook string, awaiting *bool) {
	e.t.Helper()
	e.svc.Listener().DaemonFrame(row, daemonproto.AgentActivity{CommandID: ptr("cmd-" + agentID), SessionID: ptr("session-1"),
		State: ptr(state), HookEvent: ptr(hook), At: e.clock().UnixMilli(), AgentID: ptr(agentID), AwaitingInput: awaiting})
	e.idle()
}

func (e *env) clock() time.Time { return time.Now() }

// quiet makes the agent wait for input since ago, with nothing since.
func (e *env) quiet(id string, ago time.Duration) {
	at := time.Now().Add(-ago)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = &at, &at })
}

func TestStoppingTheContainerLeavesItsAgentRunningAndATurnStartsTheSlotAgain(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-stopped-slot", "go")
	var before int
	e.life.read(func(f *fakeLife) { before = len(f.starts) })
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "alice", "stop-container by alice")
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusStopped.String(), nil
	})
	e.daemon.setLive(slot, false)
	e.idle()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("not left RUNNING and forgotten as started: %+v", r)
	}
	e.pass()
	e.pass()
	var starts int
	e.life.read(func(f *fakeLife) { starts = len(f.starts) })
	if starts != before {
		t.Fatal("a RUNNING agent with nothing to hear starts no stopped slot")
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = ptr(`Your wait "ci" timed out.`) })
	e.pass()
	e.life.read(func(f *fakeLife) { starts = len(f.starts) })
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || starts == before {
		t.Fatalf("not started for the turn: %+v, %d starts", r, starts)
	}
}

func TestAWaitingAgentKeepsItsSlotToItselfAndAQueuedAgentGetsItsOwn(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-first", "go")
	e.leaseWaits()
	queued := e.dispatch("w-second", "go")
	if queued.Agent.RunState.String() != apigen.AgentRunStateQueued.String() {
		t.Fatalf("the second agent was placed: %+v", queued.Agent)
	}
	e.quiet(id, time.Hour)
	e.pass()
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || *r.WorkspaceID != slot {
		t.Fatalf("first %+v", r)
	}
	if r := e.row(queued.Agent.AgentID); r.RunState != apigen.AgentRunStateQueued.String() || r.WorkspaceID != nil {
		t.Fatalf("the queued agent was put beside a waiting one: %+v", r)
	}
}

func TestARunningAgentIsStartedAgainAfterAReconnectAndIsNeverStartedTwice(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-reconnect", "go")
	e.daemon.forget()
	e.svc.Listener().DaemonDisconnected(slot)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
	e.idle()
	e.pass()
	e.pass()
	n := 0
	for _, c := range e.daemon.starts() {
		if c.body["agentId"] == id {
			n++
			if _, ok := c.body["instruction"]; ok {
				t.Fatal("an agent with nothing to hear is started with no turn")
			}
		}
	}
	if n != 1 || e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("%d starts, %+v", n, e.row(id))
	}
}

func TestAFrameFromAnotherWorkspacesDaemonChangesNothing(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-foreign-frame", "go")
	before := e.row(id)
	e.frame(9999, id, apigen.AgentActivityStateWaiting.String(), "Stop", ptr(true))
	if after := e.row(id); after.WaitingSince != nil || !after.LastActivityAt.Equal(*before.LastActivityAt) {
		t.Fatalf("a foreign frame wrote %+v", after)
	}
}

func TestAnActivityFrameStoresTheSessionAndTheWaitingFlip(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-activity", "go")
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentActivity{CommandID: ptr("c"), SessionID: ptr("session-2"), State: ptr("WAITING"),
		HookEvent: ptr("Stop"), At: time.Now().UnixMilli(), AgentID: ptr(id), AwaitingInput: ptr(true)})
	e.idle()
	r := e.row(id)
	if r.SessionID == nil || *r.SessionID != "session-2" || r.WaitingSince == nil {
		t.Fatalf("row %+v", r)
	}
	reports := e.projects.reports()
	if len(reports) == 0 || !reports[len(reports)-1].Waiting.Waiting || reports[len(reports)-1].workID != "w-activity" {
		t.Fatalf("reports %+v", reports)
	}
	changed := e.payloads(agents.EventActivityChanged)
	if len(changed) != 1 || changed[0]["projectId"] != "qits" || changed[0]["waitingSince"] == nil {
		t.Fatalf("AgentActivityChanged %v", changed)
	}
	a, _ := e.svc.Get(context.Background(), uuid.MustParse(id))
	if a.Activity == nil || a.Activity.String() != "WAITING" {
		t.Fatalf("activity %v", a.Activity)
	}
	if got := e.svc.AgentActivity(slot); got == nil || *got != "WAITING" {
		t.Fatalf("the workspace's rollup %v", got)
	}
	e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
	if e.row(id).WaitingSince != nil {
		t.Fatal("the waiting flag is not cleared")
	}
	if got := e.svc.AgentActivity(slot); got == nil || *got != "BUSY" {
		t.Fatalf("the workspace's rollup %v", got)
	}
}

func TestAKilledHarnessOfARunningAgentIsResumedOnItsSessionOnceWithinTheWindow(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-killed", "go")
	exit := func(stoppedBy string, code int) {
		e.svc.Listener().DaemonFrame(slot, daemonproto.AgentHarnessExit{AgentID: ptr(id), CommandID: ptr("c"),
			Status: ptr("FAILED"), ExitCode: &code, StoppedBy: &stoppedBy})
		e.idle()
	}
	exit(agents.StoppedBySelf, 0)
	if e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatal("a clean exit is not resumed")
	}
	e.daemon.forget()
	exit(agents.StoppedByKilled, 137)
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("a killed harness is put back: %+v", r)
	}
	if s := e.daemon.starts(); len(s) != 1 || s[0].body["sessionId"] != "session-1" {
		t.Fatalf("not resumed on its session: %v", s)
	}
	if len(e.payloads(agents.EventHarnessExited)) != 2 {
		t.Fatalf("events %v", e.events())
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateRunning.String() })
	exit(agents.StoppedBySelf, 1)
	if e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatal("a second unasked exit of the same session within the window is not put back")
	}
}

func TestAStoppedAgentStaysStoppedAndADaemonFrameNeverResumesIt(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-stays-stopped", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
	code := 137
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentHarnessExit{AgentID: ptr(id), ExitCode: &code, StoppedBy: ptr(agents.StoppedByKilled)})
	e.idle()
	e.pass()
	if e.row(id).RunState != apigen.AgentRunStateStopped.String() {
		t.Fatal("a frame woke a stopped agent")
	}
}

func TestAPushedBranchIsRecordedOnItsAgent(t *testing.T) {
	e := newEnv(t)
	e.projects.repos = []lifecycle.Repository{{ID: "shared-id", Name: "shared", ProjectSlug: "qits"}} // as a list names them
	id, slot := e.placed("w-push", "go")
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentBranchPushed{AgentID: ptr(id), Repository: ptr("invoices"),
		Branch: ptr("ticket/w-push"), SHA: ptr("abc")})
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentBranchPushed{AgentID: ptr(id), Repository: ptr("elsewhere"),
		Branch: ptr("ticket/w-push")})
	e.svc.Listener().DaemonFrame(slot, daemonproto.AgentBranchPushed{AgentID: ptr(id), Repository: ptr("shared"),
		Branch: ptr("ticket/w-push"), SHA: ptr("def")})
	e.idle()
	a, _ := e.svc.Get(context.Background(), uuid.MustParse(id))
	kept, err := e.q.ListAgentBranchesOfAgents(context.Background(), []uuid.UUID{uuid.MustParse(id)})
	if err != nil || len(a.Branches) != 2 || a.Branches[0].Branch != "ticket/w-push" || len(kept) != 2 {
		t.Fatalf("branches %+v, stored %+v, %v", a.Branches, kept, err)
	}
	slices.SortFunc(kept, func(x, y store.AgentBranch) int { return strings.Compare(*x.Sha, *y.Sha) })
	if *kept[0].RepositoryID != repoID || *kept[0].Sha != "abc" || *kept[1].RepositoryID != "shared-id" || *kept[1].Sha != "def" {
		t.Fatalf("stored %+v", kept)
	}
}

func TestAQuietDispatchedAgentIsNudgedAndEachNudgeWaitsTwiceAsLong(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-nudge", "go")
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
	nudged := func() int32 { return e.row(id).NudgeCount }
	e.quiet(id, 19*time.Minute)
	e.pass()
	if nudged() != 0 {
		t.Fatal("nudged before the quiet time")
	}
	e.quiet(id, 21*time.Minute)
	e.pass()
	if nudged() != 1 || !slices.Contains(e.daemon.turns(), agents.NudgeText("w-nudge")) {
		t.Fatalf("not nudged once: %d %v", nudged(), e.daemon.turns())
	}
	if p := e.payloads(agents.EventNudged); len(p) != 1 || p[0]["reason"] != agents.NudgedIdle {
		t.Fatalf("AgentNudged %v", p)
	}
	e.pass()
	if nudged() != 1 {
		t.Fatal("nudged twice in a row with no quiet between")
	}
	e.quiet(id, 39*time.Minute)
	e.pass()
	if nudged() != 1 {
		t.Fatal("the second nudge waits twice as long")
	}
	e.quiet(id, 41*time.Minute)
	e.pass()
	e.quiet(id, 81*time.Minute)
	e.pass()
	if nudged() != 3 {
		t.Fatalf("%d nudges", nudged())
	}
	e.quiet(id, 1000*time.Minute)
	e.pass()
	if nudged() != 3 {
		t.Fatal("no nudge past the limit")
	}
	if _, err := e.svc.DeliverToWork(context.Background(), "w-nudge", "news", false); err != nil {
		t.Fatal(err)
	}
	if nudged() != 0 {
		t.Fatal("a delivery resets the count")
	}
}

func TestNudgesSkipWhatIsNotIdleWork(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-no-nudge", "go")
	cases := map[string]func(a *store.AgentWorktree){
		"pending text":       func(a *store.AgentWorktree) { a.PendingText = ptr("x") },
		"a closed item":      func(a *store.AgentWorktree) { a.EntityStatus = ptr("DONE") },
		"between phases":     func(a *store.AgentWorktree) { a.EntityStatus = ptr("REFINED") },
		"obsolete":           func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() },
		"a person's block":   func(a *store.AgentWorktree) { a.EntityBlocked, a.BlockSource = ptr(true), ptr("EXPLICIT") },
		"a refused start":    func(a *store.AgentWorktree) { a.StartRefusal = ptr("no") },
		"no turn ended":      func(a *store.AgentWorktree) { a.WaitingSince = nil },
		"zero nudges set":    nil,
		"an open wait holds": nil,
	}
	for name, change := range cases {
		if change == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			e.quiet(id, 2*time.Hour)
			e.setAgent(id, func(a *store.AgentWorktree) {
				a.State, a.EntityStatus, a.PendingText, a.EntityBlocked, a.BlockSource, a.StartRefusal, a.NudgeCount =
					apigen.AgentStateActive.String(), ptr("IMPLEMENTING"), nil, ptr(false), nil, nil, 0
				change(a)
			})
			e.pass()
			if e.row(id).NudgeCount != 0 {
				t.Fatalf("%s was nudged", name)
			}
		})
	}
	_, err := e.db.Exec(context.Background(), `insert into agent_wait (id, agent_id, label, created_at) values ($1, $2, 'ci', now())`,
		uuid.New(), id)
	if err != nil {
		t.Fatal(err)
	}
	e.quiet(id, 2*time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus, a.PendingText, a.EntityBlocked, a.BlockSource, a.StartRefusal = apigen.AgentStateActive.String(), ptr("IMPLEMENTING"), nil, ptr(false), nil, nil
	})
	e.pass()
	if e.row(id).NudgeCount != 0 {
		t.Fatal("an agent with an open wait was nudged")
	}
	off := newEnv(t, func(c *configAgents) { c.NudgeAfter = 0 })
	other, _ := off.placed("w-nudge-off", "go")
	off.quiet(other, 10*time.Hour)
	off.pass()
	if off.row(other).NudgeCount != 0 {
		t.Fatal("a zero quiet time switches nudging off")
	}
}

func TestAnAgentThatBlockedItsOwnItemWithNoWaitIsNudgedToDeclareOne(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-self-blocked", "go")
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
	subject := *e.row(id).CommissionedTokenSubject
	if _, err := e.svc.MarkBlocked(context.Background(), "w-self-blocked", true, ptr("EXPLICIT"), &subject); err != nil {
		t.Fatal(err)
	}
	e.quiet(id, time.Hour)
	e.pass()
	if !slices.Contains(e.daemon.turns(), agents.SelfBlockedNudgeText("w-self-blocked")) {
		t.Fatalf("turns %v", e.daemon.turns())
	}
	if p := e.payloads(agents.EventNudged); len(p) != 1 || p[0]["reason"] != agents.NudgedSelfBlocked {
		t.Fatalf("AgentNudged %v", p)
	}
	r := e.row(id)
	if r.BlockAuthor == nil || *r.BlockAuthor != subject || r.BlockedAt == nil {
		t.Fatalf("the mark stores the block author: %+v", r)
	}
	if _, err := e.svc.MarkBlocked(context.Background(), "w-self-blocked", true, ptr("EXPLICIT"), nil); err != nil {
		t.Fatal(err)
	}
	if e.row(id).BlockAuthor != nil {
		t.Fatal("a mark naming nobody clears the author")
	}
}

func TestUnmetNeedsBlockIsNotTreatedAsExplicitOrSelfBlock(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-unmet-needs", "go")
	e.setAgent(id, func(a *store.AgentWorktree) { a.EntityStatus = ptr("IMPLEMENTING") })
	subject := *e.row(id).CommissionedTokenSubject

	// UNMET_NEEDS never stamps BlockedAt, never triggers BLOCKED_NO_DESK, and never triggers SelfBlockedNudgeText.
	if _, err := e.svc.MarkBlocked(context.Background(), "w-unmet-needs", true, ptr("UNMET_NEEDS"), &subject); err != nil {
		t.Fatal(err)
	}
	if r := e.row(id); r.BlockedAt != nil || r.AttentionCode != nil {
		t.Fatalf("UNMET_NEEDS should not stamp BlockedAt or set attention: %+v", r)
	}
	e.quiet(id, time.Hour)
	e.pass()
	if slices.Contains(e.daemon.turns(), agents.SelfBlockedNudgeText("w-unmet-needs")) {
		t.Fatalf("UNMET_NEEDS must not emit SelfBlockedNudgeText: %v", e.daemon.turns())
	}
	if p := e.payloads(agents.EventNudged); len(p) != 1 || p[0]["reason"] != agents.NudgedIdle {
		t.Fatalf("expected ordinary idle nudge, got AgentNudged %v", p)
	}
	if r := e.row(id); deref(r.AttentionCode) == apigen.AttentionCodeBlockedNoDesk.String() {
		t.Fatalf("UNMET_NEEDS must not trigger BLOCKED_NO_DESK: %+v", r)
	}

	// Moving from EXPLICIT (with BlockedAt) to UNMET_NEEDS clears BlockedAt and BLOCKED_NO_DESK.
	if _, err := e.svc.MarkBlocked(context.Background(), "w-unmet-needs", true, ptr("EXPLICIT"), ptr("anna")); err != nil {
		t.Fatal(err)
	}
	if e.row(id).BlockedAt == nil {
		t.Fatal("EXPLICIT block did not stamp BlockedAt")
	}
	old := time.Now().Add(-time.Hour)
	e.setAgent(id, func(a *store.AgentWorktree) { a.BlockedAt = &old })
	e.svc.ReevaluateAll(context.Background())
	if got := deref(e.row(id).AttentionCode); got != apigen.AttentionCodeBlockedNoDesk.String() {
		t.Fatalf("EXPLICIT block attention = %q, want BLOCKED_NO_DESK", got)
	}
	if _, err := e.svc.MarkBlocked(context.Background(), "w-unmet-needs", true, ptr("UNMET_NEEDS"), nil); err != nil {
		t.Fatal(err)
	}
	if r := e.row(id); r.BlockedAt != nil || deref(r.AttentionCode) == apigen.AttentionCodeBlockedNoDesk.String() {
		t.Fatalf("transitioning EXPLICIT -> UNMET_NEEDS should clear BlockedAt and BLOCKED_NO_DESK: %+v", r)
	}
}

func TestAnIdleAgentWithNoTurnEndedReportIsRepaired(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-stale", "go")
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "SessionStart", nil)
	old := time.Now().Add(-66 * time.Minute)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, &old })
	e.pass()
	r := e.row(id)
	if r.WaitingSince == nil {
		t.Fatalf("not repaired: %+v", r)
	}
	reports := e.projects.reports()
	if len(reports) == 0 || reports[len(reports)-1].Cause != "StaleIdle" {
		t.Fatalf("reports %+v", reports)
	}
}

func TestAStaleIdleRepairNeedsAnIdleReadingAndTheGrace(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-not-stale", "go")
	old := time.Now().Add(-66 * time.Minute)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, &old })
	e.pass()
	if e.row(id).WaitingSince != nil {
		t.Fatal("an agent with no reading is repaired")
	}
	e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", nil)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, &old })
	e.pass()
	if e.row(id).WaitingSince != nil {
		t.Fatal("a busy agent is repaired")
	}
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", nil)
	recent := time.Now().Add(-10 * time.Minute)
	e.setAgent(id, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, &recent })
	e.pass()
	if e.row(id).WaitingSince != nil {
		t.Fatal("an agent quiet for less than the grace is repaired")
	}
}

func TestAPlatformDeliveryNeverWakesAStoppedAgent(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-oom", "go")
	_, _ = e.svc.Stop(context.Background(), uuid.MustParse(id), "alice")
	e.svc.Port().Deliver(context.Background(), id, "Your harness ran out of memory.")
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || r.PendingText == nil || !strings.Contains(*r.PendingText, "memory") {
		t.Fatalf("row %+v", r)
	}
}

// qits-4237: a restart of an agent whose workspace stopped under it starts
// that workspace again, with no daemon to stop a harness on.
func TestRestartingAnAgentWhoseWorkspaceStoppedStartsTheWorkspace(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-restart-parked", "go")
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "alice", "stop-container by alice")
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusStopped.String(), nil
	})
	e.daemon.setLive(slot, false)
	e.idle()
	var before int
	e.life.read(func(f *fakeLife) { before = len(f.starts) })
	a, err := e.svc.Restart(context.Background(), uuid.MustParse(id), "alice")
	if err != nil || a.RunState.String() != apigen.AgentRunStateRunning.String() {
		t.Fatalf("%+v %v", a, err)
	}
	var starts int
	e.life.read(func(f *fakeLife) { starts = len(f.starts) })
	if starts == before {
		t.Fatal("the restart did not start the workspace")
	}
}

// A workspace placed through nodes-control never waits QUEUED for a slot of qits-system, so a queued
// workspace row does not hold a queued agent back from a new workspace (qits-5341, qits-5398).
func TestALeaseWaitingDoesNotHoldBackAWorkspaceOnNodes(t *testing.T) {
	e := newEnv(t)
	e.placed("w-first", "go")
	e.slotOf("other", apigen.WorkspaceRuntimeStatusQueued.String())
	d := e.dispatch("w-second", "go")
	e.pass()
	if r := e.row(d.Agent.AgentID); r.RunState != apigen.AgentRunStateRunning.String() || r.WorkspaceID == nil {
		t.Fatalf("the agent waits for a slot: %+v", r)
	}
}

// The live stream names the agent for each of its events, also for one that is
// busy, and without a bus (qits-5603).
func TestTheLiveStreamNamesTheAgentThatChanged(t *testing.T) {
	e := newEnv(t)
	pages, live := feedtest.Listen(t)
	id, slot := e.placed("w-live", "go")
	e.svc.Feed, e.svc.Bus = pages, nil
	e.frame(slot, id, apigen.AgentActivityStateWaiting.String(), "Stop", ptr(true))
	live.Hears(id)
	live.Forget()
	e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
	live.Hears(id)
}
