package agents_test

import (
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// deskOn is a running desk and ui-builder on a daemon of version, each idle for that long.
func deskOn(t *testing.T, version string, idle time.Duration) (e *env, slot int64, ids []uuid.UUID) {
	t.Helper()
	e = newEnvWith(t, func(s *agents.Service) { s.ImageVersion = currentImage })
	ids = []uuid.UUID{e.projectAgent("desk", "project.work", "desk-delivery", projectID, ""),
		e.projectAgent("ui-builder", "project.ui-builder", "named-agent", projectID, "")}
	e.pass()
	slot = *e.agentRow(ids[0]).WorkspaceID
	e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(slot, version)
	e.pass()
	for _, id := range ids {
		e.state(slot, id, apigen.AgentActivityStateIdle.String())
		e.setAgent(id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-idle)) })
	}
	return e, slot, ids
}

func (e *env) state(slot int64, id uuid.UUID, state string) { e.notice(slot, id, state, nil, nil) }

// notice is a state as a hook of the harness reports it: awaiting is true for a dialog, nil for the
// notice that the prompt has been open for a minute.
func (e *env) notice(slot int64, id uuid.UUID, state string, hook *string, awaiting *bool) {
	e.t.Helper()
	name := id.String()
	e.sent(slot, daemonproto.AgentActivity{AgentID: &name, CommandID: e.agentRow(id).CommandID, State: &state,
		HookEvent: hook, AwaitingInput: awaiting, At: time.Now().UnixMilli()})
}

func TestAQuietProjectWorkspaceMovesToTheNewImage(t *testing.T) {
	e, slot, ids := deskOn(t, olderDaemon, time.Hour)
	starts := len(e.daemon.starts())
	e.pass()
	if !slices.Equal(e.life.stops, []int64{slot}) {
		t.Fatalf("stopped %v, want the project's workspace %d", e.life.stops, slot)
	}
	// The old daemon, still there while its lease ends, starts nothing.
	e.pass()
	if n := len(e.daemon.starts()); n != starts {
		t.Fatalf("%d starts on the old container", n-starts)
	}
	e.gone(slot)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusStopped.String(), nil
	})
	e.pass()
	if !slices.Contains(e.life.starts, slot) {
		t.Fatalf("started %v: the workspace does not come back", e.life.starts)
	}
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusRunning.String(), ptr(uuid.New())
	})
	e.hello(slot, currentImage)
	e.pass()
	if n := len(e.daemon.starts()); n != starts+len(ids) {
		t.Fatalf("%d agents started on the new daemon, want %d", n-starts, len(ids))
	}
	for _, id := range ids {
		if a := e.agentRow(id); a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil || *a.WorkspaceID != slot {
			t.Fatalf("%+v", a)
		}
	}
	e.pass()
	if len(e.life.stops) != 1 {
		t.Fatalf("stopped again: %v", e.life.stops)
	}
}

func TestAProjectWorkspaceInUseIsLeftAlone(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		idle    time.Duration
		change  func(e *env, slot int64, id uuid.UUID)
	}{
		"current":        {currentImage, time.Hour, nil},
		"idle too short": {olderDaemon, time.Minute, nil},
		"busy":           {olderDaemon, time.Hour, func(e *env, slot int64, id uuid.UUID) { e.state(slot, id, apigen.AgentActivityStateBusy.String()) }},
		"asks a person": {olderDaemon, time.Hour, func(e *env, slot int64, id uuid.UUID) {
			e.notice(slot, id, apigen.AgentActivityStateWaiting.String(), ptr("Notification"), ptr(true))
			e.setAgent(id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-time.Hour)) })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e, slot, ids := deskOn(t, c.version, c.idle)
			if c.change != nil {
				c.change(e, slot, ids[1])
			}
			e.pass()
			if len(e.life.stops) != 0 {
				t.Fatalf("stopped %v", e.life.stops)
			}
		})
	}
}

// An agent at rest says IDLE for a minute only, and WAITING from then on.
func TestAnAgentAtRestIsQuietHoweverItIsCalled(t *testing.T) {
	e, slot, ids := deskOn(t, olderDaemon, time.Hour)
	for _, id := range ids {
		e.notice(slot, id, apigen.AgentActivityStateWaiting.String(), ptr("Notification"), nil)
		e.setAgent(id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-time.Hour)) })
	}
	e.pass()
	if !slices.Equal(e.life.stops, []int64{slot}) {
		t.Fatalf("stopped %v, want %d", e.life.stops, slot)
	}
}

// An agent that was resumed and has had no turn since is quiet by its last frame.
func TestAResumedAgentWithoutATurnIsQuiet(t *testing.T) {
	for _, c := range []struct {
		last time.Duration
		want int
	}{{time.Hour, 1}, {time.Minute, 0}} {
		e, _, ids := deskOn(t, olderDaemon, time.Hour)
		e.setAgent(ids[1].String(), func(a *store.AgentWorktree) { a.WaitingSince, a.LastActivityAt = nil, ptr(time.Now().Add(-c.last)) })
		e.pass()
		if len(e.life.stops) != c.want {
			t.Fatalf("last heard %s ago: stopped %v", c.last, e.life.stops)
		}
	}
}

