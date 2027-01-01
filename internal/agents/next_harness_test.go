package agents_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const claude, agy = "CLAUDE", "AGY"

// states states the desk with the harness of its next conversation, and a request to end one.
func (d *desk) states(harness string, end *agents.EndSession) agents.ProjectAgentView {
	d.t.Helper()
	w := wantDesk()
	w.Harness, w.EndSession = harness, end
	v := d.want(w)["desk"]
	d.idle()
	return v
}

func forced(session string) *agents.EndSession {
	return &agents.EndSession{SessionID: session, AskedAt: time.Now(), Force: true}
}

func (d *desk) cuts() int { return len(d.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)) }

// begins is the first hook of the desk's Antigravity, which names its session.
func (d *desk) begins(session string) {
	d.t.Helper()
	d.h.set(func(h *harnesses) { delete(h.unnamed, d.id.String()) })
	d.hookOf(*d.agentRow(d.id).CommandID, session, "BUSY", "PreInvocation")
}

func (d *desk) hookOf(command, session, state, hook string) {
	d.t.Helper()
	d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: &command, SessionID: &session, State: &state,
		HookEvent: &hook, AwaitingInput: ptr(state != "BUSY"), At: time.Now().UnixMilli()})
}

// onAgy is a desk whose Antigravity was started and has begun no turn.
func onAgy(t *testing.T) *desk {
	t.Helper()
	d := newDesk(t)
	d.states(agy, forced(oldSession))
	d.pass()
	if a := d.agentRow(d.id); a.Harness != agy || a.SessionID != nil || a.StartedAt == nil {
		t.Fatalf("%+v", a)
	}
	return d
}

func TestTheChoiceOfTheNextHarnessAloneChangesNothing(t *testing.T) {
	d := newDesk(t)
	before := d.agentRow(d.id)
	if v := d.states(agy, nil); v.Harness != apigen.AgentHarnessClaude || deref(v.SessionID) != oldSession || v.EndSessionWaitsFor != nil {
		t.Fatalf("%+v", v)
	}
	d.pass()
	if a := d.agentRow(d.id); a.Harness != claude || !sameTimes(a.StartedAt, before.StartedAt) || d.yields()+d.cuts() != 0 || len(d.h.launched()) != 1 {
		t.Fatalf("%+v, launched %v", a, d.h.launched())
	}
	// The next new conversation takes it, also one that is asked for as every day.
	d.states(agy, &agents.EndSession{SessionID: oldSession, AskedAt: time.Now().Add(-time.Minute)})
	d.pass()
	if v := d.view(); v.Harness != apigen.AgentHarnessAgy || v.SessionID != nil {
		t.Fatalf("%+v", v)
	}
	if req := d.startRequest(d.id.String()); req.Harness != agy || !req.NewSession || req.SessionID != nil || d.cuts() != 0 {
		t.Fatalf("started with %+v, %d cut off", req, d.cuts())
	}
}

func TestWithoutAHarnessTheAgentKeepsItsOwn(t *testing.T) {
	d := onAgy(t)
	d.begins("session-1")
	d.rests(time.Hour)
	d.states("", &agents.EndSession{SessionID: "session-1", AskedAt: time.Now().Add(-time.Minute)})
	d.pass()
	if req := d.startRequest(d.id.String()); req.Harness != agy || !req.NewSession {
		t.Fatalf("started with %+v", req)
	}
}

func TestAnotherHarnessIsSkipped(t *testing.T) {
	d := newDesk(t)
	for _, h := range []string{"KIMI", "claude", "?"} {
		w := wantDesk()
		w.Surface, w.Harness = "another.surface", h
		if v := d.want(w)["desk"]; v.Surface != "project.work" || d.agentRow(d.id).NextHarness != nil {
			t.Fatalf("%s: %+v", h, v)
		}
	}
}

