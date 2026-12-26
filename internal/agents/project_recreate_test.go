package agents_test

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The recreate that an agent of a project's workspace asked for (qits-5215). lifecycle.Recreate records
// it; here it stands on the row.

// askedOn is deskOn whose agents just came to rest and whose recreate is asked for.
func askedOn(t *testing.T, version string) (e *env, slot int64, ids []uuid.UUID) {
	t.Helper()
	e, slot, ids = deskOn(t, version, 0)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.LeaseID, w.RecreateRequestedAt, w.RecreateRequestedBy = ptr(uuid.New()), ptr(time.Now()), ptr("desk")
	})
	return e, slot, ids
}

func (e *env) stopsAre(want ...int64) {
	e.t.Helper()
	e.life.read(func(f *fakeLife) {
		if !slices.Equal(f.stops, want) {
			e.t.Fatalf("stopped %v, want %v", f.stops, want)
		}
	})
}

func (e *env) asked(slot int64) bool { return e.workspace(slot).RecreateRequestedAt != nil }

func TestARequestedRecreateWaitsWhileAnAgentIsBusy(t *testing.T) {
	background := func(e *env, slot int64, id uuid.UUID) {
		name, state := id.String(), apigen.AgentActivityStateIdle.String()
		e.sent(slot, daemonproto.AgentActivity{AgentID: &name, CommandID: e.agentRow(id).CommandID, State: &state,
			BackgroundWork: ptr(true), At: time.Now().UnixMilli()})
	}
	turn := func(e *env, slot int64, id uuid.UUID) { e.state(slot, id, apigen.AgentActivityStateBusy.String()) }
	dialog := func(e *env, slot int64, id uuid.UUID) {
		e.notice(slot, id, apigen.AgentActivityStateWaiting.String(), ptr("Notification"), ptr(true))
	}
	for name, c := range map[string]struct {
		agent int
		does  func(e *env, slot int64, id uuid.UUID)
	}{
		"the desk's turn":        {0, turn},
		"the desk's background":  {0, background},
		"the other's turn":       {1, turn},
		"the other's background": {1, background},
		"the other's dialog":     {1, dialog},
	} {
		t.Run(name, func(t *testing.T) {
			// Its daemon is outdated too: that is no reason to stop it sooner.
			e, slot, ids := askedOn(t, olderDaemon)
			c.does(e, slot, ids[c.agent])
			e.pass()
			e.pass()
			e.stopsAre()
			if !e.asked(slot) {
				t.Fatal("the request is gone")
			}
			e.state(slot, ids[c.agent], apigen.AgentActivityStateIdle.String())
			e.pass()
			e.stopsAre(slot)
		})
	}
}

// The daemon is the image's, no agent was quiet for long, and a text waits for the desk: it happens at
// once, both go on with their sessions on the same version, the text is said, and it happens once.
func TestARequestedRecreateBringsTheAgentsBackOnTheSameVersion(t *testing.T) {
	for name, version := range map[string]string{"the image's version": currentImage, "no version": ""} {
		t.Run(name, func(t *testing.T) {
			e, slot, ids := askedOn(t, version)
			sessions := []*string{e.agentRow(ids[0]).SessionID, e.agentRow(ids[1]).SessionID}
			e.setAgent(ids[0].String(), func(a *store.AgentWorktree) { a.PendingText = ptr("the build is green") })
			starts := len(e.daemon.starts())
			e.pass()
			e.stopsAre(slot)
			if e.asked(slot) {
				t.Fatal("the request outlived the container")
			}
			// The old daemon is back for a moment, also while the next lease waits.
			e.gone(slot)
			e.hello(slot, version)
			e.pass()
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusQueued.String(), ptr(uuid.New())
			})
			e.pass()
			if n := len(e.daemon.starts()); n != starts || len(e.daemon.turns()) != 0 {
				t.Fatalf("%d starts and the turns %q on the old container", n-starts, e.daemon.turns())
			}
			e.gone(slot)
			e.hello(slot, version)
			e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
			e.pass()
			again := e.daemon.starts()[starts:]
			if len(again) != len(ids) {
				t.Fatalf("%d agents started on the new daemon, want %d", len(again), len(ids))
			}
			for i, id := range ids {
				req, a := e.startRequest(id.String()), e.agentRow(id)
				if sessions[i] == nil || deref(req.SessionID) != *sessions[i] || a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil {
					t.Fatalf("started with the session %q, had %q: %+v", deref(req.SessionID), deref(sessions[i]), a)
				}
				e.state(slot, id, apigen.AgentActivityStateIdle.String())
			}
			e.pass()
			e.pass()
			said := strings.Join(e.daemon.turns(), "\n")
			for _, c := range again {
				if text, ok := c.body["instruction"].(string); ok {
					said += "\n" + text
				}
			}
			if n := strings.Count(said, "the build is green"); n != 1 {
				t.Fatalf("said %d times: %q", n, said)
			}
			e.stopsAre(slot)
		})
	}
}

