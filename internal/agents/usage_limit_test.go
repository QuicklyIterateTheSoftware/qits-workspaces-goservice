package agents_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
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
	if n := len(l.daemon.turns()); n != turns || deref(l.row(l.id).PendingText) != "<q.n>a message</q.n>" {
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
			want := any(notify.WrapNotification(agents.QuotaWakeText))
			if c.message != "" {
				if _, err := l.svc.Deliver(context.Background(), l.row(l.id).ID, c.message, false, ""); err != nil {
					t.Fatal(err)
				}
				want = notify.WrapNotification(c.message)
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
	if l.told() != notify.WrapNotification(agents.QuotaWakeText) || l.worker(l.id).WaitsForQuota != nil {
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

// fails is a turn of Antigravity that ends now with an error that names no quota.
func (l *limited) fails() {
	l.t.Helper()
	l.frame(daemonproto.AgentActivity{State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), StoppedOnError: ptr(true)})
}

// tells has the agent something to hear, and lets two passes go by.
func (l *limited) tells(text string) {
	l.t.Helper()
	if _, err := l.svc.Deliver(context.Background(), l.row(l.id).ID, text, false, ""); err != nil {
		l.t.Fatal(err)
	}
	l.pass()
	l.pass()
}

func (l *limited) wantTurns(what string, n int) {
	l.t.Helper()
	if got := l.daemon.turns(); len(got) != n {
		l.t.Fatalf("%s: %d turns were typed, want %d: %q", what, len(got), n, got)
	}
}

// The status line reports the used-up limit only after the stop, and maybe only that of another agent (qits-5705).
func TestALimitReportedAfterTheErrorIsWaitedFor(t *testing.T) {
	for name, c := range map[string]struct {
		early, late time.Duration // of a message without a report yet, and of the report
		other       bool
	}{
		"2 s later":                       {late: 2 * time.Second},
		"after a message that waited":     {early: time.Second, late: 30 * time.Second},
		"long after, by another's report": {late: 20 * time.Minute, other: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLimited(t, apigen.AgentHarnessAgy)
			reset, by := l.start.Add(time.Hour), l.id
			l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 97, &reset))
			if c.other {
				by = l.newWorker("go").ID
				l.setAgent(by, func(a *store.AgentWorktree) {
					a.Harness, a.CommissionedTokenSubject = apigen.AgentHarnessAgy.String(), ptr("another")
				})
			}
			l.fails()
			turns := len(l.daemon.turns())
			if c.early > 0 {
				l.after(c.early)
				l.tells("an early message")
				l.wantTurns("before the report", turns)
			}
			l.after(c.late)
			l.report(by, "session-2", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset))
			l.tells("a message")
			l.wantTurns("at the limit", turns)
			if w := l.waits(&reset); !w.Since.Equal(l.start) || *w.Window != apigen.QuotaWindowFiveHour {
				t.Fatalf("%+v", w)
			}
			l.after(59 * time.Minute)
			l.pass()
			l.wantTurns("before the reset", turns)
			l.after(61 * time.Minute)
			l.pass()
			l.pass()
			l.wantStarts(2)
			if said, _ := l.told().(string); !strings.HasSuffix(said, "<q.n>a message</q.n>") {
				t.Fatalf("started again with %q", said)
			}
			l.pass()
			if w := l.worker(l.id); w.WaitsForQuota != nil {
				t.Fatalf("it waits again for the same stop: %+v", w.WaitsForQuota)
			}
		})
	}
}

// The daemon says its last frame again to a service that is new, with the time it had.
func TestARestartOfTheServiceKeepsTheErrorInMind(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	reset := l.start.Add(time.Hour)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 97, &reset))
	l.fails()
	turns := len(l.daemon.turns())
	l.cancel()
	l.svc.Wait()
	l.svc = (&talk{env: l.env}).replica()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); l.svc.Wait() })
	l.cancel = cancel
	l.svc.Run(ctx)
	l.idle()
	l.after(0)
	l.connected(l.slot, 0)
	l.fails()
	l.after(10 * time.Second)
	l.tells("a message")
	l.wantTurns("before the report", turns)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset))
	l.after(5 * time.Minute)
	l.pass()
	l.pass()
	l.waits(&reset)
	l.wantTurns("at the limit", turns)
	for _, s := range l.daemon.starts()[1:] {
		if said := s.body["instruction"]; said != nil && said != notify.WrapNotification(agents.ResumeText) { // a harness that runs does not get that one
			t.Fatalf("told %v", said)
		}
	}
}