// What an end at rest waits for, a forced one cuts off.
func TestAForcedEndWaitsForNothingTheDeskDoes(t *testing.T) {
	for name, change := range map[string]func(d *desk){
		"a turn":          func(d *desk) { d.frame("BUSY", "UserPromptSubmit", ptr(false), false) },
		"background work": func(d *desk) { d.frame("IDLE", "Stop", ptr(false), true) },
		"a dialog":        func(d *desk) { d.frame("WAITING", "Notification", ptr(true), false) },
		"a draft":         func(d *desk) { d.h.set(func(h *harnesses) { h.refuse = "DRAFT" }) },
		"idle just now":   func(d *desk) { d.rests(0) },
		"a turn that failed just now": func(d *desk) {
			d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession),
				State: ptr("IDLE"), HookEvent: ptr("StopFailure"), AwaitingInput: ptr(true), StoppedOnError: ptr(true), At: time.Now().UnixMilli()})
		},
		"a usage limit": func(d *desk) {
			d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession),
				State: ptr("IDLE"), HookEvent: ptr("StopFailure"), AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
				UsageLimit: &daemonproto.UsageLimit{Since: time.Now().UnixMilli(), ResetsAt: ptr(time.Now().Add(time.Hour).UnixMilli())}})
			if d.agentRow(d.id).UsageLimitSince == nil {
				d.t.Fatal("it is at no limit")
			}
		},
	} {
		for _, harness := range []string{claude, agy} {
			t.Run(name+" to "+harness, func(t *testing.T) {
				d := newDesk(t)
				change(d)
				before := d.agentRow(d.id)
				d.states(harness, forced(oldSession))
				d.pass()
				a := d.agentRow(d.id)
				if d.cuts() != 1 || a.Harness != harness || deref(a.EndedSessionID) != oldSession || a.EndSessionAskedAt != nil || a.StartedAt == nil ||
					a.UsageLimitSince != nil || deref(a.CommissionedToken) != deref(before.CommissionedToken) || d.waitsFor() != "" {
					t.Fatalf("%d cut off, waits for %q: %+v", d.cuts(), d.waitsFor(), a)
				}
				if got := d.h.launched(); !slices.Equal(got, []string{oldSession, "session-1"}) {
					t.Fatalf("launched %v", got)
				}
				if got := d.h.told("session-1"); (len(got) == 1) != (harness == agy) {
					t.Fatalf("the new session heard %q", got)
				}
				// Stated again, it is done.
				d.states(harness, &agents.EndSession{SessionID: oldSession, AskedAt: time.Now(), Force: true})
				d.pass()
				if harness == claude && (d.cuts() != 1 || len(d.h.launched()) != 2) {
					t.Fatalf("done again: launched %v", d.h.launched())
				}
			})
		}
	}
}

func TestAForcedEndMakesAWaitingRequestAForcedOne(t *testing.T) {
	d := newDesk(t)
	d.frame("BUSY", "UserPromptSubmit", ptr(false), false)
	d.ends(oldSession, time.Minute)
	d.pass()
	if d.waitsFor() != "WORKING" {
		t.Fatalf("waits for %q", d.waitsFor())
	}
	d.states("", forced(oldSession))
	d.pass()
	d.inNew("session-1")
}

// The way back: Antigravity never began, so the agent has no session to name.
func TestAForcedEndReplacesADeskWithoutASession(t *testing.T) {
	for name, session := range map[string]string{"naming none": "", "naming the one before": oldSession} {
		t.Run(name, func(t *testing.T) {
			d := onAgy(t)
			first := *d.agentRow(d.id).CommandID
			end := forced(session)
			if v := d.states(claude, &agents.EndSession{SessionID: oldSession, AskedAt: time.Now()}); v.EndSessionWaitsFor != nil {
				t.Fatalf("at rest there is nothing to end: %v", v.EndSessionWaitsFor)
			}
			end.AskedAt = time.Now()
			d.states(claude, end)
			d.pass()
			a := d.agentRow(d.id)
			if a.Harness != claude || deref(a.SessionID) != "session-2" || a.StartRefusal != nil || d.waitsFor() != "" {
				t.Fatalf("%+v", a)
			}
			if req := d.startRequest(d.id.String()); !req.NewSession || req.Harness != claude || req.Instruction != nil {
				t.Fatalf("started with %+v", req)
			}
			// The same request is stated until the project sees that it is done.
			for range 2 {
				d.states(claude, end)
				d.pass()
			}
			if got := d.h.launched(); !slices.Equal(got, []string{oldSession, "session-1", "session-2"}) {
				t.Fatalf("launched %v", got)
			}
			// A word of the harness that was stopped does not bring its session back.
			d.hookOf(first, "session-1", "ENDED", "SessionEnd")
			if a := d.agentRow(d.id); deref(a.SessionID) != "session-2" || a.WaitingSince != nil {
				t.Fatalf("after a late frame: %+v", a)
			}
		})
	}
}

