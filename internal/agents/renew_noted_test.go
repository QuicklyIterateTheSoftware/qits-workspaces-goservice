package agents_test

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The noted renewals (qits-5534) are tried with the desk of new_session_test.go, whose daemon runs harnesses, and with
// a dispatched agent on the same daemon: qits-idp rotates neither in place, which a standing agent's test covers.

// busyAgent is a dispatched agent in the middle of a turn, on a daemon that runs harnesses.
type busyAgent struct {
	*env
	h    *harnesses
	slot int64
	id   uuid.UUID
}

func newBusy(t *testing.T) *busyAgent {
	t.Helper()
	b := &busyAgent{env: newEnv(t), h: &harnesses{running: map[string]string{}, last: map[string]string{}, heard: map[string][]string{}}}
	b.daemon.on(b.h.answer)
	id, slot := b.placed("w-noted", "go")
	b.id, b.slot = uuid.MustParse(id), slot
	b.hello(slot, currentImage)
	b.pass()
	b.works()
	return b
}

func (b *busyAgent) says(state, hook string, awaiting, background bool) {
	b.t.Helper()
	d := desk{env: b.env, slot: b.slot, id: b.id}
	d.frame(state, hook, &awaiting, background)
}

func (b *busyAgent) works() {
	b.t.Helper()
	b.says(apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", false, false)
}

func (b *busyAgent) rests() {
	b.t.Helper()
	b.says(apigen.AgentActivityStateIdle.String(), "Stop", true, false)
}

func (b *busyAgent) ask(force bool) agents.RenewedToken {
	b.t.Helper()
	r, err := b.svc.RenewToken(b.t.Context(), b.id, force, "alice")
	if err != nil {
		b.t.Fatal(err)
	}
	return r
}

func (b *busyAgent) agent() store.AgentWorktree { b.t.Helper(); return b.row(b.id.String()) }

// waits is what the noted renewal waits for: "" for nothing, "-" when none is noted.
func (b *busyAgent) waits() string {
	b.t.Helper()
	v, err := b.svc.Get(b.t.Context(), b.id)
	switch {
	case err != nil:
		b.t.Fatal(err)
	case v.TokenRenewal == nil:
		return "-"
	case v.TokenRenewal.WaitsFor == nil:
		return ""
	}
	return v.TokenRenewal.WaitsFor.String()
}

func (b *busyAgent) yields() int {
	return len(b.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYieldIdle))
}

// nth wants the agent to hold and run on the nth token that qits-idp minted for it, on its session, with nothing noted.
func (b *busyAgent) nth(n string) {
	b.t.Helper()
	a, id := b.agent(), b.id.String()
	env, session := b.lastStart()
	if deref(a.CommissionedToken) != "secret-"+id+n || env["QITS_TOKEN"] != "secret-"+id+n || session != "session-1" ||
		deref(a.SessionID) != "session-1" || !b.svc.IsStarted(b.id) || a.StartedAt == nil {
		b.t.Fatalf("wanted token %q: row ends %t, start ends %t, session %v, started %v", n, strings.HasSuffix(deref(a.CommissionedToken), id+n),
			env["QITS_TOKEN"] == "secret-"+id+n, session, a.StartedAt)
	}
}

func (b *busyAgent) mints() int {
	b.tokens.mu.Lock()
	defer b.tokens.mu.Unlock()
	return b.tokens.commission[b.id.String()]
}