// An error that has nothing to do with quota holds a message up for a moment only, and is forgotten with the next turn.
func TestAnOrdinaryErrorOfAntigravityHoldsNobodyUp(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	reset := l.start.Add(time.Hour)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 50, &reset))
	l.fails()
	turns := len(l.daemon.turns())
	l.after(89 * time.Second)
	l.tells("a message")
	l.wantTurns("just after the error", turns)
	l.after(90 * time.Second)
	l.pass()
	l.wantTurns("after a moment", turns+1)
	l.after(2 * time.Minute)
	l.hook("BUSY", "PreInvocation")
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset))
	l.pass()
	if w := l.worker(l.id); w.WaitsForQuota != nil {
		t.Fatalf("a working agent waits: %+v", w.WaitsForQuota)
	}
	l.hook("IDLE", "Stop")
	l.pass()
	if w := l.worker(l.id); w.WaitsForQuota != nil {
		t.Fatalf("its turn ended well, and it waits: %+v", w.WaitsForQuota)
	}
	l.tells("another message")
	l.wantTurns("after a good turn", turns+2)
}

// A name is typed as a /rename, so it waits like a message; and so do the facts of an item.
func TestNoNameIsTypedAfterAnErrorOfAntigravity(t *testing.T) {
	for _, used := range []float64{50, 100} {
		l := newLimited(t, apigen.AgentHarnessAgy)
		reset := l.start.Add(time.Hour)
		l.fails()
		l.after(time.Second)
		l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", used, &reset))
		w := l.worker(l.id)
		one := workItem("201", "READY")
		l.workerHolds(w, one)
		l.assigned(one, nil, &agents.AdhocAgent{AgentID: w.ID, Name: w.Name})
		l.pass()
		l.namesTold()
		l.after(2 * time.Minute)
		l.pass()
		if used == 100 {
			l.waits(&reset)
			l.namesTold()
			l.connected(l.slot, 0) // it is attached to again, and that says the name it has
			l.fails()
			l.pass()
			if s := l.daemon.starts(); len(s) != 2 || s[1].body["sessionName"] != w.Name {
				t.Fatalf("%d starts, the last with %+v", len(s), s[len(s)-1].body)
			}
			continue
		}
		l.namesTold("0/1 " + w.Name)
	}
}

func TestTheFactsOfAnItemWaitAfterAnErrorOfAntigravity(t *testing.T) {
	k := newTalk(t, false)
	k.pass()
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.Harness = apigen.AgentHarnessAgy.String() })
	k.svc.Listener().DaemonFrame(k.slot, daemonproto.AgentActivity{CommandID: k.row(k.id).CommandID, SessionID: ptr("session-1"), State: ptr("IDLE"),
		HookEvent: ptr("Stop"), At: k.now().UnixMilli(), AgentID: ptr(k.id), AwaitingInput: ptr(true), StoppedOnError: ptr(true)})
	k.idle()
	starts, work := len(k.daemon.starts()), deref(k.row(k.id).WorkID)
	m, err := k.svc.MarkEntity(context.Background(), work, agents.Facts{Title: ptr("Another title"), Status: ptr("IMPLEMENTING")}, nil, nil)
	if err != nil || m.AgentID == nil || m.Applied {
		t.Fatalf("%+v, %v", m, err)
	}
	k.pass()
	if n := len(k.daemon.callsTo(http.MethodPost, "/entity")); n != 0 || len(k.daemon.starts()) != starts {
		t.Fatalf("told %d times, %d starts", n, len(k.daemon.starts())-starts)
	}
	k.later(2 * time.Minute)
	k.pass()
	if s := k.daemon.starts(); len(s) != starts+1 || s[starts].body["entityTitle"] != "Another title" {
		t.Fatalf("%d starts more: %+v", len(s)-starts, s[len(s)-1].body)
	}
}

