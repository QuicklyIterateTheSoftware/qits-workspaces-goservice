package agents_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// harness is one agent's daemon and session: what was typed into the terminal, and what the daemon
// answers. A daemon that knows ids types a message once; an old one types every call.
type harness struct {
	mu     sync.Mutex
	old    bool
	state  string // what a daemon that knows ids answers, "" is TAKEN
	drops  bool   // it keeps no goal that it cannot type
	reason string
	// fail answers a turn instead of the daemon; typed tells whether the text was typed all the same.
	fail  func() (a *daemonhostAnswer, err error, typed bool)
	seen  map[string]bool
	typed []string
	asked []call
	// clear is what it answers when it is to clear a goal, "" for a daemon that cannot; cleared are those goals.
	clear   string
	cleared []string
}

func (h *harness) answer(c call) (*daemonhostAnswer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.path == daemonhost.AgentWorktrees {
		state := ""
		if id, _ := c.body["instructionId"].(string); id != "" && !h.old {
			state = `,"instructionState":"HELD"`
		}
		return answer(200, `{"commandId":"cmd-1","sessionId":"session-1","launched":false`+state+`}`), nil
	}
	if strings.HasSuffix(c.path, "/"+daemonhost.VerbClearGoal) {
		h.cleared = append(h.cleared, fmt.Sprint(c.body["text"]))
		if h.clear == "" {
			return answer(404, `{"message":"No such endpoint"}`), nil
		}
		return answer(200, `{"state":"`+h.clear+`"}`), nil
	}
	if !strings.HasSuffix(c.path, "/"+daemonhost.VerbTurn) {
		return nil, nil
	}
	h.asked = append(h.asked, c)
	text, id := fmt.Sprint(c.body["text"]), fmt.Sprint(c.body["messageId"])
	give := func() {
		if h.old || (!h.seen[id] && h.state != "HELD") {
			h.typed = append(h.typed, text)
			h.seen[id] = true
		}
	}
	if h.fail != nil {
		a, err, typed := h.fail()
		if typed {
			give()
		}
		return a, err
	}
	give()
	if h.old {
		return answer(200, `{"delivered":true,"restarted":false}`), nil
	}
	state := h.state
	if state == "" {
		state = "TAKEN"
	}
	dropped := h.drops && state == "HELD" && c.body["goal"] == true
	return answer(200, fmt.Sprintf(`{"delivered":%t,"state":"%s","reason":"%s","dropped":%t}`, state != "HELD", state, h.reason, dropped)), nil
}

func (h *harness) set(change func(h *harness)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	change(h)
}

func (h *harness) said() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.typed)
}

func (h *harness) ids() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, c := range h.asked {
		out = append(out, fmt.Sprint(c.body["messageId"]))
	}
	return out
}

// errorLog counts the ERROR lines.
type errorLog struct {
	slog.Handler
	mu sync.Mutex
	n  int
}

func (l *errorLog) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelError }
func (l *errorLog) Handle(context.Context, slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	return nil
}
func (l *errorLog) count() int { l.mu.Lock(); defer l.mu.Unlock(); return l.n }

// talk is an agent that works on its first turn, with a clock the test moves.
type talk struct {
	*env
	h      *harness
	id     string
	slot   int64
	errors *errorLog
	// branches says whether the agent's branch holds nothing new; it does at first.
	branches *noNews
	mu       sync.Mutex
	ahead    time.Duration
}

func newTalk(t *testing.T, old bool, change ...func(*config.Agents)) *talk {
	t.Helper()
	k := &talk{h: &harness{old: old, seen: map[string]bool{}}, errors: &errorLog{}, branches: &noNews{}}
	k.env = newEnvWith(t, func(s *agents.Service) {
		s.Log = slog.New(k.errors)
		s.SetClock(k.now)
		s.Branches = k.branches
	}, change...)
	k.id, k.slot = k.placed("w-talk", "go")
	k.daemon.on(k.h.answer)
	k.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: k.slot,
		DaemonVersion: map[bool]string{false: "2026.1222.221838", true: "2026.1222.215237"}[old]})
	k.idle()
	k.on("UserPromptSubmit")
	return k
}

func (k *talk) now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return time.Now().Add(k.ahead)
}

func (k *talk) later(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ahead += d
}

// on is a hook of the agent's harness now; hookAt one at a given time.
func (k *talk) on(hook string) { k.t.Helper(); k.hookAt(hook, k.now()) }

func (k *talk) hookAt(hook string, at time.Time) { k.t.Helper(); k.frame(hook, at, nil) }