// Its first turn comes while it is stopped: the session it names is ended with it.
func TestAForcedEndTakesASessionThatIsNamedMeanwhile(t *testing.T) {
	d := onAgy(t)
	command := *d.agentRow(d.id).CommandID
	once := false
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbYield) && !once {
			once = true
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })
		}
		return d.h.answer(c)
	})
	d.states(claude, forced(""))
	d.pass()
	if a := d.agentRow(d.id); deref(a.EndedSessionID) != "session-1" || deref(a.SessionID) != "session-2" {
		t.Fatalf("%+v", a)
	}
	d.hookOf(command, "session-1", "ENDED", "SessionEnd")
	if a := d.agentRow(d.id); deref(a.SessionID) != "session-2" {
		t.Fatalf("after a late frame: %+v", a)
	}
}

// A start that is refused leaves the desk without a harness, and it changes to another one all the same.
func TestAForcedEndReplacesADeskWhoseStartIsRefused(t *testing.T) {
	d := newDesk(t)
	d.h.set(func(h *harnesses) { h.refuseAs[agy] = "not signed in" })
	d.states(agy, forced(oldSession))
	d.pass()
	if v := d.view(); v.Harness != apigen.AgentHarnessAgy || !strings.Contains(deref(v.StartRefusal), "not signed in") || v.EndSessionWaitsFor != nil {
		t.Fatalf("%+v", v)
	}
	d.states(claude, forced(""))
	d.pass()
	if v := d.view(); v.Harness != apigen.AgentHarnessClaude || v.StartRefusal != nil || deref(v.SessionID) != "session-1" {
		t.Fatalf("%+v", v)
	}
}

func TestAForcedEndWaitsForTheDaemonAlone(t *testing.T) {
	d := newDesk(t)
	d.daemon.setLive(d.slot, false)
	d.states(claude, forced(oldSession))
	d.pass()
	if d.waitsFor() != "DAEMON_UNREACHABLE" || deref(d.agentRow(d.id).SessionID) != oldSession {
		t.Fatalf("waits for %q", d.waitsFor())
	}
	d.daemon.setLive(d.slot, true)
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbYield) {
			return answer(503, `{}`), nil
		}
		return d.h.answer(c)
	})
	d.pass()
	if d.waitsFor() != "DAEMON_UNREACHABLE" || deref(d.agentRow(d.id).SessionID) != oldSession {
		t.Fatalf("a daemon that fails: waits for %q", d.waitsFor())
	}
	d.daemon.on(d.h.answer)
	d.pass()
	d.inNew("session-1")
}

// Its container is stopped, so there is nothing to cut off.
func TestAForcedEndOfAStoppedWorkspaceIsWrittenAtOnce(t *testing.T) {
	d := newDesk(t)
	d.gone(d.slot)
	d.setWorkspace(d.slot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String() })
	d.states(agy, forced(oldSession))
	if a := d.agentRow(d.id); a.Harness != agy || a.SessionID != nil || deref(a.EndedSessionID) != oldSession || d.cuts() != 0 {
		t.Fatalf("%+v", a)
	}
}