func TestARenewalDuringATurnIsNotedAndDoneAtItsEnd(t *testing.T) {
	b := newBusy(t)
	old := b.agent()
	r := b.ask(false)
	if r.Renewed || r.OldTokenDeleted || r.TokenRenewal == nil || r.TokenRenewal.RequestedBy != "alice" || r.TokenRenewal.RequestedAt.IsZero() ||
		r.TokenRenewal.WaitsFor == nil || r.TokenRenewal.WaitsFor.String() != "WORKING" {
		t.Fatalf("answer %+v", r.TokenRenewal)
	}
	b.pass()
	if b.yields() != 0 || b.mints() != 1 || len(b.h.launched()) != 1 || deref(b.agent().CommissionedToken) != deref(old.CommissionedToken) {
		t.Fatal("the turn was touched")
	}
	// Asked again, the first request stays.
	if again, err := b.svc.RenewToken(t.Context(), b.id, false, "bob"); err != nil || again.Renewed || again.TokenRenewal.RequestedBy != "alice" ||
		!again.TokenRenewal.RequestedAt.Equal(r.TokenRenewal.RequestedAt) {
		t.Fatalf("asked again: %+v %v", again.TokenRenewal, err)
	}
	b.rests() // its kick is the pass
	b.nth("-2")
	if got := b.tokens.revokedIDs(); b.waits() != "-" || !slices.Equal(got, []string{deref(old.CommissionedTokenID)}) {
		t.Fatalf("waits for %q, revoked %v", b.waits(), got)
	}
	if got := b.h.launched(); !slices.Equal(got, []string{"session-1", "session-1"}) {
		t.Fatalf("launched %v", got)
	}
	b.pass()
	if b.mints() != 2 {
		t.Fatalf("%d mints", b.mints())
	}
}

func TestARenewalOfAnIdleAgentIsAnsweredAsDone(t *testing.T) {
	b := newBusy(t)
	b.rests()
	if r := b.ask(false); !r.Renewed || !r.OldTokenDeleted || r.TokenRenewal != nil {
		t.Fatalf("answer %v %v %+v", r.Renewed, r.OldTokenDeleted, r.TokenRenewal)
	}
	b.idle()
	b.nth("-2")
}

func TestWhatANotedRenewalWaitsFor(t *testing.T) {
	idle, waiting := apigen.AgentActivityStateIdle.String(), apigen.AgentActivityStateWaiting.String()
	for want, change := range map[string]func(b *busyAgent){
		"BACKGROUND_WORK": func(b *busyAgent) { b.says(idle, "Stop", false, true) },
		"DIALOG":          func(b *busyAgent) { b.says(waiting, "Notification", true, false) },
		"DAEMON_UNREACHABLE": func(b *busyAgent) {
			b.rests()
			b.daemon.setLive(b.slot, false)
		},
		"UNHEARD_MESSAGE": func(b *busyAgent) {
			b.rests()
			b.daemon.on(func(c call) (*daemonhost.Answer, error) {
				if strings.HasSuffix(c.path, "/"+daemonhost.VerbTurn) {
					return answer(200, `{"state":"HELD","reason":"DRAFT"}`), nil
				}
				return b.h.answer(c)
			})
			if _, err := b.svc.Deliver(b.t.Context(), b.id, "on its way", false, "alice"); err != nil {
				b.t.Fatal(err)
			}
			b.idle()
		},
	} {
		t.Run(want, func(t *testing.T) {
			b := newBusy(t)
			change(b)
			r := b.ask(false)
			b.pass()
			if r.Renewed || b.waits() != want || b.yields() != 0 || b.mints() != 1 {
				t.Fatalf("renewed %v, waits for %q, %d calls, %d mints", r.Renewed, b.waits(), b.yields(), b.mints())
			}
		})
	}
	for _, why := range []string{"WORKING", "BACKGROUND_WORK", "DIALOG", "DRAFT", "STARTING", "LINE_BUSY", "OTHER_SESSION", "DAEMON_TOO_OLD"} {
		t.Run("the daemon says "+why, func(t *testing.T) {
			b := newBusy(t)
			b.rests()
			b.h.set(func(h *harnesses) { h.refuse, h.old = why, why == "DAEMON_TOO_OLD" })
			before := b.agent()
			begun := time.Now()
			if r := b.ask(false); r.Renewed || b.waits() != why || time.Since(begun) > 8*time.Second {
				t.Fatalf("renewed %v, waits for %q, after %s", r.Renewed, b.waits(), time.Since(begun))
			}
			if a := b.agent(); b.mints() != 1 || !sameTimes(a.StartedAt, before.StartedAt) || !b.svc.IsStarted(b.id) {
				t.Fatal("a refused renewal changed the agent")
			}
			b.h.set(func(h *harnesses) { h.refuse, h.old = "", false })
			b.pass()
			b.nth("-2")
		})
	}
}

