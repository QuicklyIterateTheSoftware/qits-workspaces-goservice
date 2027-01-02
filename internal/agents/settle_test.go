package agents_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
)

// A daemon types a /rename when the agent gets idle and when it gets new facts. A turn sent at the
// same time lands in the rename on a daemon older than qits-4749. So it waits, and then goes out
// without another event: the sweep runs every hour here.
func TestATurnWaitsUntilTheDaemonCannotTypeARename(t *testing.T) {
	const settle = 400 * time.Millisecond
	for name, event := range map[string]func(e *env, slot int64, id string){
		"the end of a turn": func(e *env, slot int64, id string) {
			e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
		},
		"new facts for an idle agent": func(e *env, slot int64, id string) {
			e.frame(slot, id, apigen.AgentActivityStateWaiting.String(), "Notification", nil)
			if m, err := e.svc.MarkEntity(context.Background(), "w-settle", agents.Facts{Title: ptr("Another title")}, nil, nil); err != nil || !m.Applied {
				e.t.Fatalf("%+v %v", m, err)
			}
		},
		"attached again, as after a restart of the service": func(e *env, slot int64, _ string) {
			e.svc.Listener().DaemonDisconnected(slot)
			e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
			e.idle()
			e.pass() // a live service sweeps every 5 s
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(a *config.Agents) { a.SettleBeforeTurn = settle })
			id, slot := e.placed("w-settle", "go")
			var mu sync.Mutex
			var said []time.Time
			e.daemon.on(func(c call) (*daemonhost.Answer, error) {
				if c.method == http.MethodPost && c.path == daemonhost.AgentWorktrees {
					return answer(200, `{"commandId":"cmd-1","sessionId":"session-1","launched":false}`), nil
				}
				if strings.HasSuffix(c.path, "/"+daemonhost.VerbTurn) {
					mu.Lock()
					defer mu.Unlock()
					said = append(said, time.Now())
				}
				return nil, nil
			})
			times := func() []time.Time {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(said)
			}
			e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
			if d, err := e.svc.DeliverToWork(context.Background(), "w-settle", "more", false); err != nil || !d.Delivered {
				t.Fatalf("%+v %v", d, err)
			}
			e.pass()
			if len(times()) != 0 {
				t.Fatal("said to a busy agent")
			}

			since := time.Now()
			event(e, slot, id)
			for range 1000 {
				if len(times()) > 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if at := times(); len(at) != 1 || at[0].Sub(since) < settle {
				t.Fatalf("said %v after the event at %v", at, since)
			}
			e.idle()
			if turns := e.daemon.turns(); !slices.Equal(turns, []string{"<q.n>more</q.n>"}) || e.row(id).PendingText != nil {
				t.Fatalf("turns %v, still waiting %v", turns, e.row(id).PendingText)
			}
		})
	}
}

// With SettleBeforeTurn == 0, a turn goes out immediately even when the service clock precedes the
// agent's recorded idleAt (for example, after a clock skew or truncated test clock).
func TestZeroSettleDeliversImmediatelyWhenClockPrecedesIdleAt(t *testing.T) {
	e := newEnv(t, func(a *config.Agents) { a.SettleBeforeTurn = 0 })
	id, slot := e.placed("w-settle-zero", "go")
	e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))

	idleAt := time.Now().UTC().Add(time.Second)
	e.svc.IdleSince(e.row(id), idleAt)
	now := idleAt.Add(-2 * time.Millisecond)
	e.svc.SetClock(func() time.Time { return now })

	if d, err := e.svc.DeliverToWork(context.Background(), "w-settle-zero", "more", false); err != nil || !d.Delivered {
		t.Fatalf("%+v %v", d, err)
	}
	e.pass()

	if turns := e.daemon.turns(); !slices.Equal(turns, []string{"<q.n>more</q.n>"}) || e.row(id).PendingText != nil {
		t.Fatalf("turns %v, still waiting %v", turns, e.row(id).PendingText)
	}
}