// frame is a hook at a given time from a daemon that says since when a dialog is open.
func (k *talk) frame(hook string, at time.Time, dialogSince *int64) {
	k.t.Helper()
	state, awaiting := apigen.AgentActivityStateBusy.String(), ptr(false)
	switch hook {
	case "Stop":
		state, awaiting = apigen.AgentActivityStateIdle.String(), ptr(true)
	case "dialog":
		hook, state, awaiting = "Notification", apigen.AgentActivityStateWaiting.String(), ptr(true)
	case "grace over": // the background work of an idle agent took too long
		hook, state, awaiting = "Stop", apigen.AgentActivityStateWaiting.String(), ptr(true)
	case "idle_prompt":
		hook, state, awaiting = "Notification", apigen.AgentActivityStateWaiting.String(), nil
	}
	k.svc.Listener().DaemonFrame(k.slot, daemonproto.AgentActivity{CommandID: deref2(k.row(k.id).CommandID), SessionID: ptr("session-1"),
		State: ptr(state), HookEvent: ptr(hook), At: at.UnixMilli(), AgentID: ptr(k.id), AwaitingInput: awaiting,
		DialogSince: dialogSince})
	k.idle()
}

func deref2(s *string) *string {
	if s == nil {
		return ptr("cmd-?")
	}
	return s
}

func (k *talk) deliver(text string) {
	k.t.Helper()
	if d, err := k.svc.DeliverToWork(context.Background(), "w-talk", text, false); err != nil || !d.Delivered {
		k.t.Fatalf("%+v %v", d, err)
	}
	k.idle()
}

func (k *talk) wantSaid(texts ...string) {
	k.t.Helper()
	if said := k.h.said(); !slices.Equal(said, texts) {
		k.t.Fatalf("said %q, want %q", said, texts)
	}
}

func (k *talk) wantPending(text string) {
	k.t.Helper()
	r := k.row(k.id)
	if got := deref(r.PendingText); got != text {
		k.t.Fatalf("pending %q, want %q", got, text)
	}
	if text == "" && (r.SaidID != nil || r.SaidText != nil || r.SaidAt != nil || r.SaidFirstAt != nil || r.SaidTries != 0) {
		k.t.Fatalf("a heard message stays on the row: %+v", r)
	}
}

// ticket is the last report to qits-projects: whether the agent waits, and on what.
func (k *talk) ticket() (bool, string) {
	k.t.Helper()
	all := k.projects.reports()
	if len(all) == 0 {
		return false, ""
	}
	last := all[len(all)-1]
	return last.Waiting.Waiting, deref(last.WaitingOn)
}

func (k *talk) wantTicket(waiting bool, on string) {
	k.t.Helper()
	if w, o := k.ticket(); w != waiting || !strings.Contains(o, on) || (on == "" && o != "") {
		k.t.Fatalf("the ticket says waiting %v on %q, want %v on %q", w, o, waiting, on)
	}
}

// replica is another service on the same database, not running.
func (k *talk) replica() *agents.Service {
	was := k.svc
	r := agents.New(&agents.Service{Settings: was.Settings, Domain: was.Domain, DB: was.DB, Lifecycle: was.Lifecycle,
		Repositories: was.Repositories, Projects: was.Projects, Daemon: was.Daemon, Tokens: was.Tokens, Bus: was.Bus, Log: was.Log})
	r.SetClock(k.now)
	return r
}

// wantHeld: every replica shows that the agent's message is held for the reason, "" for none.
func (k *talk) wantHeld(reason string) {
	k.t.Helper()
	for name, svc := range map[string]*agents.Service{"the service": k.svc, "its replica": k.replica()} {
		if v, err := svc.Get(context.Background(), uuid.MustParse(k.id)); err != nil || v.MessageHeldReason != reason {
			k.t.Fatalf("%s shows the reason %q, want %q (%v)", name, v.MessageHeldReason, reason, err)
		}
	}
}

// replaced is a new service on the same database, whose daemon connects anew and replays its last
// frame with the time it had. The old service has ended.
func (k *talk) replaced(version string, replay string, at time.Time) {
	k.t.Helper()
	k.cancel()
	k.svc.Wait()
	k.svc = k.replica()
	ctx, cancel := context.WithCancel(context.Background())
	k.svc.Run(ctx)
	svc := k.svc
	k.t.Cleanup(func() { cancel(); svc.Wait() })
	k.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: k.slot, DaemonVersion: version})
	if replay != "" {
		k.hookAt(replay, at)
	}
	k.pass()
}

const unheardLabel = "not heard yet"