// A daemon that never says its image's version is not replaced for ever.
func TestAProjectWorkspaceIsRenewedOncePerImage(t *testing.T) {
	e, slot, ids := deskOn(t, olderDaemon, time.Hour)
	e.pass()
	e.gone(slot)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusRunning.String(), ptr(uuid.New())
	})
	e.hello(slot, "2026.1222.10000")
	e.pass()
	for _, id := range ids {
		e.state(slot, id, apigen.AgentActivityStateIdle.String())
		e.setAgent(id.String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-time.Hour)) })
	}
	e.pass()
	if a := e.agentRow(ids[0]); len(e.life.stops) != 1 || a.StartedAt == nil {
		t.Fatalf("stopped %v, the desk started at %v", e.life.stops, a.StartedAt)
	}
}

func TestAStoppedProjectWorkspaceIsStartedAgainWithoutAMessage(t *testing.T) {
	e, slot, _ := deskOn(t, currentImage, time.Hour)
	e.gone(slot)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusStopped.String(), nil
	})
	e.pass()
	if !slices.Contains(e.life.starts, slot) {
		t.Fatalf("started %v: the desk stays down until somebody writes", e.life.starts)
	}
}

// A workspace on nodes-control renews in place with keepOnPullFailure (qits-5983): Lifecycle.Stop is
// not called, agents stay untouched while pulling or on pullFailed, and once the new generation's
// daemon connects every agent resumes on the new daemon.
func TestAProjectWorkspaceOnANodeComesBackAtOnce(t *testing.T) {
	for name, c := range map[string]struct {
		before string
		asked  bool
	}{
		"renewed to a new image":        {before: olderDaemon},
		"recreated on the same version": {before: currentImage, asked: true},
	} {
		t.Run(name, func(t *testing.T) {
			e, slot, ids := deskOn(t, c.before, time.Hour)
			container := uuid.New()
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.LeaseID, w.Home, w.ContainerID, w.Node, w.ContainerGeneration = nil, ptr("nodes"), &container, ptr("nas"), ptr(int64(1))
				if c.asked {
					w.RecreateRequestedAt, w.RecreateRequestedBy = ptr(time.Now()), ptr("desk")
				}
			})
			starts := len(e.daemon.starts())
			e.pass()
			if len(e.life.stops) != 0 {
				t.Fatalf("stopped %v, want in-place renewal without Stop", e.life.stops)
			}
			if !slices.Equal(e.life.renews, []int64{slot}) {
				t.Fatalf("renews %v, want [%d]", e.life.renews, slot)
			}
			// While pulling (or on pullFailed), agents remain untouched with StartedAt intact.
			for _, id := range ids {
				if a := e.agentRow(id); a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil {
					t.Fatalf("agent touched during in-place pull: %+v", a)
				}
			}
			// New generation takes over: old daemon disconnects, new daemon connects, agents resume.
			e.gone(slot)
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.ContainerGeneration = ptr(int64(2))
				w.RecreateRequestedAt, w.RecreateRequestedBy = nil, nil
			})
			e.hello(slot, currentImage)
			e.pass()
			if n := len(e.daemon.starts()); n != starts+len(ids) {
				t.Fatalf("%d agents started on the new daemon, want %d", n-starts, len(ids))
			}
			for _, id := range ids {
				if a := e.agentRow(id); a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil || *a.WorkspaceID != slot {
					t.Fatalf("%+v", a)
				}
			}
		})
	}
}

// Busy agents prevent in-place renewal on nodes-control; once quiet, RenewOnNodes is called without
// stopping the workspace or clearing agents' StartedAt (qits-5983).
func TestAProjectWorkspaceOnNodesRenewsOnlyWhenQuiet(t *testing.T) {
	for name, asked := range map[string]bool{"renewed": false, "a requested recreate": true} {
		t.Run(name, func(t *testing.T) {
			e, slot, ids := deskOn(t, olderDaemon, time.Hour)
			container := uuid.New()
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.LeaseID, w.Home, w.ContainerID, w.Node, w.ContainerGeneration = nil, ptr("nodes"), &container, ptr("nas"), ptr(int64(1))
				if asked {
					w.RecreateRequestedAt, w.RecreateRequestedBy = ptr(time.Now()), ptr("desk")
				}
			})
			e.state(slot, ids[0], apigen.AgentActivityStateBusy.String())
			e.pass()
			if len(e.life.renews) != 0 || len(e.life.stops) != 0 {
				t.Fatalf("renewed %v / stopped %v while busy", e.life.renews, e.life.stops)
			}
			e.state(slot, ids[0], apigen.AgentActivityStateIdle.String())
			e.setAgent(ids[0].String(), func(a *store.AgentWorktree) { a.WaitingSince = ptr(time.Now().Add(-time.Hour)) })
			e.pass()
			if !slices.Equal(e.life.renews, []int64{slot}) || len(e.life.stops) != 0 {
				t.Fatalf("renews %v, stops %v, want renews=[%d] stops=[]", e.life.renews, e.life.stops, slot)
			}
			if a := e.agentRow(ids[0]); a.StartedAt == nil {
				t.Fatalf("StartedAt cleared before pull succeeded: %+v", a)
			}
		})
	}
}
