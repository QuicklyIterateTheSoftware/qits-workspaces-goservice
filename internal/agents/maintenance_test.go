package agents_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A maintenance window of its node stops the workspace: its agent stays as it is, nothing starts or ends the workspace meanwhile, and once
// the container runs again the agent is started again with its session (qits-5833).
func TestAnAgentGoesOnAfterAMaintenance(t *testing.T) {
	ctx := context.Background()
	e, l, id, slot := ranOnNode(t)
	was, starts := e.workspace(slot), len(e.daemon.starts())

	until := time.Now().Add(3 * time.Hour)
	l.Nodes.Maintain(lt.NodeNas, &until, "kernel upgrade", true)
	l.Daemons.Disconnect(slot)
	e.gone(slot)
	for i := range 3 {
		l.Service.ReconcileContainers(ctx)
		e.later(time.Duration(i+1) * 30 * time.Minute)
		e.pass()
	}
	if w, a := e.workspace(slot), e.row(id); !runs(w) || w.RuntimeError == nil || *w.ContainerID != *was.ContainerID || a.RunState != apigen.AgentRunStateRunning.String() ||
		a.WorkspaceID == nil || *a.WorkspaceID != slot || len(e.stoppedAgents()) != 0 {
		t.Fatalf("during it: %+v %+v", w, a)
	}
	l.Nodes.EndMaintenance(lt.NodeNas)
	l.Service.ReconcileContainers(ctx)
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	e.hello(slot, "2026.1229.1")
	e.pass()
	if got := e.workspace(slot); !runs(got) || got.RuntimeError != nil || deref(got.CommissionedTokenID) != deref(was.CommissionedTokenID) {
		t.Fatalf("after it: %+v", got)
	}
	if n := len(e.daemon.starts()); n != starts+1 || !e.svc.IsStarted(uuid.MustParse(id)) || deref(e.row(id).SessionID) != "session-1" {
		t.Fatalf("started %d times more: %+v", n-starts, e.row(id))
	}
}

// ranOnNode is a dispatched agent in session-1 with nothing to hear, whose container runs on a node.
func ranOnNode(t *testing.T) (*env, *lt.Env, string, int64) {
	t.Helper()
	e, l := newEnvOnNodes(t)
	d := e.dispatch("w-1", "go")
	id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
	e.until("PROVISIONING", slot, func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
	l.Service.DaemonConnected(slot, "2026.1229.1")
	l.Service.Provisioned(slot, true, "")
	e.until("RUNNING", slot, runs)
	e.hello(slot, "2026.1229.1")
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(id)) {
		t.Fatalf("not started: %+v", e.row(id))
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })
	return e, l, id, slot
}

func runs(w store.Workspace) bool {
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()
}

// After the window the node does not get the image, and later it does (qits-5925).
func TestAWorkspaceWhoseImageIsNotThereAfterAMaintenanceIsStartedAgainUntilItIs(t *testing.T) {
	for name, stopped := range map[string]bool{"the image comes": false, "somebody stops the workspace": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e, l, id, slot := ranOnNode(t)
			was, starts := e.workspace(slot), len(e.daemon.starts())
			_, then, _ := l.Nodes.Container(was.ContainerID.String())
			begin := time.Now()
			after := func(by time.Duration) {
				e.svc.SetClock(func() time.Time { return begin.Add(by) })
				e.pass()
			}
			noToken := func(when string) {
				t.Helper()
				w := e.workspace(slot)
				if w.CommissionedTokenID != nil || w.CommissionedToken != nil {
					t.Fatalf("%s the row has a token", when)
				}
				l.Tokens.Snapshot(func(f *lt.Tokens) {
					for _, m := range f.Minted {
						if !slices.Contains(f.Deleted, m.ID) {
							t.Errorf("%s token %s is left at qits-idp", when, m.ID)
						}
					}
				})
			}

			until := time.Now().Add(3 * time.Hour)
			l.Nodes.Maintain(lt.NodeNas, &until, "kernel upgrade", true)
			l.Daemons.Disconnect(slot)
			e.gone(slot)
			l.Service.ReconcileContainers(ctx)
			l.Nodes.Snapshot(func(n *lt.NodesControl) { clear(n.OnNode); n.PullFails = "503 Service Unavailable" })
			l.Nodes.EndMaintenance(lt.NodeNas)
			l.Service.ReconcileContainers(ctx)
			if w := e.workspace(slot); !lifecycle.ImageNotPulled(w) {
				t.Fatalf("%s: %s", w.RuntimeStatus, deref(w.RuntimeError))
			}
			noToken("after the window")
			minted := func() (n int) {
				l.Tokens.Snapshot(func(f *lt.Tokens) { n = len(f.Minted) })
				return n
			}
			before := minted()
			for i, minute := range []int{0, 1, 2, 4} {
				after(time.Duration(minute) * time.Minute)
				if w := e.workspace(slot); !lifecycle.ImageNotPulled(w) || minted() != before+i+1 {
					t.Fatalf("minute %d: %d tries, %s: %s", minute, minted()-before, w.RuntimeStatus, deref(w.RuntimeError))
				}
				noToken("after a try")
			}
			if stopped {
				if err := l.Service.Stop(ctx, slot, "alice"); err != nil {
					t.Fatal(err)
				}
				e.idle()
			}
			l.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "" })
			tries := minted()
			after(time.Hour)
			if stopped {
				after(2 * time.Hour)
				if w := e.workspace(slot); minted() != tries || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
					t.Fatalf("started after alice stopped it: %+v", w)
				}
				return
			}
			e.until("PROVISIONING", slot, func(w store.Workspace) bool {
				return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
			})
			l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
			l.Service.DaemonConnected(slot, "2026.1229.1")
			l.Service.Provisioned(slot, true, "")
			e.until("RUNNING", slot, runs)
			e.hello(slot, "2026.1229.1")
			e.pass()
			w := e.workspace(slot)
			_, now, _ := l.Nodes.Container(w.ContainerID.String())
			if *w.ContainerID != *was.ContainerID || deref(w.Node) != deref(was.Node) || !reflect.DeepEqual(now.Volumes, then.Volumes) || !reflect.DeepEqual(now.Directories, then.Directories) || w.RuntimeError != nil {
				t.Fatalf("not with its /workspace: %+v, was %+v", w, was)
			}
			if req := e.startRequest(id); len(e.daemon.starts()) != starts+1 || deref(req.SessionID) != "session-1" || !e.svc.IsStarted(uuid.MustParse(id)) {
				t.Fatalf("started with %+v", req)
			}
		})
	}
}