// A text that waits is no reason to wait: it is heard once, after the renewal.
func TestAMessageSentDuringTheTurnIsHeardOnceAfterTheRenewal(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	if _, err := b.svc.Deliver(t.Context(), b.id, "more", false, "alice"); err != nil {
		t.Fatal(err)
	}
	b.pass()
	// The daemon wants a moment of rest first, as the real one does.
	b.h.set(func(h *harnesses) { h.refuse = "WORKING" })
	b.rests()
	if got := b.h.told("session-1"); !slices.Equal(got, []string{"go"}) || b.agent().PendingText == nil {
		t.Fatalf("it heard %q before the renewal", got)
	}
	b.h.set(func(h *harnesses) { h.refuse = "" })
	awaitThat(t, 10*time.Second, "no pass came by itself", func() bool { return b.mints() == 2 && b.agent().PendingText == nil })
	b.idle()
	b.nth("-2")
	if got := b.h.told("session-1"); !slices.Equal(got, []string{"go", "more"}) || len(b.daemon.turns()) != 0 {
		t.Fatalf("it heard %q, as turns %q", got, b.daemon.turns())
	}
}

func awaitThat(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func TestANotedRenewalHoldsAMessageForFifteenSecondsAtMost(t *testing.T) {
	for _, c := range []struct {
		name  string
		noted bool
		old   bool
		since time.Duration
		held  bool
	}{
		{"just after the turn", true, false, 0, true},
		{"after 14 s", true, false, 14 * time.Second, true},
		{"after 15 s", true, false, 15 * time.Second, false},
		{"nothing is noted", false, false, 0, false},
		{"a daemon that never does it", true, true, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBusy(t)
			b.h.set(func(h *harnesses) { h.refuse, h.old = "DRAFT", c.old })
			if c.noted {
				b.ask(false)
			}
			b.rests()
			b.svc.FreeSince(b.agent(), time.Now().Add(-c.since))
			if _, err := b.svc.Deliver(t.Context(), b.id, "more", false, "alice"); err != nil {
				t.Fatal(err)
			}
			b.pass()
			if held := b.agent().PendingText != nil; held != c.held || held == slices.Contains(b.h.told("session-1"), "more") {
				t.Fatalf("held %v, heard %q", held, b.h.told("session-1"))
			}
			if b.mints() != 1 {
				t.Fatal("renewed")
			}
		})
	}
}

func TestAMessageWhileTheHarnessIsBeingStoppedIsNotLost(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	var once sync.Once
	b.h.set(func(h *harnesses) {
		h.yield = func() {
			once.Do(func() {
				if _, err := b.svc.Deliver(context.Background(), b.id, "in between", false, "alice"); err != nil {
					t.Error(err)
				}
			})
		}
	})
	b.rests()
	b.pass()
	b.nth("-2")
	if got := b.h.told("session-1"); !slices.Equal(got, []string{"go", "in between"}) || b.agent().PendingText != nil {
		t.Fatalf("it heard %q", got)
	}
}

// during runs do once while the daemon stops the harness for the renewal, and ends the turn.
func (b *busyAgent) during(do func(ctx context.Context) error) {
	b.t.Helper()
	b.ask(false)
	var once sync.Once
	b.h.set(func(h *harnesses) {
		h.yield = func() {
			once.Do(func() {
				if err := do(context.Background()); err != nil {
					b.t.Error(err)
				}
			})
		}
	})
	b.rests()
	b.pass()
}

