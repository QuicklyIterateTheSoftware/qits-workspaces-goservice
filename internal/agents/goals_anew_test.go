package agents_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// anew is a harness launched anew for a notice. Its first goal is due and not built yet.
func (g *goals) anew() {
	g.t.Helper()
	g.notice("wake up", true)
}

// passes lets a goal be built and typed.
func (g *goals) passes() {
	g.t.Helper()
	g.pass()
	g.pass()
}

func (g *goals) waitsFor(qid string) {
	g.t.Helper()
	id, expires := uuid.MustParse(g.id), time.Now().Add(time.Hour)
	if _, err := g.q.InsertWait(context.Background(), store.InsertWaitParams{ID: uuid.New(), Label: "the build",
		EventName: ptr("EntityTransitioned"), Selection: ptr("{}"), CreatedAt: time.Now(), ExpiresAt: &expires, AgentID: &id,
		WaiterSubject: g.row(g.id).CommissionedTokenSubject, WorkQualifiedID: &qid}); err != nil {
		g.t.Fatal(err)
	}
}

const gone = "Your subagents from before the relaunch are gone."

// What ran in the harness before has nobody any more, so the first goal of a new one says so (qits-5509).
func TestANewHarnessIsToldOfEverything(t *testing.T) {
	g := newGoals(t)
	blocked, needy := item("qits-5", "IMPLEMENTING"), item("qits-9", "IMPLEMENTING")
	blocked.Blocked, blocked.BlockSource = ptr(true), ptr("EXPLICIT")
	needy.Needs = []agents.Need{{QualifiedID: ptr("qits-90"), Status: "VERIFIED"}}
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-3", "IMPLEMENTING"), item("qits-4", "VERIFYING"), blocked, item("qits-8", "VERIFYING"), needy)
	g.waitsFor("qits-8")
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(1, "IMPLEMENTED or later: qits-1, qits-3. VERIFIED or later: qits-4. Or", "!qits-5", "!qits-8", "!qits-9", "!"+gone)
	g.dueNow()
	g.want(1)

	g.anew()
	g.passes()
	text := g.want(2, "IMPLEMENTED or later: qits-1, qits-3. VERIFIED or later: qits-4. Or", gone, "!qits-5", "!qits-8", "!qits-9")
	if strings.ContainsAny(text, "\n<>") {
		t.Fatalf("not one plain line: %q", text)
	}
	g.dueNow()
	if n := strings.Count(strings.Join(g.h.said(), "\n"), "qits-9 (needs qits-90 at VERIFIED)"); n != 2 {
		t.Fatalf("the need is named %d times: %q", n, g.h.said())
	}

	// Later goals of the same harness do not say it again.
	g.holds(append(g.held, item("qits-11", "READY_FOR_DEV"))...)
	g.hears(g.moved("qits-11", "READY_FOR_DEV"))
	g.want(3, "qits-11", "!"+gone)
}

