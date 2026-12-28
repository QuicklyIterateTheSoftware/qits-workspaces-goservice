package agents_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// limited is a worker whose harness stops at a usage limit, with a clock that the test moves.
type limited struct {
	*env
	id    string
	slot  int64
	start time.Time
	at    time.Time
	since *daemonproto.UsageLimit
}

func newLimited(t *testing.T, harness apigen.AgentHarness) *limited {
	t.Helper()
	l := &limited{env: newWorkers(t), start: time.Now().Truncate(time.Second)}
	l.at = l.start
	l.id = l.newWorker("go").ID
	l.setAgent(l.id, func(a *store.AgentWorktree) { a.Harness = harness.String() })
	l.slot = *l.row(l.id).WorkspaceID
	l.up(l.slot)
	l.connected(l.slot, 0)
	l.pass()
	l.pass()
	l.wantStarts(1)
	l.hook("BUSY", "UserPromptSubmit")
	l.pass()
	return l
}

func (l *limited) after(d time.Duration) {
	l.at = l.start.Add(d)
	at := l.at
	l.svc.SetClock(func() time.Time { return at })
}

func (l *limited) frame(m daemonproto.AgentActivity) {
	l.t.Helper()
	m.CommandID, m.SessionID, m.AgentID, m.At = l.row(l.id).CommandID, ptr("session-1"), &l.id, l.at.UnixMilli()
	l.svc.Listener().DaemonFrame(l.slot, m)
	l.idle()
}

func (l *limited) hook(state, hook string) {
	l.t.Helper()
	l.frame(daemonproto.AgentActivity{State: &state, HookEvent: &hook, AwaitingInput: ptr(state != "BUSY"), UsageLimit: l.since})
}

// stops is the harness's stop at the limit now.
func (l *limited) stops(resetsAt *time.Time, window *string) {
	l.t.Helper()
	l.since = &daemonproto.UsageLimit{Since: l.at.UnixMilli(), Window: window}
	if resetsAt != nil {
		l.since.ResetsAt = ptr(resetsAt.UnixMilli())
	}
	l.hook("IDLE", "StopFailure")
}

func (l *limited) waits(until *time.Time) *apigen.WaitsForQuota {
	l.t.Helper()
	w := l.worker(l.id)
	if w.WaitsForQuota == nil {
		l.t.Fatalf("it does not wait for quota: %+v", w)
	}
	if got := w.WaitsForQuota.Until; (got == nil) != (until == nil) || (got != nil && !got.Equal(*until)) {
		l.t.Fatalf("it waits until %v, want %v", got, until)
	}
	if w.Activity == nil || *w.Activity != apigen.AgentActivityStateIdle || w.WaitingSince == nil {
		l.t.Fatalf("while it waits it is %v since %v", w.Activity, w.WaitingSince)
	}
	return w.WaitsForQuota
}

func (l *limited) wantStarts(n int) {
	l.t.Helper()
	if got := len(l.daemon.starts()); got != n {
		l.t.Fatalf("%d starts, want %d", got, n)
	}
}

func (l *limited) told() any {
	starts := l.daemon.starts()
	return starts[len(starts)-1].body["instruction"]
}

// The order of hooks of a real case, 2026-12-27: the limit, notices of subagents that would read as work, and then
// Claude Code goes on by itself.
func TestAWorkerAtItsLimitWaitsForTheReset(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	reset := l.start.Add(30 * time.Minute)
	l.stops(&reset, ptr("WEEKLY"))
	if w := l.waits(&reset); !w.Since.Equal(l.start) || *w.Window != apigen.QuotaWindowWeekly {
		t.Fatalf("%+v", w)
	}
	if q := l.quotas().Quotas; len(q) != 1 || q[0].UsedPercent != 100 || !q[0].ResetsAt.Equal(reset) {
		t.Fatalf("the limit is not used up: %+v", q)
	}
	l.after(5 * time.Minute)
	l.hook("BUSY", "UserPromptSubmit")
	l.waits(&reset)
	if a := l.svc.AgentActivity(l.slot); a == nil || *a != "IDLE" {
		t.Fatalf("its workspace is %v", deref(a))
	}
	turns := len(l.daemon.turns())
	if _, err := l.svc.Deliver(context.Background(), l.row(l.id).ID, "a message", false, ""); err != nil {
		t.Fatal(err)
	}
	l.after(25 * time.Minute)
	l.pass()
	if n := len(l.daemon.turns()); n != turns || deref(l.row(l.id).PendingText) != "a message" {
		t.Fatalf("%d turns, %d before; pending %q", n, turns, deref(l.row(l.id).PendingText))
	}
	if code := l.row(l.id).AttentionCode; code != nil {
		t.Fatalf("it needs attention: %s", *code)
	}
	l.after(31 * time.Minute)
	l.since = nil
	l.hook("BUSY", "Notification")
	if w := l.worker(l.id); w.WaitsForQuota != nil || *w.Activity != apigen.AgentActivityStateBusy {
		t.Fatalf("it has gone on: %+v", w)
	}
	l.after(40 * time.Minute)
	l.pass()
	l.wantStarts(1)
}