func TestWhatHappensWhileTheHarnessIsBeingStopped(t *testing.T) {
	t.Run("taken back", func(t *testing.T) {
		b := newBusy(t)
		b.during(func(ctx context.Context) error { _, err := b.svc.CancelTokenRenewal(ctx, b.id, "alice"); return err })
		b.nth("")
		if b.mints() != 1 || b.waits() != "-" || len(b.h.launched()) != 2 {
			t.Fatalf("%d mints, waits for %q, launched %v", b.mints(), b.waits(), b.h.launched())
		}
	})
	t.Run("stopped", func(t *testing.T) {
		b := newBusy(t)
		b.during(func(ctx context.Context) error {
			b.setAgent(b.id.String(), func(a *store.AgentWorktree) { a.RunState, a.StartedAt = apigen.AgentRunStateStopped.String(), nil })
			return nil
		})
		if a := b.agent(); a.RunState != "STOPPED" || deref(a.CommissionedToken) != "secret-"+b.id.String()+"-2" || len(b.h.launched()) != 1 || b.waits() != "-" {
			t.Fatalf("%s, launched %v, waits for %q", a.RunState, b.h.launched(), b.waits())
		}
	})
	t.Run("removed", func(t *testing.T) {
		b := newBusy(t)
		b.during(func(ctx context.Context) error {
			b.setAgent(b.id.String(), func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })
			return nil
		})
		if b.mints() != 1 || len(b.h.launched()) != 1 || b.waits() != "-" {
			t.Fatalf("%d mints, launched %v, waits for %q", b.mints(), b.h.launched(), b.waits())
		}
	})
	t.Run("started by another process", func(t *testing.T) {
		b := newBusy(t)
		b.during(func(ctx context.Context) error {
			b.setAgent(b.id.String(), func(a *store.AgentWorktree) { a.StartedAt, a.CommandID = ptr(time.Now()), ptr("cmd-of-another") })
			return nil
		})
		b.nth("-2")
		if b.mints() != 2 || b.yields() != 2 { // that harness had the old token, so it was stopped first
			t.Fatalf("%d mints after %d stops", b.mints(), b.yields())
		}
	})
	t.Run("the token was let go", func(t *testing.T) {
		b := newBusy(t)
		b.during(func(ctx context.Context) error {
			b.setAgent(b.id.String(), func(a *store.AgentWorktree) {
				a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken = nil, nil, nil
			})
			return nil
		})
		b.nth("-2") // by its start, once
		if b.mints() != 2 || b.waits() != "-" {
			t.Fatalf("%d mints, waits for %q", b.mints(), b.waits())
		}
	})
}

// The harnesses' lock is held in yield-idle, so the daemon of this test is one that lets others in.
func TestARenewalByForceWhileTheHarnessIsBeingStopped(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	var once sync.Once
	b.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbYieldIdle) {
			once.Do(func() {
				if r, err := b.svc.RenewToken(context.Background(), b.id, true, "bob"); err != nil || !r.Renewed || r.TokenRenewal != nil {
					t.Errorf("%v %v", r.Renewed, err)
				}
			})
		}
		return b.h.answer(c)
	})
	b.rests()
	b.pass()
	b.nth("-2")
	if b.mints() != 2 || b.waits() != "-" || len(b.tokens.revokedIDs()) != 1 {
		t.Fatalf("%d mints, waits for %q, revoked %v", b.mints(), b.waits(), b.tokens.revokedIDs())
	}
}

func TestARenewalByForceClearsANotedOne(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	if r := b.ask(true); !r.Renewed || !r.OldTokenDeleted || r.TokenRenewal != nil {
		t.Fatalf("answer %+v", r.TokenRenewal)
	}
	b.idle()
	b.rests()
	b.pass()
	b.nth("-2")
	if b.mints() != 2 || b.yields() != 0 {
		t.Fatalf("%d mints, %d calls", b.mints(), b.yields())
	}
}