// The measured case (qits-4749): a phase message waits for the turn's end, the daemon accepts it and
// the session never shows it. It stays, the ticket does not wait for a person, and it is said on.
func TestAMessageIsSaidUntilTheSessionTookIt(t *testing.T) {
	k := newTalk(t, false)
	k.h.set(func(h *harness) { h.state = "TYPED" })
	k.deliver("implement it")
	k.pass()
	k.wantSaid()
	k.on("Stop")
	k.pass()
	k.pass()
	k.wantSaid("<q.n>implement it</q.n>")
	k.wantPending("<q.n>implement it</q.n>")
	k.wantTicket(true, unheardLabel)
	ids := k.h.ids()
	if len(ids) < 2 || len(slices.Compact(slices.Clone(ids))) != 1 || ids[0] != k.row(k.id).SaidID.String() {
		t.Fatalf("asked with the ids %v", ids)
	}
	v, err := k.svc.Get(context.Background(), uuid.MustParse(k.id))
	if err != nil || !strings.Contains(deref(v.WaitingOn), unheardLabel) || v.WaitingOnSince == nil {
		t.Fatalf("shown as waiting on %v since %v, %v", v.WaitingOn, v.WaitingOnSince, err)
	}
	k.h.set(func(h *harness) { h.state = "" })
	k.pass()
	k.wantPending("")
	k.wantSaid("<q.n>implement it</q.n>")
	k.wantTicket(false, "")
	if k.row(k.id).WaitingSince != nil {
		t.Fatal("it works on the message and is not waiting")
	}
	k.on("Stop")
	k.wantTicket(true, "")
}

// The reason is on the row, written once per change, and goes with the message (qits-5172).
func TestAHeldMessageShowsItsReason(t *testing.T) {
	held := func(t *testing.T) *talk {
		k := newTalk(t, false)
		k.on("Stop")
		k.h.set(func(h *harness) { h.state, h.reason = "HELD", "WORKING" })
		k.deliver("more")
		k.pass()
		k.wantHeld("WORKING")
		return k
	}
	t.Run("another reason, none, typed", func(t *testing.T) {
		k := held(t)
		for _, c := range [][3]string{{"HELD", "MENU", "MENU"}, {"HELD", "", ""}, {"HELD", "NEW_ONE", "NEW_ONE"}, {"TYPED", "", ""}} {
			k.h.set(func(h *harness) { h.state, h.reason = c[0], c[1] })
			k.pass()
			k.wantHeld(c[2])
		}
	})
	t.Run("the same reason writes nothing", func(t *testing.T) {
		k := held(t)
		version := func() (v string) {
			if err := k.db.QueryRow(context.Background(), "select xmin::text from agent_worktree where id = $1", k.id).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		before, asked := version(), len(k.h.ids())
		k.pass()
		if len(k.h.ids()) == asked || version() != before {
			t.Fatalf("asked %d times, then %d; the row moved: %v", asked, len(k.h.ids()), version() != before)
		}
	})
	t.Run("taken, and the next message has no answer yet", func(t *testing.T) {
		k := held(t)
		k.deliver("and more")
		answers := 0
		k.h.set(func(h *harness) {
			h.fail = func() (*daemonhostAnswer, error, bool) {
				if answers++; answers == 1 {
					return answer(200, `{"delivered":true,"state":"TAKEN"}`), nil, true
				}
				return nil, errors.New("no answer"), false
			}
		})
		k.pass()
		k.pass()
		k.wantPending("<q.n>and more</q.n>")
		k.wantHeld("")
		if k.row(k.id).SaidHeldReason != nil {
			t.Fatal("the reason stays on the row")
		}
	})
	t.Run("a service from before the reason replaced the message", func(t *testing.T) {
		k := held(t)
		k.setAgent(k.id, func(a *store.AgentWorktree) { a.PendingText = ptr("news") })
		k.wantHeld("")
	})
	t.Run("a launch types it", func(t *testing.T) {
		k := held(t)
		if _, err := k.svc.Stop(context.Background(), uuid.MustParse(k.id), "alice"); err != nil {
			t.Fatal(err)
		}
		k.daemon.on(func(q call) (*daemonhostAnswer, error) {
			if q.path == daemonhost.AgentWorktrees {
				return answer(200, `{"commandId":"cmd-2","sessionId":"session-1","launched":true,"instructionState":"TYPED"}`), nil
			}
			return nil, errors.New("no answer")
		})
		if _, err := k.svc.Deliver(context.Background(), uuid.MustParse(k.id), "again", false, "alice"); err != nil {
			t.Fatal(err)
		}
		k.pass()
		k.wantHeld("")
	})
}

// It is asked while the agent works too, and a prompt asks at once.
func TestAPromptAsksForTheMessage(t *testing.T) {
	for _, hook := range []string{"UserPromptSubmit", "PreInvocation"} {
		t.Run(hook, func(t *testing.T) {
			k := newTalk(t, false)
			k.on("Stop")
			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.deliver("more")
			k.wantPending("<q.n>more</q.n>")
			k.h.set(func(h *harness) { h.state = "" })
			k.on(hook) // no pass here: the frame kicks one
			k.wantPending("")
			k.wantSaid("<q.n>more</q.n>")
			k.wantTicket(false, "")
		})
	}
}

func TestAReplacedServiceSaysNoMessageTwice(t *testing.T) {
	lost := func() (*daemonhostAnswer, error, bool) { return nil, errors.New("the answer was lost"), true }
	t.Run("a daemon that knows ids", func(t *testing.T) {
		k := newTalk(t, false)
		k.on("Stop")
		k.h.set(func(h *harness) { h.fail = lost })
		k.deliver("more")
		k.wantSaid("<q.n>more</q.n>")
		k.wantPending("<q.n>more</q.n>")
		k.h.set(func(h *harness) { h.fail = nil })
		k.replaced("2026.1222.221838", "UserPromptSubmit", k.now())
		k.wantPending("")
		k.wantSaid("<q.n>more</q.n>")
		if ids := slices.Compact(k.h.ids()); len(ids) != 1 {
			t.Fatalf("asked with the ids %v", ids)
		}
	})
	t.Run("an old daemon, the replayed prompt", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("Stop")
		k.h.set(func(h *harness) { h.fail = lost })
		k.deliver("more")
		at := k.now()
		k.h.set(func(h *harness) { h.fail = nil })
		k.later(10 * time.Minute)
		k.replaced("2026.1222.215237", "UserPromptSubmit", at)
		k.wantPending("")
		k.wantSaid("<q.n>more</q.n>")
	})
	t.Run("an old daemon, the replayed end of the message's turn", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("Stop")
		k.deliver("more")
		at := k.now().Add(3 * time.Second)
		k.later(10 * time.Minute)
		k.replaced("", "Stop", at)
		k.wantPending("")
		k.wantSaid("<q.n>more</q.n>")
		k.wantTicket(true, "")
	})
	t.Run("an old daemon, the end of the turn before", func(t *testing.T) {
		k := newTalk(t, true)
		stopped := k.now()
		k.on("Stop")
		k.deliver("more")
		k.later(10 * time.Minute)
		k.replaced("", "Stop", stopped)
		k.wantPending("<q.n>more</q.n>")
		k.wantSaid("<q.n>more</q.n>") // it may still show: the connection is new
		k.later(61 * time.Second)
		k.pass()
		k.wantSaid("<q.n>more</q.n>", "<q.n>more</q.n>")
	})
}

