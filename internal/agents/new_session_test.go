package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// harnesses is a daemon that runs harnesses by the interface of qits-5513: it starts one in the session it is
// given, in a new one for newSession, and else in the last one it remembers.
type harnesses struct {
	mu       sync.Mutex
	n        int
	running  map[string]string // the session that runs, by agent
	last     map[string]string // the session it remembers
	refuse   string            // the reason of yield-idle's 409
	old      bool              // it knows neither yield-idle nor newSession
	yield    func()            // runs in yield-idle, before its answer
	loseIdle bool              // yield-idle does its work, and its answer is lost
	loseNext bool              // the next start does its work, and its answer is lost
	begun    []string          // the sessions it launched, in order
	heard    map[string][]string
	unnamed  map[string]bool   // agents whose Antigravity has had no turn, so that it has named no session
	refuseAs map[string]string // what a start on this harness is refused with
}

func (h *harnesses) answer(c call) (*daemonhost.Answer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	parts := strings.Split(c.path, "/")
	switch {
	case c.path == daemonhost.AgentWorktrees && c.method == http.MethodPost:
		id := fmt.Sprint(c.body["agentId"])
		if why := h.refuseAs[fmt.Sprint(c.body["harness"])]; why != "" && h.running[id] == "" {
			return answer(409, fmt.Sprintf(`{"message":%q}`, why)), nil
		}
		session, launched := h.running[id], false
		if session == "" {
			launched = true
			switch given, _ := c.body["sessionId"].(string); {
			case c.body["newSession"] == true && !h.old:
				if given != "" {
					return answer(400, `{"message":"a new session has no id"}`), nil
				}
			case given != "":
				session = given
			default:
				session = h.last[id]
			}
			if session == "" {
				h.n++
				session = fmt.Sprintf("session-%d", h.n)
			}
			h.running[id], h.last[id] = session, session
			delete(h.unnamed, id)
			if c.body["harness"] == "AGY" && c.body["sessionId"] == nil {
				h.unnamed[id] = true
			}
			h.begun = append(h.begun, session)
		}
		state := ""
		if text, ok := c.body["instruction"].(string); ok {
			h.heard[session] = append(h.heard[session], text)
			state = `,"instructionState":"TAKEN"`
		}
		if h.loseNext {
			h.loseNext = false
			return nil, &daemonhost.Unread{Status: 200, Err: errors.New("cut off")}
		}
		if h.unnamed[id] {
			return answer(200, fmt.Sprintf(`{"commandId":"cmd-of-%s-%d","launched":%v,"resumed":false}`, session, len(h.begun), launched)), nil
		}
		return answer(200, fmt.Sprintf(`{"commandId":"cmd-of-%s-%d","sessionId":%q,"launched":%v%s}`, session, len(h.begun), session, launched, state)), nil
	case strings.HasSuffix(c.path, "/"+daemonhost.VerbYieldIdle):
		if h.old {
			return answer(404, `{"message":"No such endpoint"}`), nil
		}
		id := parts[1]
		if h.yield != nil {
			h.yield()
		}
		switch {
		case h.running[id] != "" && h.unnamed[id]:
			return answer(409, `{"reason":"STARTING"}`), nil
		case h.refuse != "" && h.running[id] == c.body["sessionId"]:
			return answer(409, `{"reason":"`+h.refuse+`"}`), nil
		case h.running[id] != "" && h.running[id] != c.body["sessionId"]:
			return answer(409, `{"reason":"OTHER_SESSION"}`), nil
		}
		delete(h.running, id)
		if h.loseIdle {
			return nil, errors.New("timeout")
		}
		return answer(200, `{}`), nil
	case strings.HasSuffix(c.path, "/"+daemonhost.VerbYield):
		delete(h.running, parts[1])
	case strings.HasSuffix(c.path, "/"+daemonhost.VerbTurn):
		s := h.running[parts[1]]
		h.heard[s] = append(h.heard[s], fmt.Sprint(c.body["text"]))
	}
	return nil, nil
}

func (h *harnesses) set(change func(h *harnesses)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(h)
}

func (h *harnesses) launched() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.begun)
}

func (h *harnesses) told(session string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.heard[session])
}

const oldSession = "session-of-the-desk"