func TestARenewalThatIsTakenBackIsNotDone(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	if v, err := b.svc.CancelTokenRenewal(t.Context(), b.id, "alice"); err != nil || v.TokenRenewal != nil {
		t.Fatalf("%+v %v", v.TokenRenewal, err)
	}
	b.rests()
	b.pass()
	if b.mints() != 1 || b.yields() != 0 || len(b.h.launched()) != 1 {
		t.Fatalf("%d mints, %d calls", b.mints(), b.yields())
	}
	if _, err := b.svc.CancelTokenRenewal(t.Context(), b.id, "alice"); err != nil {
		t.Fatalf("nothing noted: %v", err)
	}
	_, err := b.svc.CancelTokenRenewal(t.Context(), uuid.New(), "alice")
	refusal(t, err, http.StatusNotFound)
}

func TestAStoppedAgentsNotedRenewalIsDoneWithoutAStart(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	if _, err := b.svc.Stop(t.Context(), b.id, "alice"); err != nil {
		t.Fatal(err)
	}
	b.pass()
	if a := b.agent(); a.RunState != "STOPPED" || deref(a.CommissionedToken) != "secret-"+b.id.String()+"-2" || len(b.h.launched()) != 1 ||
		b.yields() != 0 || b.waits() != "-" {
		t.Fatalf("%s, launched %v, %d calls, waits for %q", a.RunState, b.h.launched(), b.yields(), b.waits())
	}
	if _, err := b.svc.Restart(t.Context(), b.id, "alice"); err != nil {
		t.Fatal(err)
	}
	b.pass()
	b.nth("-2")
}

// errorCount counts the ERRORs.
type errorCount struct {
	slog.Handler
	mu     sync.Mutex
	errors []string
}

func (l *errorCount) Enabled(context.Context, slog.Level) bool { return true }
func (l *errorCount) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Level >= slog.LevelError {
		l.errors = append(l.errors, r.Message)
	}
	return nil
}
func (l *errorCount) n() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.errors) }

func TestARenewalThatFailsIsTriedAgain(t *testing.T) {
	log := &errorCount{Handler: slog.DiscardHandler}
	b := &busyAgent{env: newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(log) }),
		h: &harnesses{running: map[string]string{}, last: map[string]string{}, heard: map[string][]string{}}}
	b.daemon.on(b.h.answer)
	id, slot := b.placed("w-noted", "go")
	b.id, b.slot = uuid.MustParse(id), slot
	b.rests()
	var clock struct {
		sync.Mutex
		later time.Duration
	}
	b.svc.SetClock(func() time.Time { clock.Lock(); defer clock.Unlock(); return time.Now().Add(clock.later) })
	pass := func(d time.Duration) {
		clock.Lock()
		clock.later += d
		clock.Unlock()
		b.pass()
	}
	b.tokens.set(func(f *fakeTokens) { f.fail = true })
	begun := len(b.h.launched())

	r := b.ask(false)
	if r.Renewed || r.TokenRenewal == nil || r.TokenRenewal.Failures != 1 || r.TokenRenewal.FailedAt == nil ||
		!strings.Contains(deref(r.TokenRenewal.Error), "503") || r.TokenRenewal.WaitsFor != nil {
		t.Fatalf("answer %+v", r.TokenRenewal)
	}
	b.idle()
	b.nth("") // started again, on its old token
	if n := len(b.h.launched()) - begun; n != 1 {
		t.Fatalf("%d starts", n)
	}
	for i, step := range []struct {
		after    time.Duration
		failures int32
		errors   int
	}{{50 * time.Second, 1, 0}, {15 * time.Second, 2, 0}, {100 * time.Second, 2, 0}, {25 * time.Second, 3, 1}, {5 * time.Minute, 4, 1}} {
		pass(step.after)
		if a := b.agent(); a.TokenRenewalFailures != step.failures || log.n() != step.errors || len(b.h.launched())-begun != int(step.failures) {
			t.Fatalf("step %d: %d failures, %d errors, %d starts", i, a.TokenRenewalFailures, log.n(), len(b.h.launched())-begun)
		}
		b.nth("")
	}
	b.tokens.set(func(f *fakeTokens) { f.fail = false })
	pass(9 * time.Minute)
	b.nth("-2")
	if a := b.agent(); a.TokenRenewalRequestedAt != nil || a.TokenRenewalFailures != 0 || a.TokenRenewalError != nil || a.TokenRenewalFailedAt != nil {
		t.Fatal("the request is not cleared")
	}
}