func TestWhatComesMeanwhileIsSaidNext(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			k := newTalk(t, old)
			k.on("Stop")
			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.deliver("one")
			k.deliver("two")
			k.pass()
			k.wantPending("<q.n>one</q.n>\n\n<q.n>two</q.n>")
			k.wantSaid("<q.n>one</q.n>")
			k.h.set(func(h *harness) { h.state = "" })
			k.later(3 * time.Second)
			k.on("UserPromptSubmit")
			if old {
				k.wantPending("<q.n>two</q.n>")
				k.on("Stop")
				k.wantSaid("<q.n>one</q.n>", "<q.n>two</q.n>")
				k.on("UserPromptSubmit")
			} else {
				k.on("Stop")
			}
			k.wantPending("")
			k.wantSaid("<q.n>one</q.n>", "<q.n>two</q.n>")
			if ids := slices.Compact(k.h.ids()); len(ids) != 2 {
				t.Fatalf("ids %v", ids)
			}
		})
	}
}

// An old daemon types every call, so its frames decide.
func TestAnOldDaemonIsToldAgainOnlyWhenNothingShowsTheMessage(t *testing.T) {
	t.Run("three times at most", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("Stop")
		k.deliver("more")
		k.pass()
		k.later(50 * time.Second)
		k.pass()
		k.wantSaid("<q.n>more</q.n>")
		k.wantTicket(true, unheardLabel)
		k.on("idle_prompt")
		k.later(11 * time.Second)
		k.pass()
		k.wantSaid("<q.n>more</q.n>", "<q.n>more</q.n>")
		for range 6 {
			k.later(2 * time.Minute)
			k.pass()
		}
		k.wantSaid("<q.n>more</q.n>", "<q.n>more</q.n>", "<q.n>more</q.n>")
		k.wantPending("<q.n>more</q.n>")
		k.wantTicket(true, unheardLabel)
		// Whatever the agent is prompted with then ends it.
		k.on("UserPromptSubmit")
		k.wantPending("")
	})
	t.Run("not while it works", func(t *testing.T) {
		k := newTalk(t, true, func(a *config.Agents) { a.LaunchWindow = time.Minute })
		k.deliver("more")
		k.wantSaid()
		k.later(2 * time.Minute)
		k.pass() // the window is over: typed, and the harness queues it
		k.later(2 * time.Minute)
		k.pass()
		k.wantSaid("<q.n>more</q.n>")
		k.on("Stop")
		k.wantPending("")
		k.wantTicket(true, "")
	})
	t.Run("not into a dialog", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("dialog")
		k.deliver("more")
		k.pass()
		k.wantSaid()
		k.wantTicket(true, "") // only a person can answer it
		k.on("Stop")
		k.wantSaid("<q.n>more</q.n>")
		k.wantTicket(true, unheardLabel)
	})
	t.Run("a grace that is over is no dialog", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("idle_prompt")
		k.on("grace over")
		k.deliver("more")
		k.wantSaid("<q.n>more</q.n>")
		k.on("UserPromptSubmit")
		k.wantPending("")
	})
	t.Run("a refusal is no try", func(t *testing.T) {
		k := newTalk(t, true)
		k.on("Stop")
		k.h.set(func(h *harness) {
			h.fail = func() (*daemonhostAnswer, error, bool) { return answer(503, `{"message":"busy"}`), nil, false }
		})
		k.deliver("more")
		for range 5 {
			k.pass()
		}
		if r := k.row(k.id); r.SaidAt != nil || r.SaidTries != 0 || r.SaidID == nil {
			t.Fatalf("row %+v", r)
		}
		k.h.set(func(h *harness) { h.fail = nil })
		k.pass()
		k.wantSaid("<q.n>more</q.n>")
	})
}