// desk is a running desk in oldSession that has been idle for an hour, and its daemon.
type desk struct {
	*env
	h    *harnesses
	slot int64
	id   uuid.UUID
}

func newDesk(t *testing.T) *desk {
	t.Helper()
	d := &desk{env: newEnv(t), h: &harnesses{running: map[string]string{}, last: map[string]string{}, heard: map[string][]string{}, unnamed: map[string]bool{}, refuseAs: map[string]string{}}}
	d.daemon.on(d.h.answer)
	up, slot := d.wantedUp(wantDesk())
	d.slot, d.id = slot, uuid.MustParse(up["desk"].AgentID)
	d.rests(time.Hour)
	return d
}

func (d *desk) rests(since time.Duration) {
	d.t.Helper()
	d.frame(apigen.AgentActivityStateIdle.String(), "Stop", ptr(true), false)
	d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-since)) })
}

// frame is a hook of the harness in the session of the row.
func (d *desk) frame(state, hook string, awaiting *bool, background bool) {
	d.t.Helper()
	d.frameOf(deref(d.agentRow(d.id).SessionID), state, hook, awaiting, background)
}

func (d *desk) frameOf(session, state, hook string, awaiting *bool, background bool) {
	d.t.Helper()
	d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(d.id.String()), CommandID: ptr("cmd-of-" + session), SessionID: &session, State: &state,
		HookEvent: &hook, AwaitingInput: awaiting, BackgroundWork: &background, At: time.Now().UnixMilli()})
}

// ends states the desk with a request to end session, asked for that long ago.
func (d *desk) ends(session string, ago time.Duration) agents.ProjectAgentView {
	d.t.Helper()
	w := wantDesk()
	w.EndSession = &agents.EndSession{SessionID: session, AskedAt: time.Now().Add(-ago)}
	v := d.want(w)["desk"]
	d.idle()
	return v
}

func (d *desk) view() agents.ProjectAgentView {
	d.t.Helper()
	all, err := d.svc.ProjectAgentsOf(context.Background(), projectID)
	if err != nil || len(all) != 1 {
		d.t.Fatalf("%+v %v", all, err)
	}
	return all[0]
}

func (d *desk) waitsFor() string {
	d.t.Helper()
	if w := d.view().EndSessionWaitsFor; w != nil {
		return w.String()
	}
	return ""
}

func (d *desk) yields() int {
	return len(d.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYieldIdle))
}

// inNew wants the desk to run in a session that began empty, and oldSession nowhere.
func (d *desk) inNew(session string) {
	d.t.Helper()
	a := d.agentRow(d.id)
	if deref(a.SessionID) != session || deref(a.EndedSessionID) != oldSession || a.EndSessionID != nil || a.EndSessionAskedAt != nil ||
		a.StartedAt == nil || a.CommandID == nil || !d.svc.IsStarted(d.id) || d.waitsFor() != "" {
		d.t.Fatalf("session %q, ended %q, asked %v, started %v, waits for %q", deref(a.SessionID), deref(a.EndedSessionID), a.EndSessionID, a.StartedAt, d.waitsFor())
	}
}

func TestADeskGetsANewSession(t *testing.T) {
	d := newDesk(t)
	before := d.agentRow(d.id)
	d.ends(oldSession, time.Minute) // its kick is the pass
	d.pass()
	d.inNew("session-1")
	req := d.startRequest(d.id.String())
	if !req.NewSession || req.SessionID != nil || req.Restorable {
		t.Fatalf("started with %+v", req)
	}
	now := d.agentRow(d.id)
	if now.ID != before.ID || deref(now.CommissionedToken) != deref(before.CommissionedToken) || *now.WorkspaceID != *before.WorkspaceID ||
		len(d.tokens.deletedIDs()) != 0 || len(d.life.stops) != 0 {
		t.Fatalf("the agent changed: %+v", now)
	}
	// Stated again after it is done, there is nothing to do.
	yields := d.yields()
	if v := d.ends(oldSession, time.Minute); v.EndSessionWaitsFor != nil || d.agentRow(d.id).EndSessionID != nil {
		t.Fatalf("asked again: %+v", v)
	}
	d.pass()
	if d.yields() != yields || !slices.Equal(d.h.launched(), []string{oldSession, "session-1"}) {
		t.Fatalf("%d calls, launched %v", d.yields()-yields, d.h.launched())
	}
}

