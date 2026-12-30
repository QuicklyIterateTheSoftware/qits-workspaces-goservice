package agents_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// cloning is a workspace on a node, with the real lifecycle, whose daemon stays connected after its checkout failed and
// refuses every start of an agent, as qits-workspace-godaemon does. An agent ran there.
type cloning struct {
	*env
	l    *lt.Env
	id   string
	slot int64
	// elsewhere: the daemon is still there after the drop, as one that is connected to the other process, and goes only when the
	// next container has replaced its own.
	elsewhere bool
}

func (c *cloning) connects(ok bool) {
	c.t.Helper()
	c.until("PROVISIONING", c.slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	drops := c.l.Daemons.DropsOf(c.slot)
	c.daemon.on(func(call) (*daemonhost.Answer, error) {
		return answer(503, `{"message":"Agents are not available yet"}`), nil
	})
	if ok {
		c.daemon.on(nil)
	}
	c.l.Daemons.Connect(lifecycle.DaemonInfo{RowID: c.slot, ConnectedAt: time.Now()})
	c.l.Service.DaemonConnected(c.slot, "2026.1229.1")
	c.hello(c.slot, "2026.1229.1")
	c.l.Service.Provisioned(c.slot, ok, "git clone exited 128")
	if ok {
		c.until("RUNNING", c.slot, runs)
	} else {
		// Not FAILED, which a try that comes at once has overwritten.
		c.until("dropped", c.slot, func(store.Workspace) bool { return c.l.Daemons.DropsOf(c.slot) > drops })
	}
	c.idle()
}

// passes is what the watch and the scheduler do; a daemon goes with its container.
func (c *cloning) passes() {
	c.t.Helper()
	c.l.Service.ReconcileContainers(context.Background())
	w := c.workspace(c.slot)
	if w.ContainerID == nil {
		c.gone(c.slot)
	} else if got, _, ok := c.l.Nodes.Container(w.ContainerID.String()); ok && got.Wanted == "stopped" && c.daemon.Live(c.slot) && !c.elsewhere {
		c.l.Daemons.Disconnect(c.slot)
		c.gone(c.slot)
	}
	c.pass()
}

func (c *cloning) isDownWithoutToken(when string) {
	c.t.Helper()
	if w := c.workspace(c.slot); w.RuntimeStatus != failed || w.CommissionedTokenID != nil || w.CommissionedToken != nil {
		c.t.Fatalf("%s: %s, with a token: %v", when, w.RuntimeStatus, w.CommissionedTokenID != nil)
	}
	c.until("without a token at qits-idp "+when, c.slot, func(store.Workspace) (none bool) {
		c.l.Tokens.Snapshot(func(f *lt.Tokens) {
			none = !slices.ContainsFunc(f.Minted, func(m lifecycle.Token) bool { return !slices.Contains(f.Deleted, m.ID) })
		})
		return none
	})
}

func newCloning(t *testing.T, who string, elsewhere bool) *cloning {
	t.Helper()
	e, l := newEnvOnNodes(t, func(a *config.Agents) {
		if who == "worker" {
			a.Workers, a.GoalQuiet = true, 0
		}
	})
	c := &cloning{env: e, l: l, elsewhere: elsewhere}
	l.Daemons.OnDrop = func(rowID int64) {
		if !c.elsewhere {
			e.daemon.setLive(rowID, false)
			e.svc.Listener().DaemonDisconnected(rowID)
		}
	}
	switch who {
	case "worker":
		l.FillFromMirror(lt.NodeNas)
		e.projects.set(func(f *fakeProjects) {
			f.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}
		})
		c.id = e.newWorker("go").ID
	case "desk":
		c.id = e.projectAgent("desk", "project.work", "desk-delivery", projectID, "").String()
		e.pass()
	default:
		c.id = e.dispatch("w-clones", "go").Agent.AgentID
	}
	if e.row(c.id).WorkspaceID == nil {
		t.Fatalf("not placed: %+v", e.row(c.id))
	}
	c.slot = *e.row(c.id).WorkspaceID
	c.connects(true)
	e.pass()
	if who == "worker" {
		e.turnOver(c.id)
		e.pass()
	}
	if !e.svc.IsStarted(uuid.MustParse(c.id)) {
		t.Fatalf("not started: %+v", e.row(c.id))
	}
	e.setAgent(c.id, func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })
	// Its container ends, and the next start is the first whose checkout fails.
	zero := 0
	l.Nodes.Set(e.workspace(c.slot).ContainerID.String(), func(n *nodescontrol.Container) { n.State, n.ExitCode = nodescontrol.StateExited, &zero })
	l.Daemons.Disconnect(c.slot)
	e.gone(c.slot)
	l.Service.ReconcileContainers(context.Background())
	e.idle()
	return c
}