// What the token states cannot be read: that is found out before anything is stopped.
func TestARenewalThatCannotBeReadStopsNothing(t *testing.T) {
	b := newBusy(t)
	// Before the renewal is noted: a pass that has listed the agent goes on with the row as it was (qits-5963).
	b.exec(`update agent_worktree set kind = 'PROJECT', work_id = null, entity_id = null, ticket_id = null, epic_id = null, wrapper_branch = null, work_qualified_id = null, agent_name = 'ui-builder', surface = 'project.ui-builder', token_kind = 'named-agent', token_context = null, project_slug = 'qits' where id = $1`, b.id)
	b.projects.set(func(f *fakeProjects) { f.slugsDown = true })
	b.ask(false)
	b.rests()
	a := b.agent()
	if b.yields() != 0 || len(b.h.launched()) != 1 || a.TokenRenewalFailures != 1 || deref(a.TokenRenewalError) == "" {
		t.Fatalf("%d calls, launched %v, %d failures", b.yields(), b.h.launched(), a.TokenRenewalFailures)
	}
}

// A daemon that does not answer is a reason to wait and no failure, also when it stopped the harness all the same.
func TestARenewalWhoseStopIsNotAnswered(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	b.h.set(func(h *harnesses) { h.loseIdle = true })
	b.rests()
	if a := b.agent(); b.waits() != "DAEMON_UNREACHABLE" || a.TokenRenewalFailures != 0 || b.mints() != 1 {
		t.Fatalf("waits for %q, %d failures", b.waits(), a.TokenRenewalFailures)
	}
	b.h.set(func(h *harnesses) { h.loseIdle = false })
	b.pass()
	b.nth("-2")
}

// next is a new process of this service over the same database and daemon.
func (b *busyAgent) next() {
	d := desk{env: b.env, slot: b.slot, id: b.id}
	d.next()
}

func TestANotedRenewalSurvivesARestartAtEachStep(t *testing.T) {
	t.Run("before the stop", func(t *testing.T) {
		b := newBusy(t)
		b.ask(false)
		b.next()
		if b.waits() == "-" || b.mints() != 1 {
			t.Fatalf("waits for %q", b.waits())
		}
		b.rests()
		b.pass()
		b.nth("-2")
	})
	t.Run("between the stop and the mint", func(t *testing.T) {
		b := newBusy(t)
		b.ask(false)
		b.h.set(func(h *harnesses) { delete(h.running, b.id.String()) }) // it was stopped, and nothing is written
		b.next()
		b.nth("") // on its session and its old token
		b.rests()
		b.pass()
		b.nth("-2")
	})
	t.Run("between the mint and the write", func(t *testing.T) {
		b := newBusy(t)
		b.ask(false)
		b.h.set(func(h *harnesses) { delete(h.running, b.id.String()) })
		if _, err := b.tokens.CommissionAgent(t.Context(), b.id.String(), "", nil, false, ""); err != nil { // nobody stores it
			t.Fatal(err)
		}
		b.next()
		b.rests()
		b.pass()
		b.nth("-3")
	})
	t.Run("after the write", func(t *testing.T) {
		b := newBusy(t)
		b.ask(false)
		b.h.set(func(h *harnesses) { delete(h.running, b.id.String()) })
		tok, err := b.tokens.CommissionAgent(t.Context(), b.id.String(), "", nil, false, "")
		if err != nil {
			t.Fatal(err)
		}
		b.setAgent(b.id.String(), func(a *store.AgentWorktree) {
			a.CommissionedTokenID, a.CommissionedToken, a.StartedAt = &tok.ID, &tok.Value, nil
		})
		b.next()
		b.nth("-2")
		b.rests()
		b.pass()
		if b.waits() != "-" || b.mints() != 2 {
			t.Fatalf("waits for %q, %d mints", b.waits(), b.mints())
		}
	})
}