// A service from before the ids says the text and clears it.
func TestAMessageTheOldServiceClearedIsForgotten(t *testing.T) {
	for name, next := range map[string]string{"nothing else": "", "another one": "news"} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, false)
			k.on("Stop")
			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.deliver("more")
			k.setAgent(k.id, func(a *store.AgentWorktree) {
				a.PendingText = nil
				if next != "" {
					a.PendingText = &next
				}
			})
			k.h.set(func(h *harness) { h.state = "" })
			k.pass()
			k.wantPending("")
			if next == "" {
				k.wantSaid("<q.n>more</q.n>")
			} else {
				k.wantSaid("<q.n>more</q.n>", "news")
			}
		})
	}
}

func TestAnUnheardMessageIsReportedOnce(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			k := newTalk(t, old)
			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.on("Stop")
			k.deliver("more")
			attention := func() string { return deref(k.row(k.id).AttentionCode) }
			for range 4 {
				k.later(70 * time.Second)
				k.pass()
			}
			if attention() != "" || k.errors.count() != 0 {
				t.Fatalf("reported early: %s", attention())
			}
			k.later(70 * time.Second)
			k.pass()
			k.pass()
			if attention() != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
				t.Fatalf("attention %q, %d errors", attention(), k.errors.count())
			}
			reason := deref(k.row(k.id).AttentionReason)
			if !strings.HasPrefix(reason, "The platform's message of ") || strings.Contains(reason, "typed 3 times") != old {
				t.Fatalf("reason %q", reason)
			}
			k.wantTicket(true, unheardLabel)
			if len(k.projects.blocked()) != 0 {
				t.Fatal("the ticket was blocked")
			}
			// The next service finds it reported.
			k.replaced(map[bool]string{false: "2026.1223.1", true: ""}[old], "idle_prompt", k.now())
			k.pass()
			if attention() != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
				t.Fatalf("after a replacement: attention %q, %d errors", attention(), k.errors.count())
			}
			k.h.set(func(h *harness) { h.state = "" })
			k.on("UserPromptSubmit")
			k.wantPending("")
			if attention() != "" {
				t.Fatalf("attention %q after it was heard", attention())
			}
		})
	}
}

// qits-5071: a pass that reads the row before the Stop's row write counts no busy time.
func TestTheEndOfALongTurnIsNoAlarm(t *testing.T) {
	k := newTalk(t, false)
	k.h.set(func(h *harness) { h.state = "HELD" })
	k.deliver("more")
	k.attachedStart()
	k.later(7 * time.Minute)
	k.pass()
	k.on("Stop")
	// The row as a pass reads it a moment before the sink wrote the Stop.
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.WaitingSince = nil })
	k.pass()
	if c := deref(k.row(k.id).AttentionCode); c == apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 0 {
		t.Fatalf("attention %q, %d errors", c, k.errors.count())
	}
}

