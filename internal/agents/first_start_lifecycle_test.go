package agents_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// newEnvOnNodes is the agent machinery over the real lifecycle, which places workspaces on one node.
func newEnvOnNodes(t *testing.T, change ...func(*config.Agents)) (*env, *lt.Env) {
	t.Helper()
	l := lt.New(t, "")
	l.WithNodes(t)
	l.PlaceOn(t, lt.NodeNas)
	settings := config.AgentDefaults()
	settings.SweepInterval, settings.ActivitySweepInterval, settings.StandingReconcileInterval = time.Hour, time.Hour, time.Hour
	settings.SettleBeforeTurn = 0
	for _, c := range change {
		c(&settings)
	}
	pool := l.Service.DB.(*db.Pool)
	e := &env{t: t, db: pool, q: store.New(pool), bus: l.Bus, logs: l.Logs, daemon: newDaemon(), tokens: &fakeTokens{}, projects: newProjects()}
	e.svc = agents.New(&agents.Service{Settings: settings, Domain: "example.test", DB: pool, Lifecycle: l.Service,
		Repositories: l.Repos, Projects: e.projects, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus,
		Log: l.Logs.Logger(slog.DiscardHandler)})
	l.Service.Agents = e.svc.Port()
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.svc.Run(ctx)
	t.Cleanup(func() {
		cancel()
		e.svc.Wait()
	})
	e.idle()
	return e, l
}

func (e *env) until(what string, slot int64, is func(w store.Workspace) bool) {
	e.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if is(e.workspace(slot)) {
			return
		}
	}
	e.t.Fatalf("never %s: %+v", what, e.workspace(slot))
}

// Somebody stops a workspace that is STOPPED already, since no node has room for it or its start waits: an agent
// that never ran is stopped with it, and nothing starts it again. An agent that ran, and one with a turn to hear, stay.
func TestAPersonsStopHoldsForAWorkspaceThatIsStoppedAlready(t *testing.T) {
	noRoom := func(l *lt.Env, none bool) {
		l.Nodes.Snapshot(func(c *lt.NodesControl) {
			c.NoSpace = nil
			if none {
				c.NoSpace = map[string]int{lt.NodeNas: 100}
			}
			c.StartNoSpace = none
		})
	}
	stopped := func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.RuntimeError != nil
	}
	provisioning := func(w store.Workspace) bool {
		return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
	}
	for name, c := range map[string]struct {
		waits       bool
		instruction string
		agent       func(a *store.AgentWorktree)
		stays       bool
	}{
		"no node has room":        {},
		"its start waits":         {waits: true},
		"the agent ran":           {agent: func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") }, stays: true},
		"it has a turn to hear":   {instruction: "go", stays: true},
		"it waits, the agent ran": {waits: true, agent: func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") }, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, l := newEnvOnNodes(t)
			noRoom(l, !c.waits)
			d := e.dispatch("w-1", c.instruction)
			id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
			if c.waits {
				e.until("PROVISIONING", slot, provisioning)
				if _, err := l.Service.Recreate(context.Background(), slot, "", "alice"); err != nil {
					t.Fatal(err)
				}
				e.until("waiting", slot, func(w store.Workspace) bool { return w.QueuedAt != nil })
			} else {
				e.until("STOPPED for want of room", slot, stopped)
			}
			e.idle()
			if c.agent != nil {
				e.setAgent(id, c.agent)
			}
			told := len(l.Logs.With("a workspace was stopped"))
			if err := l.Service.Stop(context.Background(), slot, "alice"); err != nil {
				t.Fatal(err)
			}
			e.idle()
			if n := len(l.Logs.With("a workspace was stopped")); n != told {
				t.Fatal("a stop is told that did not happen")
			}
			r := e.row(id)
			if c.stays {
				if r.RunState != apigen.AgentRunStateRunning.String() || len(e.stoppedAgents()) != 0 {
					t.Fatalf("the agent does not stay as it was: %+v", r)
				}
				return
			}
			noRoom(l, false)
			for i := range 3 {
				e.later(time.Duration(i+1) * time.Hour)
				e.pass()
			}
			if w := e.workspace(slot); w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || w.QueuedAt != nil {
				t.Fatalf("started again after alice stopped it: %+v", w)
			}
			if r = e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || !strings.Contains(deref(r.StartRefusal), "stopped by alice") {
				t.Fatalf("not stopped with its workspace: %+v", r)
			}
			if _, err := e.svc.Restart(context.Background(), uuid.MustParse(id), "alice"); err != nil {
				t.Fatal(err)
			}
			e.until("started by the restart", slot, func(w store.Workspace) bool { return provisioning(w) || w.QueuedAt != nil })
		})
	}
}

// The workspace of a desk fails before the desk ever ran, so the desk is queued without it. Its memory is kept all the same (qits-5823).
func TestADeskThatNeverRanKeepsTheMemoryOfItsFailedWorkspace(t *testing.T) {
	ctx := context.Background()
	e, l := newEnvOnNodes(t)
	now := time.Now()
	e.svc.SetClock(func() time.Time { return now })
	l.Service.Settings.ProjectContainerMemoryMb = 3072
	l.Nodes.Snapshot(func(n *lt.NodesControl) {
		n.StartsLong = true
		for i := range n.Resources {
			if n.Resources[i].Target == lt.NodeNas {
				n.Resources[i].Memory.AvailableBytes = 8000 << 20
			}
		}
	})
	id := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	desk, err := e.q.FindProjectSlot(ctx, store.FindProjectSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	// The first failure is answered by a start at once, the second by one after a pause, and the clock stands still.
	for range 2 {
		e.until("PROVISIONING", desk.ID, func(w store.Workspace) bool {
			return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusProvisioning.String()
		})
		l.Nodes.Set(e.workspace(desk.ID).ContainerID.String(), func(c *nodescontrol.Container) {
			c.State, c.Problem = nodescontrol.StateFailed, ptr("the image does not exist")
		})
		l.Service.ReconcileContainers(ctx)
		e.pass()
	}
	if a, w := e.agentRow(id), e.workspace(desk.ID); a.WorkspaceID != nil || a.RunState != apigen.AgentRunStateQueued.String() ||
		w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
		t.Fatalf("the desk is %s in %v, its workspace %s", a.RunState, a.WorkspaceID, w.RuntimeStatus)
	}
	other, err := e.q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Service.Start(ctx, other.ID); !lifecycle.IsNoSpace(err) {
		t.Fatalf("another workspace took the memory of the desk: %v", err)
	}
}