// qits-idp rotates a standing agent's token in place: no harness runs on the old value when it is minted.
func TestATokenThatIsRotatedInPlaceIsMintedAfterTheStop(t *testing.T) {
	d := newDesk(t)
	d.frame(apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false), false)
	before := d.agentRow(d.id)
	if r, err := d.svc.RenewToken(t.Context(), d.id, false, "alice"); err != nil || r.Renewed {
		t.Fatalf("%v %v", r.Renewed, err)
	}
	mints := func() int {
		d.tokens.mu.Lock()
		defer d.tokens.mu.Unlock()
		return len(d.tokens.projectAsks)
	}
	n, during := mints(), 0
	var command *string
	d.h.set(func(h *harnesses) {
		h.yield = func() { during, command = mints(), d.view().CommandID }
	})
	d.rests(time.Second)
	d.pass()
	after := d.agentRow(d.id)
	if during != n || mints() != n+1 || command != nil {
		t.Fatalf("%d mints before, %d at the stop, %d after, command %v", n, during, mints(), command)
	}
	if deref(after.SessionID) != oldSession || after.EndedSessionID != nil || deref(after.CommissionedToken) == deref(before.CommissionedToken) ||
		after.TokenRenewalRequestedAt != nil || !slices.Equal(d.h.launched(), []string{oldSession, oldSession}) {
		t.Fatalf("session %q, launched %v", deref(after.SessionID), d.h.launched())
	}
	if req := d.startRequest(d.id.String()); req.Env["QITS_TOKEN"] != deref(after.CommissionedToken) || req.NewSession {
		t.Fatal("started on another token, or in a new session")
	}
}

// Its project lets a token go when it is to be of another kind: the renewal is over with it.
func TestATokenOfAnotherKindEndsTheNotedRenewal(t *testing.T) {
	d := newDesk(t)
	d.frame(apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false), false)
	if _, err := d.svc.RenewToken(t.Context(), d.id, false, "alice"); err != nil {
		t.Fatal(err)
	}
	a := d.agentRow(d.id)
	if _, err := d.q.UpdateProjectAgent(t.Context(), store.UpdateProjectAgentParams{ID: a.ID, RepositoryID: repoID, ProjectSlug: a.ProjectSlug,
		Surface: a.Surface, TokenKind: a.TokenKind, TokenContext: a.TokenContext, DropToken: false}); err != nil {
		t.Fatal(err)
	}
	if d.agentRow(d.id).TokenRenewalRequestedAt == nil {
		t.Fatal("a statement that keeps the token cleared the request")
	}
	if _, err := d.q.UpdateProjectAgent(t.Context(), store.UpdateProjectAgentParams{ID: a.ID, RepositoryID: repoID, ProjectSlug: a.ProjectSlug,
		Surface: a.Surface, TokenKind: a.TokenKind, TokenContext: a.TokenContext, DropToken: true}); err != nil {
		t.Fatal(err)
	}
	if d.agentRow(d.id).TokenRenewalRequestedAt != nil {
		t.Fatal("the request outlived the token")
	}
}

// Just after an error it is not known yet whether that was a usage limit (qits-5705), which the harness's end would hide.
func TestANotedRenewalWaitsAfterAnError(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	b.svc.Listener().DaemonFrame(b.slot, daemonproto.AgentActivity{CommandID: b.agent().CommandID, SessionID: ptr("session-1"), State: ptr("IDLE"),
		HookEvent: ptr("Stop"), At: time.Now().UnixMilli(), AgentID: ptr(b.id.String()), AwaitingInput: ptr(true), StoppedOnError: ptr(true)})
	b.idle()
	b.pass()
	if b.waits() != "NOT_QUIET_YET" || b.yields() != 0 || b.mints() != 1 {
		t.Fatalf("waits for %q, %d calls, %d mints", b.waits(), b.yields(), b.mints())
	}
	b.svc.SetClock(func() time.Time { return time.Now().Add(95 * time.Second) })
	b.pass()
	b.nth("-2")
}