func TestWhatASessionsEndWaitsFor(t *testing.T) {
	idle, busy, waiting := apigen.AgentActivityStateIdle.String(), apigen.AgentActivityStateBusy.String(), apigen.AgentActivityStateWaiting.String()
	for name, c := range map[string]struct {
		want   string
		ask    time.Duration
		change func(d *desk)
	}{
		"WORKING":         {"WORKING", 4 * time.Hour, func(d *desk) { d.frame(busy, "UserPromptSubmit", ptr(false), false) }},
		"BACKGROUND_WORK": {"BACKGROUND_WORK", 4 * time.Hour, func(d *desk) { d.frame(idle, "Stop", ptr(false), true) }},
		// The view reads it as at rest: the daemon says that it awaits input all the same.
		"background work that takes long": {"BACKGROUND_WORK", 4 * time.Hour, func(d *desk) { d.frame(waiting, "Stop", ptr(true), true) }},
		"DIALOG":                          {"DIALOG", 4 * time.Hour, func(d *desk) { d.frame(waiting, "Notification", ptr(true), false) }},
		"UNHEARD_MESSAGE": {"UNHEARD_MESSAGE", 4 * time.Hour, func(d *desk) {
			d.daemon.on(func(c call) (*daemonhost.Answer, error) {
				if strings.HasSuffix(c.path, "/"+daemonhost.VerbTurn) {
					return answer(200, `{"state":"HELD","reason":"DIALOG"}`), nil
				}
				return d.h.answer(c)
			})
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.PendingText = ptr("a line") })
		}},
		"NOT_QUIET_YET": {"NOT_QUIET_YET", time.Minute, func(d *desk) { d.rests(time.Minute) }},
		"quiet by its last frame alone": {"NOT_QUIET_YET", time.Minute, func(d *desk) {
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, ptr(time.Now()) })
		}},
		"the harness has not said anything": {"STARTING", 4 * time.Hour, func(d *desk) {
			d.svc.Listener().DaemonDisconnected(d.slot)
			d.hello(d.slot, currentImage)
			d.idle()
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.WaitingSince = nil })
		}},
		"NOT_RUNNING": {"NOT_RUNNING", 4 * time.Hour, func(d *desk) {
			d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() })
		}},
		"DAEMON_UNREACHABLE": {"DAEMON_UNREACHABLE", 4 * time.Hour, func(d *desk) { d.daemon.setLive(d.slot, false) }},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDesk(t)
			c.change(d)
			// Not by a statement, which would start a stopped desk again.
			if _, err := d.q.AskEndSession(t.Context(), store.AskEndSessionParams{ID: d.id, SessionID: ptr(oldSession), AskedAt: ptr(time.Now().Add(-c.ask))}); err != nil {
				t.Fatal(err)
			}
			d.pass()
			if got := d.waitsFor(); got != c.want || d.yields() != 0 {
				t.Fatalf("waits for %q, want %q; %d calls", got, c.want, d.yields())
			}
			if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.EndSessionID == nil || a.CommandID == nil {
				t.Fatalf("%+v", a)
			}
		})
	}
}

func TestWhatTheDaemonRefusesIsTriedAgain(t *testing.T) {
	for _, why := range []string{"WORKING", "BACKGROUND_WORK", "DIALOG", "DRAFT", "STARTING", "LINE_BUSY", "OTHER_SESSION", "TOO_OLD", "UNHEARD"} {
		t.Run(why, func(t *testing.T) {
			d := newDesk(t)
			want := why
			d.h.set(func(h *harnesses) {
				h.refuse = why
				switch why {
				case "TOO_OLD":
					h.old, want = true, "DAEMON_TOO_OLD"
				case "UNHEARD":
					want = "LINE_BUSY" // a reason this service does not know
				}
			})
			before := d.agentRow(d.id)
			d.ends(oldSession, time.Minute)
			d.pass()
			a := d.agentRow(d.id)
			if got := d.waitsFor(); got != want {
				t.Fatalf("waits for %q, want %q", got, want)
			}
			if deref(a.SessionID) != oldSession || !sameTimes(a.StartedAt, before.StartedAt) || deref(a.CommandID) != deref(before.CommandID) ||
				d.view().CommandID == nil || len(d.h.launched()) != 1 {
				t.Fatalf("it changed: %+v, launched %v", a, d.h.launched())
			}
			d.h.set(func(h *harnesses) { h.refuse, h.old = "", false })
			d.pass()
			d.inNew("session-1")
		})
	}
}

