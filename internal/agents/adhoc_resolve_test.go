package agents_test

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	leftCheck     = `{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper","branch":"external/fox","commits":2}]}`
	resolvedCheck = `{"clean":true,"dirty":[],"unpushed":[]}`
	runsCheck     = `{"clean":true,"dirty":[],"unpushed":[],"busy":true}`
)

// resolving is an idle ad-hoc agent whose daemon finds what check holds, and answers a message with message.
type resolving struct {
	*env
	a              agents.AdhocAgent
	check, message atomic.Value
}

func newResolving(t *testing.T) *resolving {
	t.Helper()
	r := &resolving{env: newAdhocEnv(t)}
	r.a = r.runningAdhoc("fox")
	r.check.Store(leftCheck)
	r.message.Store(`{"state":"TAKEN"}`)
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case strings.HasSuffix(c.path, "/cleanup-check"):
			return answer(200, r.check.Load().(string)), nil
		case c.body["messageId"] != nil:
			return answer(200, r.message.Load().(string)), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})
	r.quiet(r.a.AgentID, time.Minute)
	r.frame(r.a.Workspace.ID, r.a.AgentID, "IDLE", "Stop", ptr(true))
	return r
}

func (r *resolving) ask() apigen.AskedAdhocRemoval {
	r.t.Helper()
	out, err := r.svc.ResolveAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", "alice")
	if err != nil {
		r.t.Fatal(err)
	}
	r.idle()
	return out
}

// works and ends are the frames of the agent's turn.
func (r *resolving) works() {
	r.frame(r.a.Workspace.ID, r.a.AgentID, "BUSY", "UserPromptSubmit", ptr(false))
}
func (r *resolving) ends() { r.frame(r.a.Workspace.ID, r.a.AgentID, "IDLE", "Stop", ptr(true)) }

// longAgo makes the removal, and what the agent did, older by the hour.
func (r *resolving) longAgo() {
	r.t.Helper()
	if _, err := r.db.Exec(context.Background(), `update agent_worktree set removal_asked_at = removal_asked_at - interval '1 hour',
		waiting_since = waiting_since - interval '1 hour', last_activity_at = last_activity_at - interval '1 hour'`); err != nil {
		r.t.Fatal(err)
	}
}

func (r *resolving) stays(because string) {
	r.t.Helper()
	v := r.adhocOf(r.a.AgentID)
	if v.Removal == nil || !strings.Contains(v.Removal.KeptBecause, because) {
		r.t.Fatalf("removal %+v, want it to stay because %q", v.Removal, because)
	}
	if n := len(r.payloads(agents.EventRemoved)); n != 0 {
		r.t.Fatalf("%d removals", n)
	}
}

func TestAnAdhocAgentResolvesItsWorkAndIsRemoved(t *testing.T) {
	r := newResolving(t)
	out := r.ask()
	if out.Removed != nil || out.Agent == nil || out.Agent.Removal == nil || out.Agent.Removal.KeptBecause != "" {
		t.Fatalf("%+v", out)
	}
	r.pass()
	said := r.daemon.turns()
	if len(said) != 1 || !strings.Contains(said[0], "uncommitted changes in qits-ci-service; 2 unpushed commit(s) in wrapper on external/fox") ||
		!strings.Contains(said[0], "external/fox-<topic>") {
		t.Fatalf("told %q", said)
	}
	// Idle since before it was told, and at work: neither is the end of its turn.
	r.check.Store(resolvedCheck)
	r.pass()
	r.works()
	r.pass()
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateActive.String() {
		t.Fatal("removed before its turn ended")
	}
	r.ends()
	r.pass()
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("not removed: %+v", row)
	}
	// As a removal by hand: qits-projects frees its items, and the CLI may delete the files.
	gone := r.payloads(agents.EventRemoved)
	if len(gone) != 1 || gone[0]["reason"] != agents.RemovedDiscarded || gone[0]["discardedBy"] != "alice" {
		t.Fatalf("AgentRemoved %v", gone)
	}
	if w := r.workspace(r.a.Workspace.ID); w.Status != apigen.WorkspaceStatusAbandoned.String() || w.RemovedByLeaderAt == nil {
		t.Fatalf("workspace %+v", w)
	}
	for _, c := range r.daemon.callsTo(http.MethodDelete, r.a.AgentID) {
		if strings.Contains(c.query, "force") {
			t.Fatalf("removed by force: %+v", c)
		}
	}
}