func TestAForcedEndIsTakenBack(t *testing.T) {
	d := newDesk(t)
	d.daemon.setLive(d.slot, false)
	d.states(agy, forced(oldSession))
	if v := d.states("", nil); v.EndSessionWaitsFor != nil {
		t.Fatalf("still waits for %v", v.EndSessionWaitsFor)
	}
	d.daemon.setLive(d.slot, true)
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.Harness != claude || a.NextHarness != nil || a.EndSessionForce || d.cuts() != 0 {
		t.Fatalf("%+v", a)
	}

	// While its harness is stopped it is too late for the turn, but the conversation goes on.
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbYield) {
			if _, err := d.q.AskEndSession(context.Background(), store.AskEndSessionParams{ID: d.id}); err != nil {
				t.Error(err)
			}
		}
		return d.h.answer(c)
	})
	d.states(agy, forced(oldSession))
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.Harness != claude || a.EndedSessionID != nil ||
		!slices.Equal(d.h.launched(), []string{oldSession, oldSession}) {
		t.Fatalf("%+v, launched %v", a, d.h.launched())
	}
}

func TestTwoForcedEndsOneAfterTheOther(t *testing.T) {
	d := newDesk(t)
	d.states(agy, forced(oldSession))
	d.states(claude, forced(""))
	d.states(claude, forced(""))
	d.pass()
	a := d.agentRow(d.id)
	if a.Harness != claude || a.SessionID == nil || a.EndSessionAskedAt != nil || d.waitsFor() != "" {
		t.Fatalf("%+v", a)
	}
	n := len(d.h.launched())
	d.pass()
	if len(d.h.launched()) != n || d.h.running[d.id.String()] != *a.SessionID {
		t.Fatalf("launched %v, runs %s", d.h.launched(), d.h.running[d.id.String()])
	}
}

// Another process has a start under way, which brings the ended session back: it is cut off there too.
func TestAForcedEndCutsOffAStartThatWasUnderWay(t *testing.T) {
	d := newDesk(t)
	resumed := false
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.body["newSession"] == true && !resumed {
			resumed = true
			d.h.set(func(h *harnesses) { h.running[d.id.String()], h.refuse = oldSession, "WORKING" })
		}
		return d.h.answer(c)
	})
	d.states(claude, forced(oldSession))
	d.pass()
	d.pass()
	d.inNew("session-1")
	if !resumed || d.agentRow(d.id).StartRefusal != nil {
		t.Fatalf("%+v", d.agentRow(d.id))
	}
}

func TestAForcedEndOutlivesARestartOfTheService(t *testing.T) {
	t.Run("before it", func(t *testing.T) {
		d := newDesk(t)
		d.frame("BUSY", "UserPromptSubmit", ptr(false), false)
		d.daemon.setLive(d.slot, false)
		d.states(agy, forced(oldSession))
		d.next()
		if a := d.agentRow(d.id); a.Harness != agy || a.SessionID != nil || deref(a.EndedSessionID) != oldSession {
			t.Fatalf("%+v", a)
		}
	})
	t.Run("between the stop and the write", func(t *testing.T) {
		d := newDesk(t)
		d.daemon.setLive(d.slot, false)
		d.states(claude, forced(oldSession))
		d.h.set(func(h *harnesses) { delete(h.running, d.id.String()) })
		d.next()
		d.pass()
		d.inNew("session-1")
	})
	t.Run("a new Antigravity without a turn is attached to", func(t *testing.T) {
		d := onAgy(t)
		n := len(d.h.launched())
		d.next()
		if a := d.agentRow(d.id); !d.svc.IsStarted(d.id) || a.StartRefusal != nil || len(d.h.launched()) != n {
			t.Fatalf("%+v, launched %v", a, d.h.launched())
		}
	})
}