// A daemon that is not there says nothing of its agents, so its container is not stopped.
func TestARequestedRecreateWaitsForTheDaemon(t *testing.T) {
	e, slot, ids := askedOn(t, currentImage)
	e.gone(slot)
	e.pass()
	e.stopsAre()
	e.hello(slot, currentImage)
	e.pass()
	e.stopsAre() // it is back, and has not said yet what its agents do
	for _, id := range ids {
		e.state(slot, id, apigen.AgentActivityStateIdle.String())
	}
	e.pass()
	e.stopsAre(slot)
}

func TestARequestedRecreateWhoseStopFailsIsTriedAgain(t *testing.T) {
	e, slot, ids := askedOn(t, currentImage)
	fail := func(err error) { e.life.mu.Lock(); e.life.stopErr = err; e.life.mu.Unlock() }
	fail(&lifecycle.Refusal{Status: http.StatusConflict, Message: "qits-system did not answer"})
	e.pass()
	e.stopsAre(slot)
	if a := e.agentRow(ids[0]); !e.asked(slot) || a.StartedAt == nil {
		t.Fatalf("asked %v, the desk %+v", e.asked(slot), a)
	}
	fail(nil)
	e.pass()
	e.stopsAre(slot, slot)
	if e.asked(slot) {
		t.Fatal("the request outlived the container")
	}
}

// A deploy of this service: the next process finds the request on the row, waits until the agents are
// known to rest, and says once why it waits.
func TestARequestedRecreateSurvivesANewProcess(t *testing.T) {
	e, slot, ids := askedOn(t, currentImage)
	e.state(slot, ids[0], apigen.AgentActivityStateBusy.String())
	e.pass()
	e.stopsAre()
	e.cancel()
	e.svc.Wait()
	log := &lockedLog{}
	old := e.svc
	e.svc = agents.New(&agents.Service{Settings: old.Settings, Domain: old.Domain, DB: old.DB, Lifecycle: e.life, Repositories: old.Repositories,
		Projects: e.projects, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus, ImageVersion: currentImage, Log: slog.New(slog.NewTextHandler(log, nil))})
	e.svc.Run(t.Context())
	t.Cleanup(e.svc.Wait)
	e.svc.AwaitStandingPass()
	e.hello(slot, currentImage)
	e.pass()
	e.state(slot, ids[1], apigen.AgentActivityStateIdle.String())
	e.state(slot, ids[0], apigen.AgentActivityStateBusy.String())
	e.pass()
	log.take()
	e.pass()
	e.pass()
	if said := log.take(); strings.Contains(said, "a requested recreate") {
		t.Fatalf("said again why it waits: %s", said)
	}
	e.stopsAre()
	e.state(slot, ids[0], apigen.AgentActivityStateIdle.String())
	e.pass()
	e.stopsAre(slot)
	if e.asked(slot) {
		t.Fatal("the request outlived the container")
	}
}

func TestARequestedRecreateSaysOnceWhyItWaits(t *testing.T) {
	log := &lockedLog{}
	e := newEnvWith(t, func(s *agents.Service) { s.ImageVersion, s.Log = currentImage, slog.New(slog.NewTextHandler(log, nil)) })
	desk := e.projectAgent("desk", "project.work", "desk-delivery", projectID, "")
	e.pass()
	slot := *e.agentRow(desk).WorkspaceID
	e.up(slot)
	e.hello(slot, currentImage)
	e.pass()
	e.state(slot, desk, apigen.AgentActivityStateBusy.String())
	e.setWorkspace(slot, func(w *store.Workspace) { w.RecreateRequestedAt, w.RecreateRequestedBy = ptr(time.Now()), ptr("desk") })
	e.pass()
	e.pass()
	if said := log.take(); strings.Count(said, "a requested recreate of a project workspace's container waits") != 1 ||
		!strings.Contains(said, "The agent desk is BUSY.") {
		t.Fatalf("said %s", said)
	}
}

// A frame that writes the workspace's row leaves the request on it.
func TestAKilledAgentLeavesTheRequestedRecreate(t *testing.T) {
	e, slot, ids := askedOn(t, currentImage)
	e.notice(slot, ids[1], apigen.AgentActivityStateEnded.String(), ptr(daemonproto.EventOomKilled), nil)
	if w := e.workspace(slot); w.RuntimeError == nil || w.RecreateRequestedAt == nil || deref(w.RecreateRequestedBy) != "desk" {
		t.Fatalf("%+v", w)
	}
}

// Recording a kill writes the whole row back, so it keeps the container columns, the generation
// whose out-of-memory was told already among them (qits-5341).
func TestAKilledAgentKeepsTheContainerColumns(t *testing.T) {
	e, slot, ids := askedOn(t, currentImage)
	container := uuid.New()
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.Home, w.ContainerID, w.Node = ptr("nodes"), &container, ptr("nas")
		w.ContainerGeneration, w.ContainerOomGeneration = ptr(int64(3)), ptr(int64(3))
	})
	e.notice(slot, ids[1], apigen.AgentActivityStateEnded.String(), ptr(daemonproto.EventOomKilled), nil)
	w := e.workspace(slot)
	if w.RuntimeError == nil || w.ContainerOomGeneration == nil || *w.ContainerOomGeneration != 3 || w.ContainerID == nil ||
		*w.ContainerID != container || deref(w.Node) != "nas" || w.ContainerGeneration == nil || *w.ContainerGeneration != 3 {
		t.Fatalf("%+v", w)
	}
}