func TestAnAdhocAgentWithNothingLeftIsRemovedAtOnce(t *testing.T) {
	r := newResolving(t)
	r.check.Store(resolvedCheck)
	if out := r.ask(); out.Removed == nil || !out.Removed.WorkspaceRemoved || out.Agent != nil {
		t.Fatalf("%+v", out)
	}
}

func TestAnAdhocAgentThatStillHasWorkStays(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	r.ends()
	r.pass()
	r.stays("still has work that is not pushed: uncommitted changes in qits-ci-service")
	// It is over: clean later, it is not removed, and it is told nothing more.
	r.check.Store(resolvedCheck)
	r.pass()
	r.stays("still has work")
	if said := r.daemon.turns(); len(said) != 1 {
		t.Fatalf("told %q", said)
	}
	// Asked again, it begins anew.
	r.check.Store(leftCheck)
	if out := r.ask(); out.Agent.Removal.KeptBecause != "" {
		t.Fatalf("%+v", out.Agent.Removal)
	}
}

func TestAnAdhocAgentThatCannotBeAskedStays(t *testing.T) {
	r := newResolving(t)
	ctx := context.Background()
	r.daemon.setLive(r.a.Workspace.ID, false)
	_, err := r.svc.ResolveAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice")
	if got := refusal(t, err, 409); got.Code != agents.CodeUnreachable {
		t.Fatalf("%+v", got)
	}
	r.daemon.setLive(r.a.Workspace.ID, true)
	r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() })
	_, err = r.svc.ResolveAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice")
	if got := refusal(t, err, 409); got.Code != agents.CodeAdhocCannotResolve || !strings.Contains(got.Message, "it is stopped") {
		t.Fatalf("%+v", got)
	}
	r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateRunning.String() })
	if _, err := r.db.Exec(ctx, "update agent_worktree set usage_limit_since = now(), usage_limit_window = 'WEEKLY'"); err != nil {
		t.Fatal(err)
	}
	_, err = r.svc.ResolveAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice")
	if got := refusal(t, err, 409); got.Code != agents.CodeAdhocCannotResolve || !strings.Contains(got.Message, "the weekly limit") {
		t.Fatalf("%+v", got)
	}
	if v := r.adhocOf(r.a.AgentID); v.Removal != nil || len(r.daemon.turns()) != 0 {
		t.Fatalf("a refusal began something: %+v", v.Removal)
	}
	if _, err := r.svc.ResolveAdhoc(ctx, agents.AdhocPerson(bob), "fox", "bob"); err == nil {
		t.Fatal("another person's agent")
	}
}

func TestAnAdhocAgentThatStopsBeforeItIsDoneStays(t *testing.T) {
	r := newResolving(t)
	r.message.Store(`{"state":"HELD","reason":"WORKING"}`)
	r.ask()
	r.pass()
	if _, err := r.svc.StopAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	r.pass()
	r.stays("it was stopped before it was done")
	if row := r.row(r.a.AgentID); row.PendingText != nil {
		t.Fatalf("its next start would begin with %q", *row.PendingText)
	}
}

func TestAnAdhocAgentThatDoesNotHearStaysAndSaysWhy(t *testing.T) {
	for reason, want := range map[string]string{"DRAFT": "its input line has text that is not sent",
		"DIALOG": "a dialog in its terminal waits", "MENU": "a menu is open", "NOTIFICATIONS_BLOCKED": "notifications are blocked"} {
		t.Run(reason, func(t *testing.T) {
			r := newResolving(t)
			r.message.Store(`{"state":"HELD","reason":"` + reason + `"}`)
			r.ask()
			r.pass()
			if v := r.adhocOf(r.a.AgentID); v.Removal == nil || v.Removal.KeptBecause != "" || v.MessageHeldReason != reason {
				t.Fatalf("too early: %+v", v)
			}
			r.longAgo()
			r.svc.FreeSince(r.row(r.a.AgentID), time.Now().Add(-time.Hour))
			r.pass()
			r.stays(want)
			// Its daemon has the message and types it some day, so the agent hears after it that it stays.
			if row := r.row(r.a.AgentID); row.PendingText == nil || !strings.HasSuffix(*row.PendingText, "and go on as before.</q.n>") {
				t.Fatalf("pending %v", row.PendingText)
			}
		})
	}
}