// A message the agent does not take after its turn ended still raises the alarm; idle frames do not
// restart the clock.
func TestAMessageUnheardAfterTheTurnStillAlarms(t *testing.T) {
	k := newTalk(t, false)
	k.h.set(func(h *harness) { h.state = "HELD" })
	k.deliver("more")
	k.attachedStart()
	k.later(7 * time.Minute)
	k.on("Stop")
	for range 3 {
		k.later(2 * time.Minute)
		k.on("idle_prompt")
		k.pass()
	}
	if c := deref(k.row(k.id).AttentionCode); c != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
		t.Fatalf("attention %q, %d errors", c, k.errors.count())
	}
}

// attachedStart leaves the message as a start leaves it that attached to the working harness: begun, typed never.
func (k *talk) attachedStart() {
	k.t.Helper()
	first := k.now().Truncate(time.Microsecond)
	k.setAgent(k.id, func(a *store.AgentWorktree) {
		a.SaidID, a.SaidText, a.SaidFirstAt, a.SaidAt, a.SaidTries = ptr(uuid.New()), a.PendingText, &first, nil, 0
	})
}

func TestAMessageBehindADialogOrAWorkingAgentIsNoAlarm(t *testing.T) {
	for _, hook := range []string{"dialog", "UserPromptSubmit"} {
		t.Run(hook, func(t *testing.T) {
			k := newTalk(t, false, func(a *config.Agents) { a.LaunchWindow = time.Millisecond })
			k.h.set(func(h *harness) { h.state, h.reason = "HELD", "DIALOG" })
			k.on(hook)
			k.deliver("more")
			for range 4 {
				k.later(10 * time.Minute)
				k.pass()
			}
			if r := k.row(k.id); r.AttentionCode != nil && *r.AttentionCode == apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 0 {
				t.Fatalf("attention %v, %d errors", deref(r.AttentionCode), k.errors.count())
			}
			k.wantTicket(hook == "dialog", "")
			k.wantPending("<q.n>more</q.n>")
		})
	}
}

// qits-5876: a daemon holding a message as HELD WORKING suppresses MESSAGE_UNHEARD up to 30m and
// grants UnheardAfter after transitioning out of HELD WORKING; other HELD reasons still alarm.
func TestAMessageHeldWorkingSuppressesAlarmUntilCapOrGrace(t *testing.T) {
	t.Run("held working past UnheardAfter then typed and taken", func(t *testing.T) {
		k := newTalk(t, false)
		k.on("Stop")
		k.h.set(func(h *harness) { h.state, h.reason = "HELD", "WORKING" })
		k.deliver("more")
		k.later(6 * time.Minute)
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("while HELD WORKING at 6m: attention %q, %d errors", c, k.errors.count())
		}
		k.h.set(func(h *harness) { h.state, h.reason = "TYPED", "" })
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("right after TYPED: attention %q, %d errors", c, k.errors.count())
		}
		k.h.set(func(h *harness) { h.state = "" })
		k.pass()
		k.wantPending("")
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("after TAKEN: attention %q, %d errors", c, k.errors.count())
		}
	})

	t.Run("stuck held working alarms past 30m cap", func(t *testing.T) {
		k := newTalk(t, false)
		k.on("Stop")
		k.h.set(func(h *harness) { h.state, h.reason = "HELD", "WORKING" })
		k.deliver("more")
		k.later(29 * time.Minute)
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("at 29m: attention %q, %d errors", c, k.errors.count())
		}
		k.later(2 * time.Minute)
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
			t.Fatalf("at 31m: attention %q, %d errors", c, k.errors.count())
		}
	})

	t.Run("held working then typed without taken alarms after UnheardAfter", func(t *testing.T) {
		k := newTalk(t, false)
		k.on("Stop")
		k.h.set(func(h *harness) { h.state, h.reason = "HELD", "WORKING" })
		k.deliver("more")
		k.later(6 * time.Minute)
		k.pass()
		k.h.set(func(h *harness) { h.state, h.reason = "TYPED", "" })
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("right after TYPED: attention %q, %d errors", c, k.errors.count())
		}
		k.later(4 * time.Minute)
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
			t.Fatalf("4m after TYPED: attention %q, %d errors", c, k.errors.count())
		}
		k.later(2 * time.Minute)
		k.pass()
		if c := deref(k.row(k.id).AttentionCode); c != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
			t.Fatalf("6m after TYPED: attention %q, %d errors", c, k.errors.count())
		}
	})

	for _, reason := range []string{"DRAFT", "MENU", "DIALOG"} {
		t.Run("other held reason "+reason+" alarms at UnheardAfter", func(t *testing.T) {
			k := newTalk(t, false)
			k.on("Stop")
			k.h.set(func(h *harness) { h.state, h.reason = "HELD", reason })
			k.deliver("more")
			k.later(4 * time.Minute)
			k.pass()
			if c := deref(k.row(k.id).AttentionCode); c != "" || k.errors.count() != 0 {
				t.Fatalf("at 4m (%s): attention %q, %d errors", reason, c, k.errors.count())
			}
			k.later(2 * time.Minute)
			k.pass()
			if c := deref(k.row(k.id).AttentionCode); c != apigen.AttentionCodeMessageUnheard.String() || k.errors.count() != 1 {
				t.Fatalf("at 6m (%s): attention %q, %d errors", reason, c, k.errors.count())
			}
		})
	}
}