func TestAWorkerThatDoesNotGoOnIsStartedAgain(t *testing.T) {
	for name, c := range map[string]struct {
		harness apigen.AgentHarness
		message string
		early   time.Duration
		due     time.Duration
	}{
		"Claude Code":                {apigen.AgentHarnessClaude, "", 64 * time.Minute, 65 * time.Minute},
		"Claude Code with a message": {apigen.AgentHarnessClaude, "qits-1 is yours", 64 * time.Minute, 65 * time.Minute},
		"Antigravity":                {apigen.AgentHarnessAgy, "", 60 * time.Minute, 61 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimited(t, c.harness)
			l.setIdleRow()
			reset := l.start.Add(time.Hour)
			l.stops(&reset, ptr("FIVE_HOUR"))
			want := any(agents.QuotaWakeText)
			if c.message != "" {
				if _, err := l.svc.Deliver(context.Background(), l.row(l.id).ID, c.message, false, ""); err != nil {
					t.Fatal(err)
				}
				want = c.message
			}
			l.after(c.early)
			l.pass()
			l.wantStarts(1)
			l.waits(&reset)
			l.after(c.due)
			l.pass()
			l.pass()
			l.wantStarts(2)
			if l.told() != want || l.daemon.starts()[1].body["sessionId"] != "session-1" {
				t.Fatalf("started again with %+v", l.daemon.starts()[1].body)
			}
			if w := l.worker(l.id); w.WaitsForQuota != nil {
				t.Fatalf("it still waits: %+v", w.WaitsForQuota)
			}
			// The old harness's last word begins no new wait; a stop of the new one does.
			l.hook("IDLE", "StopFailure")
			if w := l.worker(l.id); w.WaitsForQuota != nil {
				t.Fatal("the last word of the wait begins another")
			}
			l.after(70 * time.Minute)
			again := l.start.Add(5 * time.Hour)
			l.stops(&again, ptr("FIVE_HOUR"))
			l.waits(&again)
			l.pass()
			l.wantStarts(2)
		})
	}
}

// setIdleRow: the first message was heard.
func (l *limited) setIdleRow() {
	l.t.Helper()
	l.pass()
	if p := l.row(l.id).PendingText; p != nil {
		l.t.Fatalf("still pending: %q", *p)
	}
}

func TestWithoutAResetTheWakeIsTriedEachHour(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	for n := range 2 {
		began := time.Duration(n) * 2 * time.Hour
		l.after(began)
		l.stops(nil, nil)
		l.waits(nil)
		l.after(began + 59*time.Minute)
		l.pass()
		l.wantStarts(1 + n)
		l.after(began + time.Hour)
		l.pass()
		l.pass()
		l.wantStarts(2 + n)
	}
	if len(l.quotas().Quotas) != 0 {
		t.Fatal("a limit that is not named is used up")
	}
}

// The wait is on the row, so a new service goes on with it. What the daemon says when it connects again may be that
// the agent went on meanwhile, so the wake waits for that.
func TestTheWaitOutlivesThisService(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	reset := l.start.Add(time.Hour)
	l.stops(&reset, ptr("WEEKLY"))
	k := &talk{env: l.env}
	k.ahead = 2 * time.Hour
	l.cancel()
	l.svc.Wait()
	l.svc = k.replica()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); l.svc.Wait() })
	l.cancel = cancel
	l.after(2 * time.Hour)
	l.svc.Run(ctx)
	l.idle()
	l.connected(l.slot, 0)
	l.pass()
	if l.worker(l.id).WaitsForQuota == nil {
		t.Fatal("the new service does not know that it waits")
	}
	for _, s := range l.daemon.starts()[1:] {
		if s.body["instruction"] != nil {
			t.Fatalf("told %v", s.body["instruction"])
		}
	}
	l.after(2*time.Hour + 2*time.Minute)
	l.pass()
	l.pass()
	if l.told() != agents.QuotaWakeText || l.worker(l.id).WaitsForQuota != nil {
		t.Fatalf("not woken: %v", l.told())
	}
}