func TestAnAskedRemovalWaitsForALongTurnAndForTheBackground(t *testing.T) {
	r := newResolving(t)
	r.message.Store(`{"state":"HELD","reason":"WORKING"}`)
	r.works()
	r.check.Store(runsCheck)
	if out := r.ask(); out.Agent == nil {
		t.Fatalf("a busy agent: %+v", out)
	}
	r.longAgo()
	r.pass()
	if v := r.adhocOf(r.a.AgentID); v.Removal == nil || v.Removal.KeptBecause != "" {
		t.Fatalf("%+v", v.Removal)
	}
	r.message.Store(`{"state":"TAKEN"}`)
	r.ends()
	r.pass()
	r.works()
	r.ends()
	r.pass() // idle, and something still runs in the background
	if v := r.adhocOf(r.a.AgentID); v.Removal == nil || v.Removal.KeptBecause != "" {
		t.Fatalf("%+v", v.Removal)
	}
	r.check.Store(resolvedCheck)
	r.pass()
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("not removed: %+v", row)
	}
}

func TestAnAskedRemovalIsCalledOff(t *testing.T) {
	ctx := context.Background()
	t.Run("before the agent heard of it", func(t *testing.T) {
		r := newResolving(t)
		r.daemon.setLive(r.a.Workspace.ID, true)
		r.ask()
		r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { // as before the pass that says it
			prompt := *r.row(r.a.AgentID).RemovalPrompt
			a.PendingText = ptr("first\n\n" + prompt + "\n\nlast")
			a.SaidID, a.SaidText, a.SaidAt = nil, nil, nil
		})
		if err := r.svc.CallOffRemoval(ctx, uuid.MustParse(r.a.AgentID)); err != nil {
			t.Fatal(err)
		}
		if row := r.row(r.a.AgentID); *row.PendingText != "first\n\nlast" || row.RemovalAskedAt != nil {
			t.Fatalf("%+v", row)
		}
	})
	t.Run("after it", func(t *testing.T) {
		r := newResolving(t)
		r.ask()
		r.pass()
		r.works()
		v, err := r.svc.KeepAdhoc(ctx, agents.AdhocPerson(alice), "fox")
		if err != nil || v.Removal != nil {
			t.Fatalf("%+v %v", v.Removal, err)
		}
		r.ends()
		r.check.Store(resolvedCheck)
		r.pass()
		r.pass()
		if row := r.row(r.a.AgentID); row.State != apigen.AgentStateActive.String() {
			t.Fatal("removed all the same")
		}
		if said := r.daemon.turns(); len(said) != 2 || !strings.HasPrefix(said[1], "<q.n>The removal is called off") || !strings.HasSuffix(said[1], "</q.n>") {
			t.Fatalf("told %q", said)
		}
	})
	t.Run("only by its leader", func(t *testing.T) {
		r := newResolving(t)
		r.ask()
		if _, err := r.svc.KeepAdhoc(ctx, agents.AdhocPerson(bob), r.a.AgentID); err == nil {
			t.Fatal("bob kept alice's agent")
		}
	})
}

func TestAnAskedRemovalSurvivesARestartOfTheService(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	r.check.Store(runsCheck) // so that this one does not remove it yet
	r.ends()
	r.check.Store(resolvedCheck)
	next := r.otherInstance()
	next.Reconcile(context.Background())                                                    // it follows the harness that runs
	next.Listener().DaemonFrame(r.a.Workspace.ID, r.said(time.Now(), "IDLE", "Stop", true)) // as a daemon does when it connects again
	next.Reconcile(context.Background())
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("not removed: %+v", row)
	}
}

// said is a frame of the agent at at, by the clock of its machine.
func (r *resolving) said(at time.Time, state, hook string, awaiting bool) daemonproto.AgentActivity {
	return daemonproto.AgentActivity{CommandID: ptr("cmd-" + r.a.AgentID), SessionID: ptr("session-1"), State: ptr(state), HookEvent: ptr(hook),
		At: at.UnixMilli(), AgentID: ptr(r.a.AgentID), AwaitingInput: ptr(awaiting)}
}

// asks opens a question or a permission dialog in the agent's turn.
func (r *resolving) asks() {
	f := r.said(time.Now(), "WAITING", "Notification", true)
	f.DialogSince = ptr(time.Now().UnixMilli())
	r.sent(r.a.Workspace.ID, f)
}

