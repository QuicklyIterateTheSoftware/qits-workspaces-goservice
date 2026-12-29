package agents_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// anew is a harness launched anew for a notice. Its first goal is due and not built yet.
func (g *goals) anew() {
	g.t.Helper()
	g.notice("wake up", true)
}

const gone = "Your subagents from before the relaunch are gone."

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
			g.has(item("qits-3", "IMPLEMENTING"))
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
				g.want(2, gone)
			}
		})
	}
}

// What ran in the harness before has nobody any more, so the first goal of a new one says so (qits-5509). It does not
// wait for the time after the last goal, and the ones after it do not say it again.
func TestANewHarnessIsToldThatItsSubagentsAreGone(t *testing.T) {
	g := newGoals(t)
	needy := needs("qits-9", "IMPLEMENTING", agents.Need{QualifiedID: ptr("qits-90"), Status: "VERIFIED"})
	g.has(needy)
	g.has(needy, item("qits-1", "IMPLEMENTING"))
	g.want(1, "!"+gone)
	g.notice("a message that starts nothing", false)
	g.passes()
	g.want(1)

	g.anew()
	g.passes()
	g.passes()
	said := strings.Join(g.h.said(), "\n")
	if strings.Count(said, "qits-9 (needs qits-90 at VERIFIED)") != 2 || strings.Count(said, gone) != 1 {
		t.Fatalf("said %q", said)
	}
	g.want(2)
	g.again()
	g.want(3, "!"+gone)
}

// Whatever comes between the launch and the goal, the new harness hears once what ran.
func TestWhatRanIsNotForgottenBeforeTheGoal(t *testing.T) {
	for name, between := range map[string]func(g *goals){
		"dropped for a draft": func(g *goals) {
			g.h.set(func(h *harness) { h.state, h.reason, h.drops = "HELD", "DRAFT", true })
			g.passes()
			g.h.set(func(h *harness) { h.state, h.reason = "", "" })
			if v, _ := g.svc.Get(context.Background(), uuid.MustParse(g.id)); v.GoalDueSince == nil {
				g.t.Fatal("a dropped goal is due")
			}
			g.again()
		},
		"the items cannot be read": func(g *goals) {
			g.projects.set(func(f *fakeProjects) { f.workErr = errors.New("away") })
			g.passes()
			g.projects.set(func(f *fakeProjects) { f.workErr = nil })
			g.again()
		},
		"it is busy": func(g *goals) {
			g.on("UserPromptSubmit")
			g.passes()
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
			g.has(item("qits-3", "IMPLEMENTING"))
			g.want(1)
			g.anew()
			between(g)
			if said := strings.Join(g.h.said(), "\n"); strings.Count(said, "Reached when") != 2 || strings.Count(said, gone) != 1 {
				t.Fatalf("said %q", said)
			}
			n := len(g.goals())
			g.passes()
			g.want(n)
		})
	}
}

// A goal that is on its way when the harness is launched was built without what ran: that comes after it.
func TestAGoalOnItsWayDoesNotEndTheNewStart(t *testing.T) {
	g := newGoals(t)
	g.h.set(func(h *harness) { h.state = "HELD" })
	g.has(item("qits-1", "READY_FOR_DEV"))
	g.h.set(func(h *harness) {
		h.state = ""
		h.fail = func() (*daemonhostAnswer, error, bool) {
			return answer(200, `{"delivered":true,"state":"TAKEN","restarted":true}`), nil, true
		}
	})
	g.pass()
	g.h.set(func(h *harness) { h.fail = nil })
	g.want(1, "!"+gone)
	g.passes()
	g.want(2, gone)
	g.passes()
	g.want(2)
}

// A person who looks after the start sees that a goal is due, and since when.
func TestTheViewSaysThatAGoalIsDue(t *testing.T) {
	g := newGoals(t)
	since := func() *time.Time {
		t.Helper()
		v, err := g.svc.Get(context.Background(), uuid.MustParse(g.id))
		if err != nil {
			t.Fatal(err)
		}
		return v.GoalDueSince
	}
	g.passes()
	if at := since(); at != nil {
		t.Fatalf("nothing is due: %v", at)
	}
	g.on("UserPromptSubmit")
	from := time.Now().Add(-time.Millisecond)
	g.has(item("qits-3", "IMPLEMENTING"))
	at := since()
	if at == nil || at.Before(from) || at.After(time.Now()) {
		t.Fatalf("due since %v, not after %v", at, from)
	}
	g.passes()
	if again := since(); again == nil || !again.Equal(*at) {
		t.Fatalf("due since %v, want %v as before", again, at)
	}
	list, err := g.svc.List(context.Background(), nil, nil, nil, "")
	if err != nil || len(list) != 1 || list[0].GoalDueSince == nil {
		t.Fatalf("%+v %v", list, err)
	}
	g.on("Stop")
	g.passes()
	g.want(1)
	if at := since(); at != nil {
		t.Fatalf("it was sent: %v", at)
	}
	g.anew()
	g.on("UserPromptSubmit")
	if since() == nil {
		t.Fatal("a new harness is to get one")
	}
	g.svc.Settings.Goals = false
	if at := since(); at != nil {
		t.Fatalf("goals are off: %v", at)
	}
}