func TestAPromptToAnAgentAtItsLimitSaysThatItWaits(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	reset := l.start.Add(time.Hour)
	l.stops(&reset, ptr("WEEKLY"))
	d, err := l.svc.Deliver(context.Background(), l.row(l.id).ID, "a message", false, "alice")
	if want := "Queued: the agent waits for the reset of the weekly limit at " + reset.UTC().Format("2006-01-02 15:04") +
		" UTC, and hears this after that."; err != nil || !d.Delivered || d.Detail != want {
		t.Fatalf("%+v, %v", d, err)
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

// A daemon types by itself what it holds, so it hears of a limit that it cannot know: once on each connection.
func TestTheDaemonIsToldOfALimitThatItDoesNotKnow(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	var told []daemonproto.AgentUsageLimit
	down := false
	l.svc.TellDaemon = func(_ context.Context, slot int64, m daemonproto.Message) error {
		if down {
			return errors.New("the socket is gone")
		}
		if slot != l.slot {
			t.Errorf("told workspace %d", slot)
		}
		told = append(told, m.(daemonproto.AgentUsageLimit))
		return nil
	}
	reset := l.start.Add(time.Hour)
	l.fails()
	l.pass()
	if len(told) != 0 {
		t.Fatalf("an ordinary error: %+v", told)
	}
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset))
	down = true
	l.pass()
	down = false
	l.pass()
	l.pass()
	if len(told) != 1 || deref(told[0].CommandID) != deref(l.row(l.id).CommandID) || told[0].UsageLimit.Since != l.start.UnixMilli() ||
		*told[0].UsageLimit.ResetsAt != reset.UnixMilli() || deref(told[0].UsageLimit.Window) != "FIVE_HOUR" {
		t.Fatalf("%+v", told)
	}
	// From now on its frames say it too, and the wait stays the same one.
	l.since = &told[0].UsageLimit
	l.hook("BUSY", "PreInvocation")
	l.waits(&reset)
	l.since = nil
	l.after(time.Minute)
	l.connected(l.slot, 0)
	l.hook("IDLE", "Notification")
	l.pass()
	l.pass()
	if len(told) != 2 {
		t.Fatalf("told %d times on two connections", len(told))
	}
}

// Claude Code's daemon says the limit itself.
func TestTheDaemonIsNotToldWhatItSaid(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessClaude)
	l.svc.TellDaemon = func(_ context.Context, _ int64, m daemonproto.Message) error { t.Errorf("told %+v", m); return nil }
	reset := l.start.Add(time.Hour)
	l.stops(&reset, ptr("WEEKLY"))
	l.pass()
	l.waits(&reset)
}

// A used-up limit whose reset is not known is waited for as any other such wait: it is tried each hour.
func TestAUsedUpLimitWithoutAResetIsTriedEachHour(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	l.setIdleRow()
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 97, nil))
	l.fails()
	turns := len(l.daemon.turns())
	l.after(5 * time.Second)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, nil))
	l.tells("a message")
	if w := l.waits(nil); *w.Window != apigen.QuotaWindowFiveHour {
		t.Fatalf("%+v", w)
	}
	l.after(59 * time.Minute)
	l.pass()
	l.wantTurns("in the first hour", turns)
	l.wantStarts(1)
	l.after(time.Hour)
	l.pass()
	l.pass()
	l.wantStarts(2)
	if said, _ := l.told().(string); !strings.HasSuffix(said, "<q.n>a message</q.n>") {
		t.Fatalf("started again with %q", said)
	}
	l.after(time.Hour + time.Minute) // it stops again
	l.hook("BUSY", "PreInvocation")
	l.after(time.Hour + 2*time.Minute)
	l.fails()
	l.waits(nil)
	l.after(2 * time.Hour)
	l.pass()
	l.wantStarts(2)
	l.after(2*time.Hour + 2*time.Minute)
	l.pass()
	l.pass()
	l.wantStarts(3)

	// The value is one of a window that is over: an error is no stop at it.
	l.after(6 * time.Hour)
	l.hook("BUSY", "PreInvocation")
	l.after(6*time.Hour + time.Minute)
	l.fails()
	l.pass()
	if w := l.worker(l.id); w.WaitsForQuota != nil {
		t.Fatalf("it waits for a limit of an earlier window: %+v", w.WaitsForQuota)
	}
}

func TestAKnownResetCountsBeforeAnUnknownOne(t *testing.T) {
	l := newLimited(t, apigen.AgentHarnessAgy)
	reset := l.start.Add(time.Hour)
	l.report(l.id, "session-1", "gemini-4-neon", limit("gemini", "FIVE_HOUR", 100, &reset), limit("gemini", "WEEKLY", 100, nil))
	l.fails()
	l.waits(&reset)
}