func (r *resolving) goesOn(what string) {
	r.t.Helper()
	if v := r.adhocOf(r.a.AgentID); v.Removal == nil || v.Removal.KeptBecause != "" {
		r.t.Fatalf("%s: %+v", what, v.Removal)
	}
}

func (r *resolving) gone() bool { return r.row(r.a.AgentID).State == apigen.AgentStateRemoved.String() }

func TestAnOpenQuestionHoldsAnAskedRemoval(t *testing.T) {
	for name, check := range map[string]string{"nothing left": resolvedCheck, "work left": leftCheck} {
		t.Run(name, func(t *testing.T) {
			r := newResolving(t)
			r.ask()
			r.pass()
			r.works()
			r.asks()
			r.check.Store(check)
			r.pass()
			r.goesOn("a question is open")
			if at := r.row(r.a.AgentID).RemovalIdleAt; at != nil {
				t.Fatalf("a question ended the turn at %v", at)
			}
			if n := len(r.daemon.callsTo(http.MethodDelete, r.a.AgentID)); n != 0 {
				t.Fatalf("%d removals on the daemon", n)
			}
			r.later(11 * time.Minute)
			r.pass()
			r.stays("a dialog in its terminal waits for an answer")
		})
	}
	t.Run("asked for while it is open", func(t *testing.T) {
		r := newResolving(t)
		r.works()
		r.asks()
		r.check.Store(resolvedCheck)
		if out := r.ask(); out.Removed != nil || r.gone() {
			t.Fatalf("removed with its question open: %+v", out)
		}
		r.goesOn("a question is open")
	})
}

// atCheck and atRemoval do something while the daemon answers the check before the removal, or the removal.
func (r *resolving) during(method string, do func()) {
	var once atomic.Bool
	was := r.check.Load().(string)
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		is := c.method == method && (strings.HasSuffix(c.path, "/cleanup-check") || strings.HasSuffix(c.path, r.a.AgentID))
		if is && (method == http.MethodDelete) == !strings.HasSuffix(c.path, "/cleanup-check") && once.CompareAndSwap(false, true) {
			do()
		}
		switch {
		case strings.HasSuffix(c.path, "/cleanup-check"):
			return answer(200, was), nil
		case c.body["messageId"] != nil:
			return answer(200, `{"state":"TAKEN"}`), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})
}

// Another instance of the service has the call while this one removes the agent. Whichever is first wins.
func TestAnAskedRemovalAndAnotherCallNeverBothSucceed(t *testing.T) {
	ctx := context.Background()
	for name, act := range map[string]func(r *resolving, s *agents.Service) error{
		"keep": func(r *resolving, s *agents.Service) error {
			_, err := s.KeepAdhoc(ctx, agents.AdhocPerson(alice), r.a.AgentID)
			return err
		},
		"a message": func(r *resolving, s *agents.Service) error {
			_, err := s.Deliver(ctx, uuid.MustParse(r.a.AgentID), "one more thing", false, "alice")
			return err
		},
		"an assignment": func(r *resolving, s *agents.Service) error { return r.assigned(s) },
		"a start": func(r *resolving, s *agents.Service) error {
			if _, err := s.StopAdhoc(ctx, agents.AdhocPerson(alice), r.a.AgentID, "", "alice"); err != nil {
				return err
			}
			_, err := s.StartAdhoc(ctx, agents.AdhocPerson(alice), r.a.AgentID, "alice")
			return err
		},
	} {
		for when, method := range map[string]string{"during the check": http.MethodGet, "during the removal": http.MethodDelete} {
			t.Run(name+" "+when, func(t *testing.T) {
				r := newResolving(t)
				r.ask()
				r.pass()
				r.works()
				r.check.Store(runsCheck)
				r.ends()
				r.check.Store(resolvedCheck)
				var err error
				done := false
				r.during(method, func() { err, done = act(r, r.otherInstance()), true })
				r.pass()
				if !done {
					t.Fatal("the pass did not come so far")
				}
				if (err == nil) == r.gone() {
					t.Fatalf("answered %v, and it is removed: %v", err, r.gone())
				}
				if method == http.MethodDelete && err == nil || method == http.MethodGet && err != nil {
					t.Fatalf("the later one won: %v", err)
				}
				if row := r.row(r.a.AgentID); name == "a message" && err == nil && len(r.daemon.turns()) < 2 && (row.PendingText == nil || !strings.Contains(*row.PendingText, "one more thing")) {
					t.Fatal("the message is lost")
				}
			})
		}
	}
}

