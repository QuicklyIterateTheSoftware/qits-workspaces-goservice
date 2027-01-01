package agents_test

import (
	"net/http"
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

// An agent of a project whose container stops in the middle of a turn is told to go on (qits-5925).

// works is the hook that begins a turn of the desk's present harness.
func (d *desk) works() {
	d.t.Helper()
	d.hookOf(*d.agentRow(d.id).CommandID, oldSession, "BUSY", "UserPromptSubmit")
}

// containerStops is the container of the desk going, and with it the harness, whose end the daemon reports as a wait for input.
func (d *desk) containerStops() {
	d.t.Helper()
	d.hookOf(*d.agentRow(d.id).CommandID, oldSession, "ENDED", "SessionEnd")
	d.h.set(func(h *harnesses) { clear(h.running) })
	d.gone(d.slot)
}

// back is the container running again. It answers what the desk was started with.
func (d *desk) back() agents.StartRequest {
	d.t.Helper()
	n := len(d.daemon.starts())
	d.hello(d.slot, currentImage)
	d.pass()
	if len(d.daemon.starts()) == n {
		d.t.Fatal("not started again")
	}
	req := d.startRequest(d.id.String())
	if deref(req.SessionID) != oldSession || req.NewSession {
		d.t.Fatalf("not in its session: %+v", req)
	}
	return req
}

func TestAClaudeDeskStoppedInTheMiddleOfATurnIsToldToGoOn(t *testing.T) {
	for name, c := range map[string]struct {
		before func(d *desk)
		want   string
	}{
		"in a turn": {(*desk).works, notify.WrapNotification(agents.ResumeText)},
		"its turn left something in the background": {func(d *desk) {
			d.works()
			d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession), State: ptr("IDLE"),
				HookEvent: ptr("Stop"), AwaitingInput: ptr(false), BackgroundWork: ptr(true), At: time.Now().UnixMilli()})
		}, notify.WrapNotification(agents.ResumeText)},
		"its turn had ended": {func(d *desk) {
			d.works()
			d.hookOf(*d.agentRow(d.id).CommandID, oldSession, "IDLE", "Stop")
		}, ""},
		"it was idle for long": {func(*desk) {}, ""},
		"no hook told that its turn ended": {func(d *desk) {
			d.works()
			d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, SessionID: ptr(oldSession), State: ptr("IDLE"),
				HookEvent: ptr("SessionStart"), At: time.Now().UnixMilli()})
			d.later(2 * time.Hour)
			d.pass() // repairStaleIdle
		}, ""},
		"the harness before says its last word again": {func(d *desk) {
			d.gone(d.slot) // what is in memory of the present one goes
			d.hello(d.slot, currentImage)
			d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: ptr("an-older-one"), SessionID: ptr(oldSession), State: ptr("BUSY"),
				HookEvent: ptr("UserPromptSubmit"), AwaitingInput: ptr(false), At: time.Now().Add(-time.Hour).UnixMilli()})
		}, ""},
		"a message waits": {func(d *desk) {
			d.works()
			d.gone(d.slot)
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.PendingText = ptr("a line") })
		}, "a line"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			c.before(d)
			d.containerStops()
			if got := deref(d.back().Instruction); got != c.want {
				t.Fatalf("told %q, want %q", got, c.want)
			}
		})
	}
}

// The next stop finds it at rest, since its turn ended, or since it never began one.
func TestAClaudeDeskHearsTheResumeTextOnce(t *testing.T) {
	d := newDesk(t)
	d.works()
	d.containerStops()
	if got := deref(d.back().Instruction); got != notify.WrapNotification(agents.ResumeText) {
		t.Fatalf("told %q", got)
	}
	d.containerStops()
	if got := d.back().Instruction; got != nil {
		t.Fatalf("told again: %q", *got)
	}
}

// Its harness runs all the time, so nothing is launched; the container stops only later.
func TestARestartOfTheServiceKeepsThatADeskIsInATurn(t *testing.T) {
	d := newDesk(t)
	d.works()
	launched := len(d.h.launched())
	d.next()
	if n := len(d.h.launched()); n != launched || !d.agentRow(d.id).TurnOpen {
		t.Fatalf("%d launches more, %+v", n-launched, d.agentRow(d.id))
	}
	d.containerStops()
	d.next()
	if req := d.startRequest(d.id.String()); deref(req.Instruction) != notify.WrapNotification(agents.ResumeText) || len(d.h.launched()) != launched+1 {
		t.Fatalf("%d launches, told %+v", len(d.h.launched())-launched, req)
	}
	d.next()
	if d.agentRow(d.id).TurnOpen || len(d.h.launched()) != launched+1 {
		t.Fatalf("%d launches: %+v", len(d.h.launched())-launched, d.agentRow(d.id))
	}
}