func sameTimes(a, b *time.Time) bool { return a != nil && b != nil && a.Equal(*b) }

func TestAfterThreeHoursAnyIdleMomentWillDo(t *testing.T) {
	for _, c := range []struct {
		asked time.Duration
		want  string
	}{{3*time.Hour - time.Minute, oldSession}, {3*time.Hour + time.Minute, "session-1"}} {
		d := newDesk(t)
		d.rests(time.Second)
		d.ends(oldSession, c.asked)
		d.pass()
		if got := deref(d.agentRow(d.id).SessionID); got != c.want {
			t.Fatalf("asked %s ago: session %q, want %q", c.asked, got, c.want)
		}
	}
}

// What is said before the lock goes to the old session first; what is said after it, to the new one.
func TestAPromptAroundTheLockIsNotLost(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		d := newDesk(t)
		if _, err := d.svc.Deliver(t.Context(), d.id, "before", false, "alice"); err != nil {
			t.Fatal(err)
		}
		d.idle()
		d.rests(time.Hour)
		d.ends(oldSession, time.Minute)
		d.pass()
		d.inNew("session-1")
		if got := d.h.told(oldSession); !slices.Equal(got, []string{"before"}) {
			t.Fatalf("the old session heard %q", got)
		}
	})
	t.Run("after", func(t *testing.T) {
		d := newDesk(t)
		var during agents.ProjectAgentView
		var once sync.Once
		d.h.set(func(h *harnesses) {
			h.yield = func() {
				once.Do(func() {
					during = d.view()
					if _, err := d.svc.Deliver(context.Background(), d.id, "after", false, "alice"); err != nil {
						t.Error(err)
					}
				})
			}
		})
		d.ends(oldSession, time.Minute)
		d.pass()
		d.inNew("session-1")
		if during.CommandID != nil || during.EndSessionWaitsFor == nil {
			t.Fatalf("while it changes the desk reads %+v", during)
		}
		if got := d.h.told("session-1"); !slices.Equal(got, []string{"after"}) || len(d.h.told(oldSession)) != 0 {
			t.Fatalf("the new session heard %q, the old one %q", got, d.h.told(oldSession))
		}
		if a := d.agentRow(d.id); a.PendingText != nil {
			t.Fatalf("still to hear: %q", *a.PendingText)
		}
	})
}

// next is a new process of this service over the same database and daemon.
func (d *desk) next() {
	d.t.Helper()
	d.cancel()
	d.svc.Wait()
	settings := d.svc.Settings
	d.svc = agents.New(&agents.Service{Settings: settings, Domain: "example.test", DB: d.db, Lifecycle: d.life, Repositories: d.repos,
		Projects: d.projects, Daemon: d.daemon, Tokens: d.tokens, Bus: d.bus, Log: d.svc.Log})
	ctx, cancel := context.WithCancel(context.Background())
	svc := d.svc
	svc.Run(ctx)
	d.t.Cleanup(func() { cancel(); svc.Wait() })
	d.cancel = cancel
	d.hello(d.slot, currentImage)
	d.pass()
}