// The tries come at their pace, no token stays, and the text says so from the first failure on, wherever the daemon is
// connected (qits-5949).
func TestTheTriesAfterAFailedCheckoutDoNotWaitForTheDaemonToGo(t *testing.T) {
	for _, who := range []string{"dispatched", "worker", "desk"} {
		for name, elsewhere := range map[string]bool{"connected here": false, "connected to the other process": true} {
			t.Run(who+", "+name, func(t *testing.T) {
				c := newCloning(t, who, elsewhere)
				begin := time.Now()
				if who == "dispatched" { // a person's, which is no try
					if w := c.workspace(c.slot); w.RuntimeStatus != stopped {
						t.Fatalf("%s before anybody started it", w.RuntimeStatus)
					}
					if _, err := c.l.Service.Start(context.Background(), c.slot); err != nil {
						t.Fatal(err)
					}
				}
				var at []int
				for minute := range 35 {
					c.svc.SetClock(func() time.Time { return begin.Add(time.Duration(minute) * time.Minute) })
					if minute == 0 && who == "dispatched" {
						c.connects(false)
					}
					for range 3 { // a try without a pause would come again and again
						c.passes()
						if c.workspace(c.slot).RuntimeStatus == failed {
							break
						}
						at = append(at, minute)
						c.connects(false)
					}
					if c.workspace(c.slot).RuntimeStatus != failed {
						continue
					}
					c.isDownWithoutToken("after a try")
					if said := deref(c.row(c.id).StartRefusal); !strings.Contains(said, "did not start") || !strings.Contains(said, triedAgain) {
						t.Fatalf("minute %d: it says %q", minute, said)
					}
				}
				if want := tries[:7]; !slices.Equal(at, want) {
					t.Fatalf("tried in the minutes %v, want %v", at, want)
				}
				// The cause is gone.
				c.svc.SetClock(func() time.Time { return begin.Add(3 * time.Hour) })
				starts := len(c.daemon.starts())
				c.passes()
				c.connects(true)
				c.pass()
				if req := c.startRequest(c.id); len(c.daemon.starts()) != starts+1 || deref(req.SessionID) != "session-1" || c.row(c.id).StartRefusal != nil {
					t.Fatalf("started with %+v: %+v", req, c.row(c.id))
				}
				for range 3 { // a healthy daemon stays
					c.passes()
				}
				if w := c.workspace(c.slot); !runs(w) || w.CommissionedTokenID == nil || !c.daemon.Live(c.slot) {
					t.Fatalf("ended: %+v", w)
				}
			})
		}
	}
}

// A daemon that said nothing in time may still be cloning: its workspace is not started over it, however often a pass looks.
func TestAWorkspaceIsNotStartedOverADaemonThatStillClones(t *testing.T) {
	e, _, slot := ranWorker(t)
	e.down(slot, failed, "workspace-daemon self-provision failed: no result within 900000ms")
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = ptr("token-1") })
	e.daemon.on(func(call) (*daemonhost.Answer, error) {
		return answer(503, `{"message":"Agents are not available yet"}`), nil
	})
	e.hello(slot, "2026.1229.1")
	if at := e.startedIn(slot, 5, func(int) {}); at != nil {
		t.Fatalf("started in the minutes %v", at)
	}
	e.setWorkspace(slot, func(w *store.Workspace) { w.CommissionedTokenID = nil }) // endDeadStarts
	if at := e.startedIn(slot, 5, func(int) {}); !slices.Equal(at, tries[:4]) {
		t.Fatalf("started in the minutes %v once its token is taken off", at)
	}
}

// A person's stop and a removal hold, also when the daemon is still connected, and in a new process.
func TestAStopAfterAFailedCheckoutHoldsWithItsDaemonConnected(t *testing.T) {
	for name, act := range map[string]func(c *cloning) error{
		"stop":   func(c *cloning) error { return c.l.Service.Stop(context.Background(), c.slot, "alice") },
		"remove": func(c *cloning) error { return c.l.Service.Discard(context.Background(), c.slot, "removed") },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCloning(t, "dispatched", true)
			if _, err := c.l.Service.Start(context.Background(), c.slot); err != nil {
				t.Fatal(err)
			}
			c.connects(false)
			c.passes() // the first try
			c.connects(false)
			puts := func() (n int) {
				for _, p := range c.l.Nodes.WorkspacePuts() {
					if p.Request.Reference == "ws-"+itoa(c.slot) {
						n++
					}
				}
				return n
			}
			if err := act(c); err != nil {
				t.Fatal(err)
			}
			c.idle()
			before := puts()
			if before == 0 {
				t.Fatal("no request of the workspace is counted")
			}
			c.restarted()
			for i := range 3 {
				c.later(time.Duration(i+1) * time.Hour)
				c.passes()
			}
			if w := c.workspace(c.slot); puts() != before || w.RuntimeStatus != stopped || w.CommissionedTokenID != nil {
				t.Fatalf("%d starts, %s", puts()-before, w.RuntimeStatus)
			}
		})
	}
}
