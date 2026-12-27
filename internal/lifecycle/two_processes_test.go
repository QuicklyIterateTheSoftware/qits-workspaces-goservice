package lifecycle_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Two processes of this service on one database, as during a start-first deploy (qits-5490).

const didNotComeUp = "did not come up"

var homes = map[string][]string{"lease": nil, "node": {lt.NodeLab}}

// otherProcess is a second service on e's database, with daemon connections of its own.
func otherProcess(t *testing.T, e *lt.Env) *lifecycle.Service {
	t.Helper()
	was, daemons := e.Service, &lt.Daemons{}
	other := lifecycle.New(&lifecycle.Service{Settings: was.Settings, DB: was.DB, Leases: was.Leases, Tokens: was.Tokens,
		Repositories: was.Repositories, Registry: daemons, AgentDaemons: daemons, Agents: was.Agents, Bus: was.Bus, Log: was.Log,
		Containers: was.Containers})
	back, cancel := context.WithCancel(ctx)
	other.SetBackground(back)
	t.Cleanup(func() { cancel(); other.Wait() })
	return other
}

// waitsFor starts a slot until its start waits for the daemon, and answers the start's process too.
func waitsFor(t *testing.T, e *lt.Env) (store.Workspace, *lifecycle.Process) {
	t.Helper()
	w := begun(t, e)
	eventually(t, "the start waits for the daemon", func() bool {
		_, waits, _ := lifecycle.Kept(e.Service)
		return waits == 1 && status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String()
	})
	p, ok := e.Service.Processes.Find(e.Service.Processes.ActiveFor(w.ID))
	if !ok {
		t.Fatal("the start has no process")
	}
	return w, p
}

func kicks(e *lt.Env) (n int) {
	e.Agents.Read(func(a *lt.Agents) { n = a.Kicks })
	return n
}

// cameUpOnce: the row is RUNNING, said once, and the start that waited ended well.
func cameUpOnce(t *testing.T, e *lt.Env, id int64, p *lifecycle.Process, log *logged) {
	t.Helper()
	nothingWaits(t, e)
	isStatus(t, e, id, apigen.WorkspaceRuntimeStatusRunning)
	if names := e.Names(); count(names, "WorkspaceStarted") != 1 || slices.Contains(names, "WorkspaceFailed") {
		t.Errorf("events: %v", names)
	}
	if out := log.String(); strings.Contains(out, didNotComeUp) {
		t.Errorf("logged: %s", out)
	}
	if done, ok := p.Done(); !done || !ok {
		t.Errorf("the start's process: done %v, ok %v", done, ok)
	}
}

// The daemon says its result to the other process first, and again once it is connected to the one that waits.
func TestAResultSaidToTheOtherProcessFirst(t *testing.T) {
	for name, nodes := range homes {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, nodes...)
			e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
			log := logging(e)
			w, p := waitsFor(t, e)
			other := otherProcess(t, e)
			other.DaemonConnected(w.ID)
			other.Provisioned(w.ID, true, "")
			eventually(t, "the other process keeps nothing", func() bool {
				slots, waits, _ := lifecycle.Kept(other)
				return slots == 0 && waits == 0
			})
			isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			cameUpOnce(t, e, w.ID, p, log)
		})
	}
}

// The other process's reconcile writes the row RUNNING while its start still waits here.
func TestAStartWhoseRowTheOtherProcessWroteRunning(t *testing.T) {
	ends := map[string]func(*lt.Env, int64){
		"the result is repeated": func(e *lt.Env, id int64) {
			connect(e, e.Service, id)
			e.Service.Provisioned(id, true, "")
		},
		"no daemon connects": func(*lt.Env, int64) {},
		"no result comes":    func(e *lt.Env, id int64) { connect(e, e.Service, id) },
	}
	for home, nodes := range homes {
		for name, end := range ends {
			t.Run(home+", "+name, func(t *testing.T) {
				e := lateEnv(t, nodes...)
				e.Service.Settings.ProvisionConnectTimeout = time.Second
				e.Service.Settings.ProvisionTimeout = 300 * time.Millisecond
				log := logging(e)
				w, p := waitsFor(t, e)
				other := otherProcess(t, e)
				if nodes == nil {
					other.ReconcileLeases(ctx)
				} else {
					other.ReconcileContainers(ctx)
				}
				isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
				if done, _ := p.Done(); done {
					t.Fatal("the start did not wait any more")
				}
				before := kicks(e)
				end(e, w.ID)
				cameUpOnce(t, e, w.ID, p, log)
				if kicks(e) == before {
					t.Error("the agents were not asked for a pass")
				}
			})
		}
	}
}

// A checkout that failed is no success, though the other process wrote the row RUNNING (qits-5492).
func TestAFailedCheckoutOfARowTheOtherProcessWroteRunning(t *testing.T) {
	e := lateEnv(t, lt.NodeLab)
	e.Service.Settings.ProvisionConnectTimeout = 10 * time.Second
	log := logging(e)
	w, p := waitsFor(t, e)
	otherProcess(t, e).ReconcileContainers(ctx)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, false, "clone failed")
	nothingWaits(t, e)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if done, ok := p.Done(); !done || ok {
		t.Errorf("the start's process: done %v, ok %v", done, ok)
	}
	if out := log.String(); strings.Contains(out, didNotComeUp) || !strings.Contains(out, "clone failed") {
		t.Errorf("logged: %s", out)
	}
}

func TestAStartThatFailsIsLogged(t *testing.T) {
	for name, end := range map[string]func(*lt.Env, int64){
		"no daemon connects": func(*lt.Env, int64) {},
		"no result comes":    func(e *lt.Env, id int64) { connect(e, e.Service, id) },
		"provision failed": func(e *lt.Env, id int64) {
			connect(e, e.Service, id)
			e.Service.Provisioned(id, false, "clone failed")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := lateEnv(t, lt.NodeLab)
			e.Service.Settings.ProvisionTimeout = 300 * time.Millisecond
			log := logging(e)
			w, p := waitsFor(t, e)
			end(e, w.ID)
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusFailed)
			nothingWaits(t, e)
			if n := strings.Count(log.String(), didNotComeUp); n != 1 {
				t.Errorf("logged %d times: %s", n, log)
			}
			if names := e.Names(); count(names, "WorkspaceFailed") != 1 || slices.Contains(names, "WorkspaceStarted") {
				t.Errorf("events: %v", names)
			}
			if done, ok := p.Done(); !done || ok {
				t.Errorf("the start's process: done %v, ok %v", done, ok)
			}
		})
	}
}

func TestARepeatedResultOfARunningWorkspaceChangesNothing(t *testing.T) {
	e := lateEnv(t)
	w, _ := started(t, e)
	nothingWaits(t, e)
	before, events := row(t, e, w.ID), e.Names()
	for range 3 {
		connect(e, e.Service, w.ID)
		e.Service.Provisioned(w.ID, true, "")
	}
	nothingWaits(t, e)
	if got := row(t, e, w.ID); got.RuntimeStatus != before.RuntimeStatus || got.RuntimeError != nil || !slices.Equal(e.Names(), events) {
		t.Fatalf("row: %s %s, events %v", got.RuntimeStatus, str(got.RuntimeError), e.Names())
	}
}
