package agents_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

func (k *talk) attention() string { k.t.Helper(); return deref(k.row(k.id).AttentionCode) }

func (k *talk) wantAttention(when, code string) {
	k.t.Helper()
	k.pass()
	if got := k.attention(); got != code || k.errors.count() != 0 {
		k.t.Fatalf("%s: attention %q, %d errors, want %q and none", when, got, k.errors.count(), code)
	}
}

// attentionEvents are the codes of the AgentAttentionChanged so far, "" for a cleared one.
func (k *talk) attentionEvents() (codes []string) {
	k.t.Helper()
	for _, e := range k.bus.Snapshot() {
		if e.Name != agents.EventAttentionChanged {
			continue
		}
		b, err := json.Marshal(e.Payload)
		if err != nil {
			k.t.Fatal(err)
		}
		var said struct{ Code string }
		if err := json.Unmarshal(b, &said); err != nil {
			k.t.Fatal(err)
		}
		codes = append(codes, said.Code)
	}
	return codes
}

// qits-5596: a subagent's dialog stays open while the main conversation goes on.
func TestADialogThatStaysOpenNeedsAttention(t *testing.T) {
	const open = "DIALOG_OPEN"
	k := newTalk(t, false)
	k.h.set(func(h *harness) { h.state, h.reason = "HELD", "DIALOG" })
	began := k.now()
	since := ptr(began.UnixMilli())
	k.frame("dialog", k.now(), since)
	k.deliver("more")
	k.later(4 * time.Minute)
	k.wantAttention("after 4 minutes", "")
	k.frame("UserPromptSubmit", k.now(), since)
	k.later(2 * time.Minute)
	k.wantAttention("after 6 minutes, in a later turn", open)
	if r := k.row(k.id); deref(r.AttentionReason) != "A dialog is open since "+began.UTC().Format("15:04") ||
		r.AttentionSince == nil || r.AttentionSince.UnixMilli() != *since {
		t.Fatalf("reason %q since %v", deref(r.AttentionReason), r.AttentionSince)
	}
	k.frame("Stop", k.now(), since)
	k.later(10 * time.Minute)
	k.wantAttention("between turns", open)
	k.wantTicket(true, "")

	// A new service knows nothing of the dialog until the daemon has connected again.
	k.replaced("2026.1228.1", "", k.now())
	k.wantAttention("after a replacement", open)
	k.frame("Stop", k.now(), since)
	k.wantAttention("after the replay", open)
	k.later(10 * time.Minute)
	k.wantAttention("long after the replay", open)

	// The dialog ends: the daemon sends its last frame again, and the time behind the dialog is no alarm.
	k.frame("Stop", k.now(), nil)
	k.wantAttention("after the dialog", "")
	k.wantPending("<q.n>more</q.n>")
	k.h.set(func(h *harness) { h.state = "" })
	k.pass()
	k.wantSaid("<q.n>more</q.n>")
	k.wantPending("")
	if got := strings.Join(k.attentionEvents(), ","); got != open+"," {
		t.Fatalf("the events say %q", got)
	}
}

// The last frame that is sent again at the end of a dialog may be the one that told of it.
func TestTheNoticeOfADialogThatEndedIsNoDialog(t *testing.T) {
	k := newTalk(t, false)
	since := ptr(k.now().UnixMilli())
	k.frame("dialog", k.now(), since)
	k.later(6 * time.Minute)
	k.wantAttention("open", "DIALOG_OPEN")
	k.h.set(func(h *harness) { h.state, h.reason = "HELD", "DRAFT" })
	k.frame("dialog", k.now(), nil)
	k.deliver("more")
	k.wantAttention("ended", "")
	k.wantTicket(true, unheardLabel) // on the message, and not on a person
	k.h.set(func(h *harness) { h.state = "" })
	k.pass()
	k.wantSaid("<q.n>more</q.n>")
	k.later(6 * time.Minute)
	k.wantAttention("long ended", "")
}

// An older daemon's frames say nothing of since when.
func TestAnOlderDaemonsDialogRaisesNothing(t *testing.T) {
	for _, old := range []bool{false, true} {
		k := newTalk(t, old)
		k.on("dialog")
		k.later(20 * time.Minute)
		k.wantAttention("a dialog", "")
	}
}

// An ad-hoc agent's person is there.
func TestAnAdhocAgentsDialogRaisesNothing(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	row := e.row(a.AgentID)
	e.svc.Listener().DaemonFrame(*row.WorkspaceID, daemonproto.AgentActivity{CommandID: ptr("cmd-1"), State: ptr(apigen.AgentActivityStateBusy.String()),
		HookEvent: ptr("UserPromptSubmit"), At: time.Now().UnixMilli(), AgentID: ptr(a.AgentID), DialogSince: ptr(time.Now().Add(-time.Hour).UnixMilli())})
	e.pass()
	if r := e.row(a.AgentID); r.LastActivityAt == nil || r.AttentionCode != nil {
		t.Fatalf("last activity %v, attention %q", r.LastActivityAt, deref(r.AttentionCode))
	}
}

// The dialog of a harness that ended is gone, whatever its last frame says.
func TestADialogEndsWithItsHarness(t *testing.T) {
	k := newTalk(t, false)
	since := ptr(k.now().UnixMilli())
	k.frame("dialog", k.now(), since)
	k.later(6 * time.Minute)
	k.wantAttention("open", "DIALOG_OPEN")
	k.svc.Listener().DaemonFrame(k.slot, daemonproto.AgentActivity{CommandID: deref2(k.row(k.id).CommandID), SessionID: ptr("session-1"),
		State: ptr(apigen.AgentActivityStateEnded.String()), HookEvent: ptr("SessionEnd"), At: k.now().UnixMilli(), AgentID: ptr(k.id), DialogSince: since})
	k.wantAttention("ended", "")
}