func TestTwoInstancesRemoveAnAgentOnce(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	r.check.Store(runsCheck)
	r.ends()
	r.check.Store(resolvedCheck)
	next := r.otherInstance()
	next.Reconcile(context.Background())
	next.Listener().DaemonFrame(r.a.Workspace.ID, r.said(time.Now(), "IDLE", "Stop", true))
	r.during(http.MethodDelete, func() { next.Reconcile(context.Background()) })
	r.pass()
	if n := len(r.payloads(agents.EventRemoved)); n != 1 || !r.gone() {
		t.Fatalf("%d removals", n)
	}
	if n := len(r.daemon.callsTo(http.MethodDelete, r.a.AgentID)); n != 1 {
		t.Fatalf("%d removals on the daemon", n)
	}
}

// The instance that had claimed the agent died.
func TestAClaimedRemovalIsTakenOver(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	r.check.Store(runsCheck)
	r.ends()
	r.check.Store(resolvedCheck)
	if _, err := r.db.Exec(context.Background(), "update agent_worktree set removal_claimed_at = now()"); err != nil {
		t.Fatal(err)
	}
	if r.pass(); r.gone() {
		t.Fatal("two instances remove it")
	}
	r.later(4 * time.Minute)
	if r.pass(); !r.gone() {
		t.Fatal("nobody removes it")
	}
}

func TestAStartCallsAnAskedRemovalOff(t *testing.T) {
	ctx := context.Background()
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	if _, err := r.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	row := r.row(r.a.AgentID)
	if row.RemovalAskedAt != nil || row.PendingText == nil || !strings.HasPrefix(*row.PendingText, "<q.n>The removal is called off") || !strings.HasSuffix(*row.PendingText, "</q.n>") {
		t.Fatalf("asked %v, pending %v", row.RemovalAskedAt, row.PendingText)
	}
}

// assigned is the event that qits-projects gave the agent a work item.
func (r *resolving) assigned(s *agents.Service) error {
	a := r.row(r.a.AgentID)
	return s.OnStandingEntityAssigned(context.Background(), "ev-assigned-"+uuid.NewString(), agents.EntityAssignedEvent{EntityID: adhocItem.ID,
		QualifiedID: adhocItem.QualifiedID, ProjectID: "qits", ProjectSlug: "qits", Assignee: a.AgentName, AssigneeType: ptr("AGENT"),
		AssigneeID: ptr(a.ID.String()), AssignedAt: ptr(time.Now())}, time.Now())
}

func TestAnAssignmentCallsAnAskedRemovalOff(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	if err := r.assigned(r.svc); err != nil {
		t.Fatal(err)
	}
	r.stays("the work item " + adhocItem.QualifiedID + " was assigned to it")
	r.check.Store(resolvedCheck)
	r.ends()
	r.pass()
	if r.gone() {
		t.Fatal("removed with its new work item")
	}
}

// The clock of the agent's machine is wrong by hours.
func TestAnAskedRemovalKnowsTheEndOfATurnWithAnyClock(t *testing.T) {
	for name, by := range map[string]time.Duration{"behind": -3 * time.Hour, "ahead": 3 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			r := newResolving(t)
			slot := r.a.Workspace.ID
			at := time.Now().Add(by)
			r.setAgent(r.a.AgentID, func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = &at, &at })
			before := r.said(at.Add(time.Millisecond), "IDLE", "Stop", true)
			r.sent(slot, before)
			r.ask()
			r.pass()
			r.check.Store(resolvedCheck)
			r.sent(slot, before) // the daemon connected again
			if r.pass(); r.gone() {
				t.Fatal("the end of the turn before counted")
			}
			r.sent(slot, r.said(at.Add(time.Second), "BUSY", "UserPromptSubmit", false))
			r.sent(slot, r.said(at.Add(2*time.Second), "IDLE", "Stop", true))
			if r.pass(); !r.gone() {
				t.Fatalf("not removed: %+v", r.adhocOf(r.a.AgentID).Removal)
			}
		})
	}
}