// Its daemon does not know whether an error of Antigravity was the limit. The stored limit tells.
func TestAnErrorOfAntigravityWithAUsedUpLimit(t *testing.T) {
	for used, waits := range map[float64]bool{100: true, 80: false} {
		l := newLimited(t, apigen.AgentHarnessAgy)
		reset := l.start.Add(time.Hour)
		l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", used, &reset), limit("3p", "WEEKLY", 100, ptr(l.start.Add(50*time.Hour))))
		l.frame(daemonproto.AgentActivity{State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), StoppedOnError: ptr(true)})
		if got := l.worker(l.id).WaitsForQuota != nil; got != waits {
			t.Fatalf("at %v%% it waits: %v", used, got)
		}
		if !waits {
			continue
		}
		l.waits(&reset)
		l.hook("BUSY", "PreInvocation")
		l.waits(&reset)
		l.after(61 * time.Minute)
		l.hook("BUSY", "PreInvocation")
		if l.worker(l.id).WaitsForQuota != nil {
			t.Fatal("a turn after the reset does not end it")
		}
	}
}

// A quota that Antigravity names has no reset time: the stored limit of its models has.
func TestAQuotaOfAntigravityResetsWithItsStoredLimit(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	reset := l.start.Add(3 * time.Hour)
	l.stops(nil, nil)
	l.waits(nil)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset))
	l.pass()
	if w := l.waits(&reset); *w.Window != apigen.QuotaWindowFiveHour {
		t.Fatalf("%+v", w)
	}
}

func TestAnEndingWorkerThatWaitsForQuotaSaysSo(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	reset := l.start.Add(time.Hour)
	l.stops(&reset, ptr("WEEKLY"))
	l.endWorker(l.id, false)
	l.pass()
	want := "It waits for the reset of the weekly limit at " + reset.UTC().Format("2006-01-02 15:04") + " UTC, and hands its items over after that."
	if got := deref(l.worker(l.id).HeldBecause); got != want {
		t.Fatalf("held because %q", got)
	}
	l.after(66 * time.Minute)
	l.pass()
	l.pass()
	if got := deref(l.worker(l.id).HeldBecause); got == want {
		t.Fatal("it is held after the reset")
	}
}

// A dispatched agent's item waits for the limit and not for a person, and is not nudged.
func TestTheItemOfAnAgentAtItsLimitWaitsForTheReset(t *testing.T) {
	k := newTalk(t, false)
	k.pass()
	reset := k.now().Add(10 * time.Hour).Truncate(time.Second)
	k.svc.Listener().DaemonFrame(k.slot, daemonproto.AgentActivity{CommandID: k.row(k.id).CommandID, SessionID: ptr("session-1"), State: ptr("IDLE"),
		HookEvent: ptr("StopFailure"), At: k.now().UnixMilli(), AgentID: ptr(k.id), AwaitingInput: ptr(true),
		UsageLimit: &daemonproto.UsageLimit{Since: k.now().UnixMilli(), ResetsAt: ptr(reset.UnixMilli()), Window: ptr("WEEKLY")}})
	k.idle()
	k.wantTicket(true, "the reset of the weekly limit at ")
	k.later(9 * time.Hour)
	k.wantAttention("while it waits", "")
	if r := k.row(k.id); r.NudgeCount != 0 || r.PendingText != nil {
		t.Fatalf("nudged %d times: %q", r.NudgeCount, deref(r.PendingText))
	}
}

// A person is at the terminal of an ad-hoc agent.
func TestAnAdhocAgentAtItsLimitIsShownAndNeverStartedAgain(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	row, now := e.row(a.AgentID), time.Now()
	e.svc.Listener().DaemonFrame(*row.WorkspaceID, daemonproto.AgentActivity{CommandID: row.CommandID, State: ptr("IDLE"), HookEvent: ptr("StopFailure"),
		At: now.UnixMilli(), AgentID: ptr(a.AgentID), AwaitingInput: ptr(true),
		UsageLimit: &daemonproto.UsageLimit{Since: now.UnixMilli(), ResetsAt: ptr(now.Add(time.Hour).UnixMilli())}})
	e.idle()
	starts := len(e.daemon.starts())
	e.later(3 * time.Hour)
	e.pass()
	v, err := e.svc.Get(context.Background(), row.ID)
	if err != nil || v.WaitsForQuota == nil || len(e.daemon.starts()) != starts {
		t.Fatalf("%+v, %d starts, %v", v.WaitsForQuota, len(e.daemon.starts())-starts, err)
	}
	if strings.Contains(deref(v.WaitingOn), "message") {
		t.Fatalf("it waits on %q", deref(v.WaitingOn))
	}
}