// A slow qits-idp mint or revoke during a noted renewal runs off-pass: other agents keep moving in scheduler passes,
// while the renewing agent is never started on its old token and restarts on the new one once qits-idp answers.
func TestASlowIdpDuringNotedRenewalDoesNotBlockOtherAgents(t *testing.T) {
	for _, stage := range []string{"mint", "revoke"} {
		t.Run(stage, func(t *testing.T) {
			b := newBusy(t)
			otherID, otherSlot := b.placed("w-other", "first")
			other := uuid.MustParse(otherID)
			b.hello(otherSlot, currentImage)
			b.pass()
			if len(b.h.launched()) != 2 {
				t.Fatalf("launched %v", b.h.launched())
			}

			b.ask(false)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			b.tokens.set(func(f *fakeTokens) {
				if stage == "mint" {
					f.onMint = func(agentID string) {
						if agentID == b.id.String() {
							once.Do(func() { close(entered) })
							<-release
						}
					}
				} else {
					f.onRevoke = func(string) {
						once.Do(func() { close(entered) })
						<-release
					}
				}
			})

			// Rest without calling b.idle(): the off-pass renewal blocks in qits-idp until release is closed.
			b.svc.Listener().DaemonFrame(b.slot, daemonproto.AgentActivity{
				AgentID: ptr(b.id.String()), CommandID: b.agent().CommandID, SessionID: ptr("session-1"),
				State: ptr(apigen.AgentActivityStateIdle.String()), HookEvent: ptr("Stop"),
				AwaitingInput: ptr(true), At: time.Now().UnixMilli(),
			})
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("off-pass renewal did not reach qits-idp")
			}

			// While qits-idp is blocked, another agent still gets its message on a scheduler pass, and the renewing
			// agent is not started on its old token.
			if _, err := b.svc.Deliver(t.Context(), other, "while renewing", false, "alice"); err != nil {
				t.Fatal(err)
			}
			b.svc.Reconcile(t.Context())
			if p := b.row(otherID).PendingText; p != nil {
				t.Fatalf("other agent was stalled: pending %q", *p)
			}
			if got := b.h.told("session-2"); !slices.Equal(got, []string{"first", "while renewing"}) {
				t.Fatalf("other agent heard %q", got)
			}
			if len(b.h.launched()) != 2 {
				t.Fatalf("renewing agent was started while renewal was in flight: launched %v", b.h.launched())
			}

			close(release)
			b.idle()
			b.nth("-2")
			if len(b.h.launched()) != 3 || b.waits() != "-" {
				t.Fatalf("launched %v, waits for %q", b.h.launched(), b.waits())
			}
		})
	}
}

// Cancelling a noted renewal after a lost yield-idle response forgets the started state so the next pass relaunches
// (or reattaches) the harness instead of leaving it stopped.
func TestCancellingARenewalAfterALostStopRestartsTheHarness(t *testing.T) {
	b := newBusy(t)
	b.ask(false)
	b.h.set(func(h *harnesses) { h.loseIdle = true })
	b.rests()
	if b.waits() != "DAEMON_UNREACHABLE" || b.mints() != 1 || len(b.h.launched()) != 1 {
		t.Fatalf("waits for %q, %d mints, launched %v", b.waits(), b.mints(), b.h.launched())
	}
	b.h.set(func(h *harnesses) { h.loseIdle = false })
	if v, err := b.svc.CancelTokenRenewal(t.Context(), b.id, "alice"); err != nil || v.TokenRenewal != nil {
		t.Fatalf("cancel: %+v %v", v.TokenRenewal, err)
	}
	b.pass()
	b.nth("")
	if b.mints() != 1 || b.waits() != "-" || len(b.h.launched()) != 2 {
		t.Fatalf("%d mints, waits for %q, launched %v", b.mints(), b.waits(), b.h.launched())
	}
}