// The start's launch prompt is a message too.
func TestALaunchCarriesTheMessageUntilItIsTaken(t *testing.T) {
	for name, c := range map[string]struct {
		state string
		says  func(k *talk)
	}{
		"a daemon that knows ids": {`,"instructionState":"TYPED"`, func(k *talk) { k.pass() }},
		"an old daemon":           {``, func(k *talk) { k.on("UserPromptSubmit") }},
	} {
		t.Run(name, func(t *testing.T) {
			k := newTalk(t, c.state == "")
			if _, err := k.svc.Stop(context.Background(), uuid.MustParse(k.id), "alice"); err != nil {
				t.Fatal(err)
			}
			k.daemon.forget()
			k.daemon.on(func(q call) (*daemonhostAnswer, error) {
				if q.path == daemonhost.AgentWorktrees {
					return answer(200, `{"commandId":"cmd-2","sessionId":"session-1","launched":true`+c.state+`}`), nil
				}
				return k.h.answer(q)
			})
			if _, err := k.svc.Deliver(context.Background(), uuid.MustParse(k.id), "again", false, "alice"); err != nil {
				t.Fatal(err)
			}
			k.h.set(func(h *harness) { h.state = "TYPED" })
			k.pass()
			k.wantPending("again")
			starts := k.daemon.starts()
			if len(starts) != 1 || starts[0].body["instruction"] != "again" || starts[0].body["instructionId"] != k.row(k.id).SaidID.String() {
				t.Fatalf("starts %v", starts)
			}
			k.h.set(func(h *harness) { h.state, h.seen[k.row(k.id).SaidID.String()], h.typed = "", true, nil })
			c.says(k)
			k.wantPending("")
			k.wantSaid()
		})
	}
}

// Attached to a harness that works, the start typed nothing: the end of that turn confirms nothing.
func TestAnAttachedHarnessHasHeardNothing(t *testing.T) {
	k := newTalk(t, true)
	k.deliver("more")
	first := true
	k.daemon.on(func(q call) (*daemonhostAnswer, error) {
		if q.path == daemonhost.AgentWorktrees && first {
			first = false
			return nil, errors.New("no answer")
		}
		return k.h.answer(q)
	})
	k.setAgent(k.id, func(a *store.AgentWorktree) { a.CommandID = ptr("cmd-1") })
	k.replaced("", "UserPromptSubmit", k.now())
	k.wantPending("<q.n>more</q.n>")
	k.later(5 * time.Second)
	k.pass()
	k.wantSaid()
	k.on("Stop")
	k.wantSaid("<q.n>more</q.n>")
	k.wantPending("<q.n>more</q.n>")
	k.on("UserPromptSubmit")
	k.wantPending("")
}

// The cleanup's prompt never takes the place of a message that came during its check.
func TestTheCleanupPromptLeavesAMessageAlone(t *testing.T) {
	k := newTalk(t, false)
	k.setAgent(k.id, func(a *store.AgentWorktree) {
		a.State, a.EntityStatus = apigen.AgentStateObsolete.String(), ptr("DONE")
	})
	k.on("Stop")
	k.idleLongAgo(k.id)
	came := false
	k.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/"+daemonhost.VerbCleanupCheck) {
			if !came {
				came = true
				k.setAgent(k.id, func(a *store.AgentWorktree) { a.PendingText = ptr("news") })
			}
			return answer(200, `{"clean":false,"dirty":["wrapper"],"unpushed":[]}`), nil
		}
		return k.h.answer(c)
	})
	k.pass()
	k.wantPending("news")
	if k.row(k.id).CleanupPromptedAt != nil {
		t.Fatal("counted as prompted")
	}
	k.pass()
	k.wantSaid("news")
}

