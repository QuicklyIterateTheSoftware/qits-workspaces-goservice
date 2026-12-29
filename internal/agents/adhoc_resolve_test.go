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
		"DIALOG": "a dialog in its terminal waits", "MENU": "a menu is open", "NOTIFICATIONS_BLOCKED": "blocked notifications"} {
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
			if row := r.row(r.a.AgentID); row.PendingText == nil || !strings.HasSuffix(*row.PendingText, "and go on as before.") {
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
		if said := r.daemon.turns(); len(said) != 2 || !strings.HasPrefix(said[1], "The removal is called off") {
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
	next.Reconcile(context.Background()) // it follows the harness that runs
	next.Reconcile(context.Background())
	if row := r.row(r.a.AgentID); row.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("not removed: %+v", row)
	}
}