// The start did its work and its answer was lost: the next pass finds the harness running, and a daemon gives such a one no text.
func TestALostAnswerOfAStartDoesNotLaunchTheDeskTwice(t *testing.T) {
	d := newDesk(t)
	d.works()
	d.containerStops()
	launched := len(d.h.launched())
	d.h.set(func(h *harnesses) { h.loseNext = true })
	if got := deref(d.back().Instruction); got != notify.WrapNotification(agents.ResumeText) {
		t.Fatalf("told %q", got)
	}
	d.pass()
	if n := len(d.h.launched()) - launched; n != 1 || !d.svc.IsStarted(d.id) {
		t.Fatalf("%d launches", n)
	}
	d.works() // by the text
	d.hookOf(*d.agentRow(d.id).CommandID, oldSession, "IDLE", "Stop")
	d.containerStops()
	if got := d.back().Instruction; got != nil {
		t.Fatalf("told again: %q", *got)
	}
}

// The first hook of the new harness comes before the answer that it was launched.
func TestATurnThatBeginsBeforeTheAnswerOfTheStartIsOpen(t *testing.T) {
	d := newDesk(t)
	d.works()
	d.containerStops()
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		a, err := d.h.answer(c)
		if c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost {
			d.svc.Listener().DaemonFrame(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: ptr("cmd-of-" + oldSession + "-2"), SessionID: ptr(oldSession),
				State: ptr("BUSY"), HookEvent: ptr("UserPromptSubmit"), AwaitingInput: ptr(false), At: time.Now().UnixMilli()})
			time.Sleep(50 * time.Millisecond) // the frame is on the row before the start is
		}
		return a, err
	})
	d.back()
	if a := d.agentRow(d.id); deref(a.CommandID) != "cmd-of-"+oldSession+"-2" || !a.TurnOpen {
		t.Fatalf("%+v", a)
	}
}

// A crash clears waiting_since, and the desk goes on all the same.
func TestAClaudeDeskThatCrashedInATurnIsToldToGoOn(t *testing.T) {
	d := newDesk(t)
	d.works()
	d.h.set(func(h *harnesses) { clear(h.running) })
	n := len(d.daemon.starts())
	d.sent(d.slot, daemonproto.AgentHarnessExit{AgentID: ptr(d.id.String()), CommandID: d.agentRow(d.id).CommandID, ExitCode: ptr(1), StoppedBy: ptr(agents.StoppedBySelf)})
	d.pass()
	if req := d.startRequest(d.id.String()); len(d.daemon.starts()) == n || deref(req.Instruction) != notify.WrapNotification(agents.ResumeText) {
		t.Fatalf("%d starts more, told %+v", len(d.daemon.starts())-n, req)
	}
}

// The daemon gives the others their first prompt again, and a person leads a refinement session.
func TestNoOtherClaudeAgentIsToldToGoOn(t *testing.T) {
	for name, up := range map[string]func(e *env) (string, int64){
		"a worker":           func(e *env) (string, int64) { return e.startedAs(apigen.AgentHarnessClaude) },
		"a dispatched agent": func(e *env) (string, int64) { return e.placed("w-1", "go") },
		"a refinement session": func(e *env) (string, int64) {
			all, slot := e.wantedUp(wantRoom())
			return all["refinement-qits-9"].AgentID, slot
		},
		"the UI builder": func(e *env) (string, int64) {
			id := e.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "")
			e.pass()
			slot := *e.agentRow(id).WorkspaceID
			e.up(slot)
			e.pass()
			return id.String(), slot
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWorkers(t)
			id, slot := up(e)
			if !e.svc.IsStarted(uuid.MustParse(id)) {
				t.Fatal("not started")
			}
			e.present(slot, id, *e.row(id).CommandID, "BUSY", "UserPromptSubmit")
			e.setAgent(id, func(a *store.AgentWorktree) { a.SaidID, a.PendingText = nil, nil })
			if !e.row(id).TurnOpen {
				t.Fatal("not in a turn")
			}
			n := len(e.daemon.starts())
			e.connected(slot, 0) // a new container
			e.pass()
			want := ""
			if name == "the UI builder" {
				want = notify.WrapNotification(agents.ResumeText)
			}
			if req := e.startRequest(id); len(e.daemon.starts()) != n+1 || deref(req.SessionID) != "session-1" || deref(req.Instruction) != want {
				t.Fatalf("%d starts more, told %+v", len(e.daemon.starts())-n, req)
			}
		})
	}
}