func TestACrashAtEachStepLeadsToTheNewSession(t *testing.T) {
	t.Run("before the call", func(t *testing.T) {
		d := newDesk(t)
		d.daemon.setLive(d.slot, false)
		d.ends(oldSession, time.Minute)
		d.daemon.setLive(d.slot, true)
		d.next()
		d.rests(time.Hour)
		d.pass()
		d.inNew("session-1")
	})
	t.Run("between the call and the write", func(t *testing.T) {
		d := newDesk(t)
		d.daemon.setLive(d.slot, false)
		d.ends(oldSession, time.Minute)
		d.h.set(func(h *harnesses) { delete(h.running, d.id.String()) }) // the harness is stopped, and nothing is written
		d.daemon.setLive(d.slot, true)
		d.next()
		d.pass()
		d.inNew("session-1")
		if got := d.h.launched(); !slices.Equal(got, []string{oldSession, oldSession, "session-1"}) {
			t.Fatalf("launched %v", got) // resumed first, as the row still said
		}
	})
	t.Run("after the write", func(t *testing.T) {
		d := newDesk(t)
		d.daemon.setLive(d.slot, false)
		d.ends(oldSession, time.Minute)
		d.h.set(func(h *harnesses) { delete(h.running, d.id.String()) })
		if n, err := d.q.EndSession(t.Context(), store.EndSessionParams{ID: d.id, SessionID: oldSession}); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		d.daemon.setLive(d.slot, true)
		d.next()
		d.inNew("session-1")
	})
	t.Run("the answer of the call is lost", func(t *testing.T) {
		d := newDesk(t)
		d.h.set(func(h *harnesses) { h.loseIdle = true })
		d.ends(oldSession, time.Minute)
		d.pass()
		if got := d.waitsFor(); got != "DAEMON_UNREACHABLE" {
			t.Fatalf("waits for %q", got)
		}
		d.h.set(func(h *harnesses) { h.loseIdle = false })
		d.frame(apigen.AgentActivityStateEnded.String(), "SessionEnd", ptr(true), false)
		d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-time.Hour)) })
		d.pass()
		d.inNew("session-1")
	})
}

// Nothing is known of a harness that ended long ago, and there is no hook to wait for.
func TestASessionWhoseHarnessEndedLongAgoIsEnded(t *testing.T) {
	d := newDesk(t)
	d.svc.Listener().DaemonDisconnected(d.slot)
	d.h.set(func(h *harnesses) { delete(h.running, d.id.String()) })
	d.hello(d.slot, currentImage)
	d.idle()
	d.ends(oldSession, time.Minute)
	d.pass()
	d.inNew("session-1")
}

// The daemon began the new session, and nobody heard so: the next start attaches to it.
func TestALostAnswerOfTheStartAttachesToTheNewSession(t *testing.T) {
	d := newDesk(t)
	d.h.set(func(h *harnesses) { h.loseNext = true })
	d.ends(oldSession, time.Minute)
	d.pass()
	d.pass()
	d.inNew("session-1")
	if got := d.h.launched(); !slices.Equal(got, []string{oldSession, "session-1"}) {
		t.Fatalf("launched %v", got)
	}
}

// Another process had sent a start before the end was written: the old session runs again. It is stopped, once it
// rests, and is told nothing.
func TestAnEndedSessionThatRunsAgainIsStopped(t *testing.T) {
	d := newDesk(t)
	resumed := false
	d.daemon.on(func(c call) (*daemonhost.Answer, error) {
		if c.path == daemonhost.AgentWorktrees && c.body["newSession"] == true && !resumed {
			resumed = true
			d.h.set(func(h *harnesses) { h.running[d.id.String()], h.refuse = oldSession, "WORKING" })
		}
		return d.h.answer(c)
	})
	if _, err := d.svc.Stop(t.Context(), d.id, "alice"); err != nil {
		t.Fatal(err)
	}
	if n, err := d.q.EndSession(t.Context(), store.EndSessionParams{ID: d.id, SessionID: oldSession}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.PendingText = ptr("the opening message") })
	d.want(wantDesk())
	d.pass()
	d.pass()
	a := d.agentRow(d.id)
	if a.SessionID != nil || a.StartedAt != nil || a.CommandID != nil || deref(a.PendingText) != "the opening message" ||
		!strings.Contains(deref(a.StartRefusal), "WORKING") {
		t.Fatalf("with the old session running: %+v", a)
	}
	if a.SaidID != nil { // the daemon knows that id as heard, by the old session
		t.Fatal("the message keeps the id under which the old session got it")
	}
	d.h.set(func(h *harnesses) { h.refuse = "" })
	d.pass()
	d.inNew("session-1")
	if got := d.h.told("session-1"); !slices.Equal(got, []string{"the opening message"}) || d.agentRow(d.id).StartRefusal != nil {
		t.Fatalf("the new session heard %q", got)
	}
}

// Another process resumed the session between the stop and the write: nothing is written, and it is done again.
func TestASessionThatWasStartedAgainMeanwhileIsNotWrittenAsEnded(t *testing.T) {
	d := newDesk(t)
	first := true
	d.h.set(func(h *harnesses) {
		h.yield = func() {
			if first {
				first = false
				d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.StartedAt, a.CommandID = ptr(time.Now()), ptr("cmd-of-the-other") })
			}
		}
	})
	d.ends(oldSession, time.Minute)
	d.pass()
	if d.yields() < 3 { // the one that is not written, the one that is, and the one before the new start
		t.Fatalf("%d calls", d.yields())
	}
	d.pass()
	d.inNew("session-1")
}