func TestAForcedEndGoesBeforeANotedRenewal(t *testing.T) {
	d := newDesk(t)
	if _, err := d.q.AskTokenRenewal(t.Context(), store.AskTokenRenewalParams{ID: d.id, AskedAt: time.Now(), AskedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	d.states(claude, forced(oldSession))
	d.pass()
	d.inNew("session-1")
	old := deref(d.agentRow(d.id).CommissionedToken)
	d.rests(time.Hour)
	d.pass()
	a := d.agentRow(d.id)
	if deref(a.SessionID) != "session-1" || (a.TokenRenewalRequestedAt == nil && deref(a.CommissionedToken) == old) {
		t.Fatalf("%+v", a)
	}
}

// What the desk has not heard goes to the new one, once, after its first text.
func TestAnUnheardMessageReachesTheNewDeskOnce(t *testing.T) {
	d := newDesk(t)
	d.frame("BUSY", "UserPromptSubmit", ptr(false), false)
	if _, err := d.svc.Deliver(t.Context(), d.id, "a line", false, "alice"); err != nil {
		t.Fatal(err)
	}
	d.idle()
	d.states(agy, forced(oldSession))
	d.pass()
	d.begins("session-1")
	d.hookOf(*d.agentRow(d.id).CommandID, "session-1", "IDLE", "Stop")
	for range 3 {
		d.pass()
	}
	got := d.h.told("session-1")
	if len(got) != 2 || !strings.Contains(got[0], "qits help guide") || got[1] != "a line" || len(d.h.told(oldSession)) != 0 || d.agentRow(d.id).PendingText != nil {
		t.Fatalf("the new session heard %q, the old one %q", got, d.h.told(oldSession))
	}
	if !strings.Contains(got[0], " /claude-home/.claude/projects/-workspace-base-qits/memory.") {
		t.Fatalf("it is told of other notes: %s", got[0])
	}
}

func TestAResumedAntigravityDeskGetsATurn(t *testing.T) {
	d := onAgy(t)
	d.begins("session-1")
	d.rests(time.Hour)
	d.h.set(func(h *harnesses) { delete(h.running, d.id.String()) })
	d.svc.Listener().DaemonDisconnected(d.slot)
	d.hello(d.slot, currentImage)
	d.pass()
	req := d.startRequest(d.id.String())
	if deref(req.SessionID) != "session-1" || req.NewSession || deref(req.Instruction) != notify.WrapNotification(agents.ResumeText) {
		t.Fatalf("started with %+v", req)
	}
}

func TestAnAntigravityDeskThatDoesNotRunIsAnIssue(t *testing.T) {
	const line = "the desk does not run on Antigravity"
	for name, refused := range map[string]bool{"no turn": false, "a refused start": true} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			var log bytes.Buffer
			d.svc.Log = slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelError}))
			if refused {
				d.h.set(func(h *harnesses) { h.refuseAs[agy] = "not signed in" })
			}
			d.states(agy, forced(oldSession))
			d.pass()
			if (d.view().StartRefusal != nil) != refused || strings.Contains(log.String(), line) {
				t.Fatalf("at once: %q, %s", deref(d.view().StartRefusal), log.String())
			}
			d.later(4 * time.Minute)
			for range 3 {
				d.pass()
			}
			if d.view().StartRefusal == nil || strings.Count(log.String(), line) != 1 {
				t.Fatalf("after 4 minutes: %q, %s", deref(d.view().StartRefusal), log.String())
			}
		})
	}
}

// Nobody is there to start it again after the reset, and Antigravity does not go on by itself.
func TestAnAntigravityDeskAtItsLimitIsStartedAgain(t *testing.T) {
	d := onAgy(t)
	d.begins("session-1")
	d.hello(d.slot, currentImage)
	d.pass()
	now := time.Now()
	d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr("session-1"),
		State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), At: now.UnixMilli(), UsageLimit: &daemonproto.UsageLimit{Since: now.UnixMilli()}})
	d.pass()
	if d.agentRow(d.id).UsageLimitSince == nil || len(d.h.launched()) != 2 {
		t.Fatalf("%+v", d.agentRow(d.id))
	}
	d.later(2 * time.Hour)
	d.pass()
	if req := d.startRequest(d.id.String()); d.agentRow(d.id).UsageLimitSince != nil || deref(req.SessionID) != "session-1" || deref(req.Instruction) != notify.WrapNotification(agents.QuotaWakeText) {
		t.Fatalf("started with %+v", req)
	}
}