// Its daemon took the prompt and began no turn.
func TestAnAskedRemovalDoesNotWaitForeverForATurn(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.check.Store(resolvedCheck)
	r.pass()
	r.goesOn("it may begin its turn yet")
	r.later(11 * time.Minute)
	r.pass()
	r.stays("no end of a turn on it was reported")
}

func TestWhatAnAgentIsToldBeforeItsRemoval(t *testing.T) {
	r := newResolving(t)
	r.check.Store(`{"clean":false,"whole":true,"dirty":["` + strings.Repeat("d", 5000) + `"],"unpushed":[` + strings.Repeat(
		`{"repository":"wrapper","branch":"external/owl","commits":2,"worktree":"/workspace/agents/owl/qits-qits"},`, 60) +
		`{"repository":"wrapper","branch":"external/owl","commits":2}]}`)
	r.ask()
	r.pass()
	said := r.daemon.turns()[0]
	for _, want := range []string{"What you did not make, neither delete nor push", "Never commit or push a secret", "(folder /workspace/agents/owl/qits-qits)",
		"of base clones and of folders that other agents made", "more (this is"} {
		if !strings.Contains(said, want) {
			t.Errorf("%q is not in %s", want, said)
		}
	}
	if len(said) > 6500 {
		t.Errorf("%d characters", len(said))
	}
	r.works()
	r.ends()
	r.pass()
	r.stays("still has work that is not pushed")
	if n := len(r.adhocOf(r.a.AgentID).Removal.KeptBecause); n > 800 {
		t.Errorf("a reason of %d characters", n)
	}
}

// loses has the daemon delete the agent without an answer that comes, which later calls find gone; meanwhile runs
// before the call fails. then answers the later deletions, nil for as the daemon does.
func (r *resolving) loses(meanwhile func(), then func() (*daemonhostAnswer, error)) {
	var lost atomic.Bool
	gone := answer(404, `{"message":"No such agent","code":"NO_SUCH_AGENT"}`)
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		check := strings.HasSuffix(c.path, "/cleanup-check")
		switch {
		case c.method == http.MethodDelete && lost.CompareAndSwap(false, true):
			if meanwhile != nil {
				meanwhile()
			}
			return nil, context.DeadlineExceeded
		case c.method == http.MethodDelete && then != nil:
			return then()
		case (check || c.method == http.MethodDelete || c.method == http.MethodGet) && lost.Load():
			return gone, nil
		case check:
			return answer(200, resolvedCheck), nil
		case c.body["messageId"] != nil:
			return answer(200, `{"state":"TAKEN"}`), nil
		case c.method == http.MethodGet:
			return answer(200, `{"harnessRunning":true}`), nil
		}
		return nil, nil
	})
}

// exits is the frame of the end of its harness, which comes with its removal.
func (r *resolving) exits() {
	row := r.row(r.a.AgentID)
	r.svc.Listener().DaemonFrame(r.a.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &r.a.AgentID, CommandID: row.CommandID, StoppedBy: ptr("SELF"), ExitCode: ptr(0)})
	for range 200 {
		if r.row(r.a.AgentID).RunState == apigen.AgentRunStateStopped.String() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Error("the end of its harness is not known")
}

func (r *resolving) done() {
	r.ask()
	r.pass()
	r.works()
	r.check.Store(runsCheck)
	r.ends()
}

func (r *resolving) keeps() error {
	_, err := r.svc.KeepAdhoc(context.Background(), agents.AdhocPerson(alice), r.a.AgentID)
	return err
}