// Whatever comes between the launch and the goal, the new harness hears once what ran.
func TestWhatRanIsNotForgottenBeforeTheGoal(t *testing.T) {
	running := []agents.WorkItem{item("qits-3", "IMPLEMENTING"), item("qits-4", "VERIFYING")}
	for name, between := range map[string]func(g *goals){
		"dropped for a draft": func(g *goals) {
			g.h.set(func(h *harness) { h.state, h.reason, h.drops = "HELD", "DRAFT", true })
			g.passes()
			g.h.set(func(h *harness) { h.state, h.reason = "", "" })
			if v, _ := g.svc.Get(context.Background(), uuid.MustParse(g.id)); v.GoalDueSince == nil {
				g.t.Fatal("a dropped goal is due")
			}
			g.dueNow()
		},
		"the items cannot be read": func(g *goals) {
			g.projects.set(func(f *fakeProjects) { f.workErr = errors.New("away") })
			g.passes()
			g.projects.set(func(f *fakeProjects) { f.workErr = nil })
			g.dueNow()
		},
		"an event, while it is busy": func(g *goals) {
			g.on("UserPromptSubmit")
			g.changes("qits-3")
			g.holds(running...)
			g.hears(g.moved("qits-3", "IMPLEMENTING"), g.moved("qits-3", "IMPLEMENTING"))
			g.on("Stop")
			g.passes()
		},
		"a new service": func(g *goals) {
			was := g.svc
			g.cancel()
			was.Wait()
			g.svc = agents.New(&agents.Service{Settings: was.Settings, Domain: was.Domain, DB: was.DB, Lifecycle: was.Lifecycle,
				Repositories: was.Repositories, Projects: was.Projects, Daemon: was.Daemon, Tokens: was.Tokens, Bus: was.Bus, Log: was.Log})
			ctx, cancel := context.WithCancel(context.Background())
			svc := g.svc
			g.t.Cleanup(func() { cancel(); svc.Wait() })
			g.svc.Run(ctx)
			g.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: *g.row(g.id).WorkspaceID, DaemonVersion: "2026.1227.1"})
			g.idle()
			g.pass()
			g.turn()
			g.passes()
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoalsOf(t, true, false)
			g.holds(running...)
			g.hears(g.moved("qits-3", "IMPLEMENTING"))
			g.want(1)
			g.anew()
			between(g)
			all := g.goals()
			if said := strings.Join(g.h.said(), "\n"); strings.Count(said, "IMPLEMENTED or later: qits-3. VERIFIED or later: qits-4. Or") != 2 || strings.Count(said, gone) != 1 {
				t.Fatalf("said %q of %q", said, all)
			}
			g.hears(g.moved("qits-3", "IMPLEMENTING"))
			g.want(len(all))
		})
	}
}

// A goal that is on its way when the harness is launched was built without what ran: that comes after it.
func TestAGoalOnItsWayDoesNotEndTheNewStart(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-3", "IMPLEMENTING"))
	g.h.set(func(h *harness) { h.state = "HELD" })
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.h.set(func(h *harness) {
		h.state = ""
		h.fail = func() (*daemonhostAnswer, error, bool) {
			return answer(200, `{"delivered":true,"state":"TAKEN","restarted":true}`), nil, true
		}
	})
	g.pass()
	g.h.set(func(h *harness) { h.fail = nil })
	g.want(1, "qits-1, qits-3.", "!"+gone)
	g.passes()
	g.want(2, "qits-1, qits-3.", gone)
	g.passes()
	g.want(2)
}

// The brake holds back nothing that only the harness before was sent.
func TestTheBrakeForgetsWhatTheHarnessBeforeWasSent(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.hears(g.moved("qits-1", "READY_FOR_DEV"))
	g.want(1)
	g.h.set(func(h *harness) { h.state = "HELD" })
	g.holds(item("qits-1", "READY_FOR_DEV"), item("qits-2", "IMPLEMENTED"))
	g.hears(g.moved("qits-2", "IMPLEMENTED"))
	g.want2(2, 1)
	g.h.set(func(h *harness) {
		h.fail = func() (*daemonhostAnswer, error, bool) {
			return answer(200, `{"delivered":false,"state":"HELD","dropped":true,"restarted":true}`), nil, false
		}
	})
	g.pass()
	g.h.set(func(h *harness) { h.state, h.fail = "", nil })
	g.holds(item("qits-1", "READY_FOR_DEV"))
	g.dueNow()
	g.want2(3, 2)
	if last := g.goals()[2]; !strings.Contains(last, "IMPLEMENTED or later: qits-1.") || strings.Contains(last, "qits-2") {
		t.Fatal(last)
	}
}

// An agent that works for hours after its start hears of its items as they are by then.
func TestAnItemThatMovesOnBeforeTheGoal(t *testing.T) {
	g := newGoals(t)
	g.holds(item("qits-3", "IMPLEMENTING"), item("qits-4", "VERIFYING"), item("qits-5", "IMPLEMENTING"))
	g.anew()
	g.on("UserPromptSubmit")
	g.hears(g.moved("qits-5", "IMPLEMENTING"))
	g.want(0)
	g.holds(item("qits-3", "IMPLEMENTED"), item("qits-4", "VERIFIED"), item("qits-5", "IMPLEMENTING"))
	g.hears(g.moved("qits-3", "IMPLEMENTED"), g.moved("qits-4", "VERIFIED"))
	g.want(0)
	g.on("Stop")
	g.passes()
	g.want(1, "IMPLEMENTED or later: qits-5. VERIFIED or later: qits-3. Or", gone, "!qits-4")
}