func TestALateFrameOfTheEndedSessionChangesNothing(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		d := newDesk(t)
		d.ends(oldSession, time.Minute)
		d.pass()
		if restarted {
			d.next()
		}
		d.frame(apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false), false)
		before := d.agentRow(d.id)
		d.frameOf(oldSession, apigen.AgentActivityStateEnded.String(), "SessionEnd", ptr(true), false)
		if now := d.agentRow(d.id); deref(now.SessionID) != "session-1" || now.WaitingSince != nil || !sameTimes(now.LastActivityAt, before.LastActivityAt) {
			t.Fatalf("after a late frame: %+v", now)
		}
		if got := d.view().Activity; !restarted && (got == nil || got.String() != "BUSY") {
			t.Fatalf("the new session reads %v", got)
		}
	}
}

func TestTheNewSessionIsResumedFromThenOn(t *testing.T) {
	d := newDesk(t)
	d.ends(oldSession, time.Minute)
	d.pass()
	d.inNew("session-1")
	if _, err := d.svc.Restart(t.Context(), d.id, "alice"); err != nil {
		t.Fatal(err)
	}
	d.pass()
	resumed := func(when string) {
		t.Helper()
		if req := d.startRequest(d.id.String()); req.NewSession || deref(req.SessionID) != "session-1" {
			t.Fatalf("%s: started with %+v", when, req)
		}
		d.inNew("session-1")
	}
	resumed("a restart")
	// Its container goes, and a new one with a daemon that remembers the old session comes.
	d.gone(d.slot)
	d.setWorkspace(d.slot, func(w *store.Workspace) { w.LeaseID = ptr(uuid.New()) })
	d.h.set(func(h *harnesses) {
		h.running, h.last = map[string]string{}, map[string]string{d.id.String(): oldSession}
	})
	d.daemon.forget()
	d.hello(d.slot, currentImage)
	d.pass()
	resumed("a new container")
}

func TestARequestThatIsLeftOutIsWithdrawn(t *testing.T) {
	d := newDesk(t)
	d.h.set(func(h *harnesses) { h.refuse = "DRAFT" })
	d.ends(oldSession, time.Minute)
	d.pass()
	if v := d.want(wantDesk())["desk"]; v.EndSessionWaitsFor != nil {
		t.Fatalf("still waits for %v", v.EndSessionWaitsFor)
	}
	d.h.set(func(h *harnesses) { h.refuse = "" })
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.EndSessionID != nil || a.EndedSessionID != nil {
		t.Fatalf("%+v", a)
	}

	// Withdrawn while the harness is being stopped: it goes on in its session.
	d.h.set(func(h *harnesses) {
		h.yield = func() {
			if _, err := d.q.AskEndSession(context.Background(), store.AskEndSessionParams{ID: d.id}); err != nil {
				t.Error(err)
			}
		}
	})
	d.ends(oldSession, time.Minute)
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.EndedSessionID != nil || a.StartedAt == nil ||
		!slices.Equal(d.h.launched(), []string{oldSession, oldSession}) {
		t.Fatalf("%+v, launched %v", a, d.h.launched())
	}
}

func TestOnlyTheSessionTheAgentHasIsEnded(t *testing.T) {
	d := newDesk(t)
	if v := d.ends("another", 4*time.Hour); v.EndSessionWaitsFor != nil {
		t.Fatalf("waits for %v", v.EndSessionWaitsFor)
	}
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != oldSession || a.EndSessionID != nil || d.yields() != 0 {
		t.Fatalf("%+v", a)
	}
	// It got another session by itself while the request waited.
	d.daemon.setLive(d.slot, false)
	d.ends(oldSession, time.Minute)
	d.setAgent(d.id.String(), func(a *store.AgentWorktree) { a.SessionID = ptr("after-a-clear") })
	d.daemon.setLive(d.slot, true)
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) != "after-a-clear" || a.EndSessionID != nil || d.yields() != 0 {
		t.Fatalf("%+v", a)
	}
}

