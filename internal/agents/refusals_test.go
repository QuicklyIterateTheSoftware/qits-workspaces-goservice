package agents_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const hostSays = "qits-githost: every commit this host accepts must have a message in one of the forms below. These commits do not:\n" +
	"  0123456789  add a thing\n! [remote rejected] ticket/w-1 -> ticket/w-1 (pre-receive hook declined)"

func refusedPush(agent, branch, sha string) daemonproto.AgentPushRefused {
	return daemonproto.AgentPushRefused{AgentID: &agent, Repository: ptr("invoices"), Branch: &branch, SHA: &sha,
		Kind: ptr(daemonproto.PushRefused), Reason: ptr(hostSays)}
}

func TestWhatAnAgentIsToldOfARefusedPush(t *testing.T) {
	want := "fyi: your ticket/w-1 in invoices at 0123456789 was not pushed: the git host refuses it. Quoted from the git host:\n" +
		"> qits-githost: every commit this host accepts must have a message in one of the forms below. These commits do not:\n" +
		">   0123456789  add a thing\n" +
		"> ! [remote rejected] ticket/w-1 -> ticket/w-1 (pre-receive hook declined)\n" +
		"Put right what it names (for a commit message, reword only commits that are not on the git host yet);" +
		" it is then pushed again by itself."
	if got := agents.PushRefusedText(daemonproto.PushRefused, "invoices", "ticket/w-1", "0123456789abcdef", hostSays); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	want = "fyi: your ticket/w-1 in invoices at 0123456789 was not pushed: the branch at the git host has commits that yours lacks." +
		" Quoted from git:\n> ! [rejected] ticket/w-1 -> ticket/w-1 (fetch first)\n" +
		"Fetch and merge origin/ticket/w-1, without rewriting a commit that is on the git host; the merge is then pushed by itself."
	if got := agents.PushRefusedText(daemonproto.PushDiverged, "invoices", "ticket/w-1", "0123456789abcdef",
		"! [rejected] ticket/w-1 -> ticket/w-1 (fetch first)"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// Nothing of the reason leaves the quotation, and no token stays in it.
	token := "qits_tok_" + strings.Repeat("a", 43)
	got := agents.PushRefusedText("", "invoices", "b", "c", "a\r\x1b[31m\n\n"+token+"\n"+strings.Repeat("x", 5000))
	if strings.Contains(got, token) || strings.ContainsAny(got, "\r\x1b") || len(got) > 1700 {
		t.Errorf("said %q", got)
	}
	if got := agents.PushRefusedText("", "invoices", "b", "c", " \n"); !strings.Contains(got, "\n> (no reason given)\n") {
		t.Errorf("no reason: %q", got)
	}
}

func TestADispatchedAgentIsToldOfARefusedPushOncePerCommit(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-refused", "go")
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
	e.pass()
	e.daemon.forget()
	said := func(sha string) int {
		n := 0
		for _, turn := range e.daemon.turns() {
			n += strings.Count(turn, "fyi: your ticket/w-refused in invoices at "+sha+" was not pushed")
		}
		return n
	}
	// The agent is idle and hears it without a pass that somebody asks for.
	e.sent(slot, refusedPush(id, "ticket/w-refused", "aaaa"))
	if said("aaaa") != 1 {
		t.Fatalf("said %q, pending %q", e.daemon.turns(), deref(e.row(id).PendingText))
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	e.daemon.forget()

	// The daemon started again and says it again, and so does one the service meets anew.
	e.sent(slot, refusedPush(id, "ticket/w-refused", "aaaa"))
	e.svc.Listener().DaemonDisconnected(slot)
	e.sent(slot, refusedPush(id, "ticket/w-refused", "aaaa"))
	e.pass()
	if said("aaaa") != 0 || strings.Contains(deref(e.row(id).PendingText), "was not pushed") {
		t.Fatalf("told again: %q, pending %q", e.daemon.turns(), deref(e.row(id).PendingText))
	}
	// A new commit that is refused is news.
	e.sent(slot, refusedPush(id, "ticket/w-refused", "bbbb"))
	if n := said("bbbb") + e.heard(id, "at bbbb was not pushed"); n == 0 {
		t.Fatalf("the next commit was not said: %q", e.daemon.turns())
	}
}

func TestAStandingAgentIsToldOfARefusedPush(t *testing.T) {
	e := newEnv(t)
	a := e.insertStanding()
	e.pass()
	placed := e.agentRow(a.ID).WorkspaceID
	if placed == nil {
		t.Fatal("the standing agent was not placed")
	}
	id, slot := a.ID.String(), *placed
	e.up(slot)
	e.pass()
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
	e.daemon.forget()
	// Its worktrees are of many items: the branch is none of its row's.
	for range 2 {
		e.sent(slot, refusedPush(id, "ticket/qits-100", "aaaa"))
	}
	turns := e.daemon.turns()
	if len(turns) == 0 || turns[0] != notify.WrapNotification(agents.PushRefusedText(daemonproto.PushRefused, "invoices", "ticket/qits-100", "aaaa", hostSays)) {
		t.Fatalf("said %q, pending %q", turns, deref(e.row(id).PendingText))
	}
	if n := e.heard(id, "at aaaa was not pushed"); n > 1 {
		t.Fatalf("told %d times: %q", n, deref(e.row(id).PendingText))
	}
}

func TestARefusedPushOfAnAgentThatCannotHearItIsNoError(t *testing.T) {
	e := newEnv(t)
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	e.sent(*e.agentRow(desk).WorkspaceID, refusedPush(desk.String(), "ticket/x", "aaaa"))
	if n := e.heard(desk.String(), "was not pushed"); n != 1 {
		t.Fatalf("a desk with no session keeps it for its start: %d", n)
	}

	id, slot := e.placed("w-deaf", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = nil })
	e.sent(slot, refusedPush(id, "ticket/w-deaf", "aaaa"))
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || e.heard(id, "at aaaa was not pushed") != 1 {
		t.Fatalf("a stopped agent: %s, pending %q", r.RunState, deref(r.PendingText))
	}

	// Another machine's daemon is not believed, and what names nobody is dropped.
	other, _ := e.placed("w-other", "go")
	e.setAgent(other, func(a *store.AgentWorktree) { a.PendingText = nil })
	e.sent(*e.agentRow(desk).WorkspaceID, refusedPush(other, "ticket/w-other", "aaaa"))
	e.sent(slot, refusedPush(uuid.NewString(), "ticket/w", "aaaa"))
	e.sent(slot, refusedPush("no id", "ticket/w", "aaaa"))
	e.sent(slot, daemonproto.AgentPushRefused{AgentID: &id})
	if n := e.heard(other, "was not pushed"); n != 0 {
		t.Fatalf("told %d times by a daemon that is not its own", n)
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })
	e.sent(slot, refusedPush(id, "ticket/w-deaf", "bbbb"))
	if n := e.heard(id, "at bbbb"); n != 0 {
		t.Fatal("a removed agent was told")
	}
}