// A start that resumes the session, and one whose answer was lost, launched a new harness too.
func TestAStartThatLaunchesIsANewHarness(t *testing.T) {
	for name, c := range map[string]struct {
		answers  []string
		goals    int
		recorded bool // the start of the harness that runs
	}{
		"resumed":         {[]string{`{"commandId":"cmd-new","sessionId":"session-1","launched":true,"resumed":true}`}, 1, false},
		"its answer lost": {[]string{`{"commandId":7}`, `{"commandId":"cmd-new","sessionId":"session-1","launched":false}`}, 1, false},
		"attached":        {[]string{`{"commandId":"cmd-old","sessionId":"session-1","launched":false}`}, 0, false},
		// A harness that was launched for a message has another command than the row, and was told already.
		"connected again": {[]string{`{"commandId":"cmd-new","sessionId":"session-1","launched":false}`}, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoalsOf(t, true, false)
			g.holds(item("qits-3", "IMPLEMENTING"))
			g.hears(g.moved("qits-3", "IMPLEMENTING"))
			g.want(1)
			g.setAgent(g.id, func(a *store.AgentWorktree) {
				if a.CommandID = ptr("cmd-old"); !c.recorded {
					a.StartedAt = nil
				} else if a.StartedAt == nil {
					t.Error("its start is not recorded")
				}
			})
			n := 0
			g.daemon.on(func(k call) (*daemonhostAnswer, error) {
				if k.path == daemonhost.AgentWorktrees {
					n++
					return answer(200, c.answers[min(n, len(c.answers))-1]), nil
				}
				return g.h.answer(k)
			})
			g.svc.Listener().DaemonDisconnected(*g.row(g.id).WorkspaceID)
			g.idle()
			g.passes()
			g.turn()
			g.passes()
			if g.want(1 + c.goals); n != len(c.answers) {
				t.Fatalf("%d starts", n)
			}
			if c.goals > 0 {
				g.want(2, "IMPLEMENTED or later: qits-3.", gone)
			}
		})
	}
}

// A person who looks after the start sees that a goal is due, and since when.
func TestTheViewSaysThatAGoalIsDue(t *testing.T) {
	g := newGoals(t)
	view := func() agents.Agent {
		t.Helper()
		v, err := g.svc.Get(context.Background(), uuid.MustParse(g.id))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	g.passes()
	if v := view(); v.GoalDueSince != nil {
		t.Fatalf("nothing is due: %v", v.GoalDueSince)
	}
	g.holds(item("qits-3", "IMPLEMENTING"))
	from := time.Now().Add(-time.Millisecond)
	g.anew()
	g.on("UserPromptSubmit")
	since := view().GoalDueSince
	if since == nil || since.Before(from) || since.After(time.Now()) {
		t.Fatalf("due since %v, not after %v", since, from)
	}
	g.hears(g.moved("qits-3", "IMPLEMENTING"))
	if v := view(); v.GoalDueSince == nil || !v.GoalDueSince.Equal(*since) {
		t.Fatalf("due since %v, want %v as before the event", v.GoalDueSince, since)
	}
	list, err := g.svc.List(context.Background(), nil, nil, nil, "")
	if err != nil || len(list) != 1 || list[0].GoalDueSince == nil {
		t.Fatalf("%+v %v", list, err)
	}
	g.on("Stop")
	g.passes()
	g.want(1, "qits-3")
	if v := view(); v.GoalDueSince != nil {
		t.Fatalf("it was sent: %v", v.GoalDueSince)
	}

	off := newGoals(t, func(a *config.Agents) { a.GoalSettle = time.Hour })
	off.svc.Settings.Goals = false
	if v, err := off.svc.Get(context.Background(), uuid.MustParse(off.id)); err != nil || v.GoalDueSince != nil {
		t.Fatalf("goals are off: %v %v", v.GoalDueSince, err)
	}
}