// An ad-hoc agent's daemon holds a turn for the person. An old one is told it once, as before; one
// that knows ids is asked until it is taken, and nobody is alarmed meanwhile.
func TestAnAdhocAgentsMessage(t *testing.T) {
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprintf("old=%v", old), func(t *testing.T) {
			e := newAdhocEnv(t, func(a *config.Agents) { a.UnheardAfter = time.Millisecond })
			a := e.runningAdhoc("fox")
			h := &harness{old: old, state: "HELD", seen: map[string]bool{}}
			e.daemon.on(h.answer)
			if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(a.AgentID), "the build is green", false, ""); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				e.pass()
			}
			r := e.row(a.AgentID)
			if (r.PendingText == nil) != old || r.AttentionCode != nil {
				t.Fatalf("row %+v", r)
			}
			if !old {
				h.set(func(h *harness) { h.state = "" })
				e.pass()
				e.pass()
			}
			if said := h.said(); !slices.Equal(said, []string{"<q.n>the build is green</q.n>"}) || e.row(a.AgentID).PendingText != nil {
				t.Fatalf("said %q, row %+v", said, e.row(a.AgentID))
			}
		})
	}
}

// An ad-hoc agent's message that was typed and stays unheard is shown in its waitingOn, and does nothing
// else (qits-5649). The time that it was held does not count.
func TestAnAdhocAgentsUnheardMessageIsShown(t *testing.T) {
	e := newAdhocEnv(t)
	at := time.Now()
	e.svc.SetClock(func() time.Time { return at })
	a := e.runningAdhoc("fox")
	h := &harness{state: "HELD", reason: "DRAFT", seen: map[string]bool{}}
	e.daemon.on(h.answer)
	want := func(when string, shown bool) {
		t.Helper()
		e.pass()
		v, err := e.svc.Get(context.Background(), uuid.MustParse(a.AgentID))
		if err != nil {
			t.Fatal(err)
		}
		if on := deref(v.WaitingOn); strings.Contains(on, unheardLabel) != shown || (!shown && on != "") || (v.WaitingOnSince != nil) != shown {
			t.Fatalf("%s: waiting on %q since %v", when, on, v.WaitingOnSince)
		}
		if v.Attention != nil || len(v.Waits) != 0 {
			t.Fatalf("%s: attention %+v, waits %v", when, v.Attention, v.Waits)
		}
		if r := e.projects.reports(); len(r) != 0 {
			t.Fatalf("%s: qits-projects was told %+v", when, r)
		}
	}
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(a.AgentID), "the build is green", false, ""); err != nil {
		t.Fatal(err)
	}
	want("held", false)
	at = at.Add(time.Hour)
	want("held for an hour", false)
	h.set(func(h *harness) { h.state, h.reason = "TYPED", "" })
	want("typed just now", false)
	at = at.Add(4 * time.Minute)
	want("typed 4 minutes ago", false)
	at = at.Add(time.Minute)
	want("typed 5 minutes ago", true)
	h.set(func(h *harness) { h.state, h.reason = "HELD", "MENU" })
	want("held again", false)
	h.set(func(h *harness) { h.state, h.reason = "TYPED", "" })
	want("typed again", true)
	h.set(func(h *harness) { h.state = "" })
	want("taken", false)
	if e.row(a.AgentID).PendingText != nil {
		t.Fatal("the message is still there")
	}
}

// While a dialog is open, that is what the agent waits for.
func TestAnAdhocAgentsUnheardMessageIsNotShownBehindADialog(t *testing.T) {
	e := newAdhocEnv(t)
	at := time.Now()
	e.svc.SetClock(func() time.Time { return at })
	a := e.runningAdhoc("fox")
	e.daemon.on((&harness{state: "TYPED", seen: map[string]bool{}}).answer)
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(a.AgentID), "the build is green", false, ""); err != nil {
		t.Fatal(err)
	}
	e.pass()
	at = at.Add(5 * time.Minute)
	shows := func(when string, dialogSince *int64, shown bool) {
		t.Helper()
		row := e.row(a.AgentID)
		e.sent(*row.WorkspaceID, daemonproto.AgentActivity{CommandID: deref2(row.CommandID), State: ptr(apigen.AgentActivityStateBusy.String()),
			HookEvent: ptr("UserPromptSubmit"), At: at.UnixMilli(), AgentID: ptr(a.AgentID), DialogSince: dialogSince})
		e.pass()
		v, err := e.svc.Get(context.Background(), uuid.MustParse(a.AgentID))
		if err != nil {
			t.Fatal(err)
		}
		if on := deref(v.WaitingOn); strings.Contains(on, unheardLabel) != shown {
			t.Fatalf("%s: waiting on %q", when, on)
		}
	}
	shows("before the dialog", nil, true)
	shows("a dialog is open", ptr(at.UnixMilli()), false)
	at = at.Add(time.Second)
	shows("after the dialog", nil, true)
}