func TestAnEntryWithAnUnusableEndIsSkipped(t *testing.T) {
	d := newDesk(t)
	for _, end := range []agents.EndSession{{SessionID: " ", AskedAt: time.Now()}, {SessionID: oldSession}} {
		w := wantDesk()
		w.Surface, w.EndSession = "another.surface", &end
		if v := d.want(w)["desk"]; v.Surface != "project.work" || v.EndSessionWaitsFor != nil {
			t.Fatalf("%+v", v)
		}
	}
}

// A project that states its agent anew with the ended session gets one that begins empty.
func TestANewAgentDoesNotResumeAnEndedSession(t *testing.T) {
	d := newDesk(t)
	d.ends(oldSession, time.Minute)
	d.pass()
	d.want()
	d.h.set(func(h *harnesses) { h.old = true }) // also on a daemon that does not know yield-idle
	id := uuid.MustParse(d.want(wantDesk())["desk"].AgentID)
	if a := d.agentRow(id); id == d.id || a.SessionID != nil || deref(a.EndedSessionID) != oldSession {
		t.Fatalf("%+v", a)
	}
	slot, err := d.q.FindProjectSlot(t.Context(), store.FindProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	d.up(slot.ID)
	d.pass()
	if a := d.agentRow(id); deref(a.SessionID) != "session-2" || !d.startRequest(id.String()).NewSession {
		t.Fatalf("%+v", a)
	}
}

// The waits are the agent's, not the session's.
func TestTheWaitsStayOpen(t *testing.T) {
	d := newDesk(t)
	if _, err := d.db.Exec(t.Context(), `insert into agent_wait (id, agent_id, label, selection, state, created_at)
		values ($1, $2, 'a wait', '{}', 'OPEN', now())`, uuid.New(), d.id); err != nil {
		t.Fatal(err)
	}
	d.ends(oldSession, time.Minute)
	d.pass()
	d.inNew("session-1")
	if open, err := d.q.ListOpenWaitsOfAgents(t.Context(), []uuid.UUID{d.id}); err != nil || len(open) != 1 {
		t.Fatalf("%+v %v", open, err)
	}
}

func TestAStartWithoutANewSessionDoesNotSayTheField(t *testing.T) {
	raw, err := json.Marshal(agents.StartRequest{AgentID: "a"})
	if err != nil || strings.Contains(string(raw), "newSession") {
		t.Fatalf("%s %v", raw, err)
	}
}

// The agents of a project share its container: another one goes on, also in the middle of a turn.
func TestAnotherAgentOfTheWorkspaceGoesOn(t *testing.T) {
	d := newDesk(t)
	other := wantDesk()
	other.Name, other.SessionID = "builder", "session-of-the-builder"
	up := d.want(wantDesk(), other)
	d.pass()
	id := uuid.MustParse(up["builder"].AgentID)
	d.sent(d.slot, daemonproto.AgentActivity{AgentID: ptr(id.String()), CommandID: ptr("cmd-of-the-builder"), SessionID: &other.SessionID,
		State: ptr(apigen.AgentActivityStateBusy.String()), HookEvent: ptr("UserPromptSubmit"), AwaitingInput: ptr(false), At: time.Now().UnixMilli()})
	before := d.agentRow(id)
	if before.StartedAt == nil || *before.WorkspaceID != d.slot {
		t.Fatalf("the other agent is not up: %+v", before)
	}
	end := wantDesk()
	end.EndSession = &agents.EndSession{SessionID: oldSession, AskedAt: time.Now().Add(-time.Minute)}
	d.want(end, other)
	d.pass()
	if a := d.agentRow(d.id); deref(a.SessionID) == oldSession || a.SessionID == nil || deref(a.EndedSessionID) != oldSession {
		t.Fatalf("the desk: %+v", a)
	}
	now := d.agentRow(id)
	if deref(now.SessionID) != other.SessionID || !sameTimes(now.StartedAt, before.StartedAt) || deref(now.CommandID) != deref(before.CommandID) || !d.svc.IsStarted(id) {
		t.Fatalf("the other agent changed: %+v", now)
	}
	for _, c := range d.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYieldIdle) {
		if strings.Contains(c.path, id.String()) {
			t.Fatalf("called %s", c.path)
		}
	}
}