func TestANewAgentTakesTheHarness(t *testing.T) {
	e := newEnv(t)
	plain, chosen, resumed := wantDesk(), wantDesk(), wantDesk()
	plain.Name, plain.SessionID = "plain", ""
	chosen.Name, chosen.SessionID, chosen.Harness = "chosen", "", agy
	resumed.Name, resumed.SessionID, resumed.Harness = "resumed", "never-seen", agy
	got := e.want(plain, chosen, resumed)
	if got["plain"].Harness.String() != claude || got["chosen"].Harness.String() != agy || got["resumed"].Harness.String() != claude {
		t.Fatalf("%+v", got)
	}

	// The row is lost while its conversation runs: it goes on where it was.
	d := onAgy(t)
	d.begins("session-1")
	d.want()
	again := wantDesk()
	again.SessionID, again.Harness = "session-1", claude
	v := d.want(again)["desk"]
	if v.AgentID == d.id.String() || v.Harness.String() != agy || deref(v.SessionID) != "session-1" {
		t.Fatalf("%+v", v)
	}
	// With a forced request it begins anew instead, and only once.
	d.want()
	again.EndSession = forced("")
	v = d.want(again)["desk"]
	if v.Harness.String() != claude || v.SessionID != nil || v.EndSessionWaitsFor != nil || deref(d.agentRow(uuid.MustParse(v.AgentID)).EndedSessionID) != "session-1" {
		t.Fatalf("%+v", v)
	}
}

func TestModelAndEffortFollowNextNewConversationAndStartRequest(t *testing.T) {
	// Fresh start takes model and effort immediately and passes them on StartRequest.
	e := newEnv(t)
	fresh := wantDesk()
	fresh.Name, fresh.SessionID, fresh.Harness, fresh.Model, fresh.Effort = "fresh", "", agy, "gemini-4-neon", "medium"
	got := e.want(fresh)["fresh"]
	if deref(got.Model) != "gemini-4-neon" || deref(got.Effort) != "medium" {
		t.Fatalf("fresh view: %+v", got)
	}

	// Existing desk: stating next model/effort alone does not alter the running conversation.
	d := newDesk(t)
	w := wantDesk()
	w.Harness, w.Model, w.Effort = agy, "gemini-4-neon", "medium"
	v := d.want(w)["desk"]
	d.idle()
	if v.Model != nil || v.Effort != nil {
		t.Fatalf("running view changed before end: %+v", v)
	}
	if a := d.agentRow(d.id); a.Model != nil || a.Effort != nil || deref(a.NextModel) != "gemini-4-neon" || deref(a.NextEffort) != "medium" {
		t.Fatalf("row before end: %+v", a)
	}

	// Ending the session promotes next_model and next_effort and passes them on StartRequest.
	w.EndSession = forced(oldSession)
	d.want(w)
	d.idle()
	d.pass()
	v = d.view()
	if v.Harness != apigen.AgentHarnessAgy || deref(v.Model) != "gemini-4-neon" || deref(v.Effort) != "medium" {
		t.Fatalf("view after promote: %+v", v)
	}
	if req := d.startRequest(d.id.String()); req.Harness != agy || req.Model != "gemini-4-neon" || req.Effort != "medium" {
		t.Fatalf("start request after promote: %+v", req)
	}

	// Clearing model/effort back to empty promotes null on the next new conversation.
	w.Harness, w.Model, w.Effort = claude, "", ""
	w.EndSession = forced("")
	d.want(w)
	d.idle()
	d.pass()
	v = d.view()
	if v.Harness != apigen.AgentHarnessClaude || v.Model != nil || v.Effort != nil {
		t.Fatalf("view after clear: %+v", v)
	}
	if req := d.startRequest(d.id.String()); req.Harness != claude || req.Model != "" || req.Effort != "" {
		t.Fatalf("start request after clear: %+v", req)
	}
}