// The daemon removes the agent, and its answer is lost.
func TestARemovalWithoutAnAnswerIsNotTakenBack(t *testing.T) {
	for name, order := range map[string]struct{ before, after bool }{"the harness ended before": {before: true}, "the harness ends after": {after: true}, "no end is told": {}} {
		t.Run(name, func(t *testing.T) {
			r := newResolving(t)
			r.done()
			r.loses(func() {
				if order.before {
					r.exits()
				}
			}, nil)
			r.pass()
			if order.after {
				r.exits()
			}
			starts := len(r.daemon.starts())
			for range 3 {
				r.pass()
			}
			if at := r.workspace(r.a.Workspace.ID).RuntimeStatus; at != apigen.WorkspaceRuntimeStatusRunning.String() {
				t.Fatalf("its workspace is %s, and its daemon can tell nothing", at)
			}
			next := r.otherInstance() // which has started no agent yet
			next.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: r.a.Workspace.ID})
			next.Reconcile(context.Background())
			next.Reconcile(context.Background())
			if row := r.row(r.a.AgentID); r.gone() || row.RemovalKeptBecause != nil {
				t.Fatalf("its end is not known: %+v", row)
			}
			if r := refusal(t, r.keeps(), http.StatusConflict); r.Code != agents.CodeRemoved {
				t.Fatalf("%+v", r)
			}
			if n := len(r.daemon.starts()); n != starts {
				t.Fatal("its checkout is made anew")
			}
			r.later(time.Minute)
			if r.pass(); !r.gone() {
				t.Fatalf("not removed: %+v", r.adhocOf(r.a.AgentID))
			}
		})
	}
	t.Run("asked for with nothing left", func(t *testing.T) {
		r := newResolving(t)
		r.loses(nil, nil)
		if out := r.ask(); out.Agent == nil || out.Agent.Removal == nil || r.row(r.a.AgentID).PendingText != nil {
			t.Fatalf("%+v", out)
		}
		r.later(time.Minute)
		if r.pass(); !r.gone() || len(r.daemon.turns()) != 0 {
			t.Fatalf("not removed: %+v", r.adhocOf(r.a.AgentID))
		}
	})
	t.Run("no answer ever", func(t *testing.T) {
		r := newResolving(t)
		r.done()
		r.loses(r.exits, func() (*daemonhostAnswer, error) { return nil, context.DeadlineExceeded })
		r.pass()
		for _, minutes := range []time.Duration{1, 5, 10} {
			r.later(minutes * time.Minute)
			r.pass()
			r.goesOn("no answer yet")
		}
		r.later(12 * time.Minute)
		r.pass()
		r.stays("it is not known whether it is gone")
		r.pass()
		if at := r.workspace(r.a.Workspace.ID).RuntimeStatus; at == apigen.WorkspaceRuntimeStatusRunning.String() {
			t.Fatal("its workspace runs on with no agent")
		}
		if err := r.keeps(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("it was refused in the end", func(t *testing.T) {
		r := newResolving(t)
		r.done()
		r.loses(nil, func() (*daemonhostAnswer, error) { return answer(409, runsCheck), nil })
		r.pass()
		r.later(time.Minute)
		r.pass()
		if err := r.keeps(); err != nil || r.gone() {
			t.Fatal(err)
		}
	})
}

// The agent gets a work item while nobody knows whether its daemon removed it, and the daemon did not.
func TestAnAssignmentDuringAnUnknownRemovalKeepsTheAgent(t *testing.T) {
	r := newResolving(t)
	r.done()
	r.loses(nil, func() (*daemonhostAnswer, error) { return answer(409, runsCheck), nil })
	r.pass()
	r.later(10 * time.Second)
	if err := r.assigned(r.svc); err != nil {
		t.Fatal(err)
	}
	r.goesOn("no answer yet")
	r.later(time.Minute)
	r.pass()
	r.pass()
	r.stays("the work item " + adhocItem.QualifiedID + " was assigned to it")
}

// The instance that removed the agent died between the deletion and its mark.
func TestAnInstanceThatDiedAfterTheDeletionLeavesNoStoppedAgent(t *testing.T) {
	r := newResolving(t)
	r.done()
	if _, err := r.db.Exec(context.Background(), "update agent_worktree set removal_claimed_at = now()"); err != nil {
		t.Fatal(err)
	}
	r.exits()
	r.daemon.on(func(c call) (*daemonhostAnswer, error) {
		return answer(404, `{"message":"No such agent","code":"NO_SUCH_AGENT"}`), nil
	})
	r.pass()
	r.goesOn("another instance may be at it")
	r.later(4 * time.Minute)
	if r.pass(); !r.gone() {
		t.Fatalf("not removed: %+v", r.adhocOf(r.a.AgentID))
	}
}

func TestBackgroundWorkThatDoesNotEndIsNamed(t *testing.T) {
	r := newResolving(t)
	r.ask()
	r.pass()
	r.works()
	f := r.said(time.Now(), "IDLE", "Stop", false)
	f.BackgroundWork = ptr(true)
	r.sent(r.a.Workspace.ID, f)
	r.pass()
	r.goesOn("it may end")
	r.later(11 * time.Minute)
	r.pass()
	r.stays("still runs in the background")
}