// A Claude Code project agent (desk/room) with a service-known usage limit renewed before reset keeps holding messages
// until UsageLimitUntil, then clears the wait and delivers them once reset passes.
func TestAProjectAgentRenewedBeforeAServiceKnownLimitReset(t *testing.T) {
	d := newDesk(t)
	start := time.Now().Truncate(time.Second)
	var clockMu sync.Mutex
	now := start
	setNow := func(at time.Time) {
		clockMu.Lock()
		now = at
		clockMu.Unlock()
	}
	d.svc.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})

	// Hit a service-known usage limit (UsageLimitCommand == nil).
	hitAt := start.Add(time.Minute)
	reset := start.Add(time.Hour)
	setNow(hitAt)
	d.report(d.id.String(), oldSession, "claude-opus-4-6", limit("", "FIVE_HOUR", 100, &reset))
	d.sent(d.slot, daemonproto.AgentActivity{
		AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession),
		State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), StoppedOnError: ptr(true), At: hitAt.UnixMilli(),
	})
	d.pass()
	if a := d.agentRow(d.id); a.UsageLimitSince == nil || a.UsageLimitUntil == nil || a.UsageLimitCommand != nil {
		t.Fatalf("wanted service-known limit: since=%v until=%v cmd=%v", a.UsageLimitSince, a.UsageLimitUntil, a.UsageLimitCommand)
	}

	// Renew before reset (after errorRest so renewal proceeds).
	setNow(start.Add(5 * time.Minute))
	r, err := d.svc.RenewToken(t.Context(), d.id, false, "alice")
	if err != nil || !r.Renewed {
		t.Fatalf("renew: %v %v", r.Renewed, err)
	}
	d.idle()
	if a := d.agentRow(d.id); a.UsageLimitSince == nil || len(d.h.launched()) != 2 {
		t.Fatalf("limit=%v launched=%v", a.UsageLimitSince, d.h.launched())
	}

	// Messages delivered before reset are still held.
	setNow(start.Add(30 * time.Minute))
	if _, err := d.svc.Deliver(t.Context(), d.id, "after reset", false, "alice"); err != nil {
		t.Fatal(err)
	}
	d.pass()
	if a := d.agentRow(d.id); deref(a.PendingText) != "after reset" || len(d.h.told(oldSession)) != 0 {
		t.Fatalf("before reset: pending=%q heard=%v", deref(a.PendingText), d.h.told(oldSession))
	}

	// Once reset passes, the wait clears without an extra restart and the held message is delivered.
	setNow(reset)
	d.pass()
	if a := d.agentRow(d.id); a.UsageLimitSince != nil || a.PendingText != nil || len(d.h.launched()) != 2 {
		t.Fatalf("after reset: limit=%v pending=%q launched=%v", a.UsageLimitSince, deref(a.PendingText), d.h.launched())
	}
	if got := d.h.told(oldSession); len(got) != 1 || got[0] != "after reset" {
		t.Fatalf("heard %q", got)
	}
}

// If a Claude Code project agent with a service-known limit was never relaunched before reset, it is restarted without
// QuotaWakeText once wakeAt passes and its wait is cleared.
func TestAProjectAgentNotRelaunchedBeforeAServiceKnownLimitReset(t *testing.T) {
	d := newDesk(t)
	start := time.Now().Truncate(time.Second)
	var clockMu sync.Mutex
	now := start
	setNow := func(at time.Time) {
		clockMu.Lock()
		now = at
		clockMu.Unlock()
	}
	d.svc.SetClock(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	d.hello(d.slot, currentImage)
	d.pass()

	hitAt := start.Add(time.Minute)
	reset := start.Add(time.Hour)
	setNow(hitAt)
	d.report(d.id.String(), oldSession, "claude-opus-4-6", limit("", "FIVE_HOUR", 100, &reset))
	d.sent(d.slot, daemonproto.AgentActivity{
		AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession),
		State: ptr("IDLE"), HookEvent: ptr("Stop"), AwaitingInput: ptr(true), StoppedOnError: ptr(true), At: hitAt.UnixMilli(),
	})
	d.pass()
	if a := d.agentRow(d.id); a.UsageLimitSince == nil || a.UsageLimitCommand != nil {
		t.Fatalf("wanted service-known limit: since=%v cmd=%v", a.UsageLimitSince, a.UsageLimitCommand)
	}

	// At reset + 4m (before wakeAt = reset + 5m), still waiting and not restarted.
	setNow(reset.Add(4 * time.Minute))
	d.pass()
	if a := d.agentRow(d.id); a.UsageLimitSince == nil || len(d.h.launched()) != 1 {
		t.Fatalf("before wakeAt: limit=%v launched=%v", a.UsageLimitSince, d.h.launched())
	}

	// At reset + 5m (wakeAt), restarted without QuotaWakeText and wait cleared.
	setNow(reset.Add(5 * time.Minute))
	d.pass()
	d.pass()
	if a := d.agentRow(d.id); a.UsageLimitSince != nil || a.PendingText != nil || len(d.h.launched()) != 2 {
		t.Fatalf("after wakeAt: limit=%v pending=%q launched=%v", a.UsageLimitSince, deref(a.PendingText), d.h.launched())
	}
	if req := d.startRequest(d.id.String()); req.Instruction != nil {
		t.Fatalf("unexpected instruction: %q", *req.Instruction)
	}
}