// Each try ends in another way, with the real lifecycle, until the last cause is gone or alice stops the workspace (qits-5949).
func TestAWorkspaceIsStartedAgainThroughEveryKindOfFailure(t *testing.T) {
	kinds := []struct {
		name, status, why string
		set               func(l *lt.Env, on bool)
	}{
		{"image", failed, "could not be pulled", func(l *lt.Env, on bool) {
			l.Nodes.Snapshot(func(n *lt.NodesControl) {
				n.PullFails = ""
				if on {
					clear(n.OnNode)
					n.PullFails = "503 Service Unavailable"
				}
			})
		}},
		{"token", failed, "WORKSPACE_TOKEN_UNAVAILABLE", func(l *lt.Env, on bool) {
			l.Tokens.Snapshot(func(f *lt.Tokens) {
				f.Fail = nil
				if on {
					f.Fail = errors.New("qits-idp answered 503")
				}
			})
		}},
		{"room", stopped, "no space available", func(l *lt.Env, on bool) {
			l.Nodes.Snapshot(func(n *lt.NodesControl) {
				delete(n.NoSpace, lt.NodeNas)
				if on {
					n.NoSpace[lt.NodeNas] = 100
				}
			})
		}},
		{"nodes-control", stopped, "NODES_CONTROL_UNAVAILABLE", func(l *lt.Env, on bool) {
			l.Nodes.Snapshot(func(n *lt.NodesControl) { n.Away = on })
		}},
	}
	for stopAfter := 1; stopAfter <= len(kinds)+1; stopAfter++ {
		name := "until it comes up"
		if stopAfter <= len(kinds) {
			name = "stopped after " + kinds[stopAfter-1].name
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e, l, id, slot := ranOnNode(t)
			was, starts := e.workspace(slot), len(e.daemon.starts())
			_, then, _ := l.Nodes.Container(was.ContainerID.String())
			if err := l.Service.Stop(ctx, slot, "alice"); err != nil {
				t.Fatal(err)
			}
			l.Daemons.Disconnect(slot)
			e.gone(slot)
			// As after a start that failed: the tries begin.
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.RuntimeStatus, w.RuntimeError = failed, ptr("the container exited before the workspace ran")
			})
			begin := time.Now()
			after := func(minute int) {
				e.svc.SetClock(func() time.Time { return begin.Add(time.Duration(minute) * time.Minute) })
				e.pass()
			}
			for i, minute := range []int{0, 1, 2, 4} {
				k := kinds[i]
				k.set(l, true)
				after(minute)
				e.until(k.name, slot, func(w store.Workspace) bool {
					return w.RuntimeStatus == k.status && strings.Contains(deref(w.RuntimeError), k.why) && w.CommissionedTokenID == nil && w.CommissionedToken == nil
				})
				l.Tokens.Snapshot(func(f *lt.Tokens) {
					for _, m := range f.Minted {
						if !slices.Contains(f.Deleted, m.ID) {
							t.Errorf("%s: token %s is left at qits-idp", k.name, m.ID)
						}
					}
				})
				k.set(l, false)
				if i+1 != stopAfter {
					continue
				}
				if err := l.Service.Stop(ctx, slot, "alice"); err != nil {
					t.Fatal(err)
				}
				e.idle()
				e.restarted()
				for _, m := range []int{60, 120, 180} {
					after(m)
				}
				if w := e.workspace(slot); w.RuntimeStatus != stopped || w.RuntimeError != nil || w.CommissionedTokenID != nil {
					t.Fatalf("started after alice stopped it: %+v %s", w, deref(w.RuntimeError))
				}
				return
			}
			after(8)
			e.until("PROVISIONING", slot, func(w store.Workspace) bool {
				return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
			})
			l.Daemons.Connect(lifecycle.DaemonInfo{RowID: slot, ConnectedAt: time.Now()})
			l.Service.DaemonConnected(slot, "2026.1229.1")
			l.Service.Provisioned(slot, true, "")
			e.until("RUNNING", slot, runs)
			e.hello(slot, "2026.1229.1")
			e.pass()
			w := e.workspace(slot)
			_, now, _ := l.Nodes.Container(w.ContainerID.String())
			if *w.ContainerID != *was.ContainerID || deref(w.Node) != deref(was.Node) || !reflect.DeepEqual(now.Volumes, then.Volumes) ||
				!reflect.DeepEqual(now.Directories, then.Directories) || w.RuntimeError != nil {
				t.Fatalf("not with its /workspace: %+v, was %+v", w, was)
			}
			if req := e.startRequest(id); len(e.daemon.starts()) != starts+1 || deref(req.SessionID) != "session-1" || !e.svc.IsStarted(uuid.MustParse(id)) {
				t.Fatalf("started with %+v", req)
			}
		})
	}
}
