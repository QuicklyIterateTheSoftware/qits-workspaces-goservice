package agents_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent whose workspace failed to start is started again in the same one, which keeps its volume and
// the partial clone in it (qits-3002, qits-5440). Every row here is read from the database.

// orphanSlotGrace is how long an empty workspace stays from its creation on, and a little more.
const orphanSlotGrace = 3 * time.Minute

const cloneFailed = "workspace-daemon self-provision failed: git clone exited 128"

func (e *env) fails(slot int64, why string) {
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), &why
	})
}

// ofRepository writes which repository the slot is of.
func (e *env) ofRepository(slot int64, id, project, name *string) {
	e.t.Helper()
	if _, err := e.db.Exec(context.Background(), `update workspace set repository_id = $2, repository_project = $3, repository_name = $4,
		repository_named_at = case when $4::text is not null then now() end where id = $1`, slot, id, project, name); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) created() (n int) {
	e.life.read(func(f *fakeLife) { n = len(f.created) })
	return n
}

func (e *env) discarded(slot int64) (yes bool) {
	e.life.read(func(f *fakeLife) { yes = slices.Contains(f.discards, slot) })
	return yes
}

// later moves the service's clock on.
func (e *env) later(by time.Duration) {
	at := time.Now().Add(by)
	e.svc.SetClock(func() time.Time { return at })
}

// requeued dispatches an agent whose workspace failed with why, and passes until it is QUEUED again.
func (e *env) requeued(workID, why string) (string, int64) {
	e.t.Helper()
	d := e.dispatch(workID, "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, why)
	e.pass()
	if r := e.row(d.Agent.AgentID); r.RunState != apigen.AgentRunStateQueued.String() || r.WorkspaceID != nil || r.ProvisionFailures != 1 {
		e.t.Fatalf("not queued again: %+v", r)
	}
	return d.Agent.AgentID, slot
}

func TestAnAgentsFailedWorkspaceIsStartedAgainInPlace(t *testing.T) {
	for name, byName := range map[string]bool{"a repository with its UUID": false, "by its project and name in one row": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.dispatch("w-in-place", "go")
			id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
			if byName {
				e.ofRepository(slot, nil, ptr("qits"), ptr("invoices"))
			}
			e.fails(slot, cloneFailed)
			before, starts := e.created(), e.lifeStarts(slot)
			e.pass()
			if q := e.payloads(agents.EventRequeued); len(q) != 1 || !strings.Contains(q[0]["detail"].(string), "start it again in place") {
				t.Fatalf("AgentRequeued %v", q)
			}
			e.pass()
			if e.lifeStarts(slot) != starts+1 || e.discarded(slot) || e.created() != before {
				t.Fatalf("%d starts, discarded %v, %d new workspaces", e.lifeStarts(slot)-starts, e.discarded(slot), e.created()-before)
			}
			e.up(slot)
			e.pass()
			if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot || !e.svc.IsStarted(uuid.MustParse(id)) || r.ProvisionFailures != 0 {
				t.Fatalf("not started in its own workspace: %+v", r)
			}
		})
	}
}

func TestAnAgentIsNotStartedInAWorkspaceOfAnotherRepository(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-elsewhere", "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, cloneFailed)
	e.ofRepository(slot, ptr("other"), nil, nil)
	starts := e.lifeStarts(slot)
	e.pass()
	e.pass()
	if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || *r.WorkspaceID == slot || e.lifeStarts(slot) != starts {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-starts, r)
	}
}

func TestAnAgentIsNotPutBesideAnotherWithItsWrapperBranch(t *testing.T) {
	for name, held := range map[string]bool{"held": true, "free": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			first, slot := e.placed("w-holder", "go")
			if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
				t.Fatal(err)
			}
			branch := "ticket/w-other"
			if held {
				branch = "ticket/w-holder"
			}
			d, err := e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: repoID, WrapperBranch: branch, WorkID: "w-other"})
			if err != nil {
				t.Fatal(err)
			}
			e.idle()
			if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || (*r.WorkspaceID != slot) != held {
				t.Fatalf("placed in %v, the holder's is %d", r.WorkspaceID, slot)
			}
		})
	}
}

// Its volume is on one node, which may be full or away: the agent does not wait for it.
func TestAnAgentWhoseWorkspaceIsRefusedOnItsNodeGoesElsewhere(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		change       func(w *store.Workspace)
		stays, waits bool
	}{
		"refused on its node": {change: func(w *store.Workspace) { w.Node = ptr("lab") }},
		"on no node yet":      {change: func(w *store.Workspace) {}, stays: true},
		"waits and is not tried yet": {change: func(w *store.Workspace) {
			w.Node, w.QueuedAt, w.RuntimeError = ptr("lab"), &now, ptr("waiting to start: qits-workspaces was stopped during the start")
		}, stays: true, waits: true},
		"waits and is refused": {change: func(w *store.Workspace) { w.Node, w.QueuedAt = ptr("lab"), &now }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.requeued("w-refused", cloneFailed)
			e.pass()
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.RuntimeStatus, w.RuntimeError = apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available")
				c.change(w)
			})
			e.pass()
			if r := e.row(id); (r.WorkspaceID == nil) != c.waits || !c.waits && (*r.WorkspaceID == slot) != c.stays {
				t.Fatalf("placed in %v, its own is %d", r.WorkspaceID, slot)
			}
			e.later(orphanSlotGrace)
			e.pass()
			if e.discarded(slot) == c.stays {
				t.Fatalf("its own workspace is discarded: %v", e.discarded(slot))
			}
			if c.waits {
				e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
				e.pass()
				if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID != slot {
					t.Fatalf("not placed once it started: %v", r.WorkspaceID)
				}
			}
		})
	}
}

// placedAgain goes on until the agent is placed again after a failure, and answers where.
func (e *env) placedAgain(id string, failed int64, at time.Duration) int64 {
	e.t.Helper()
	e.later(at)
	e.pass()
	if e.row(id).WorkspaceID == nil {
		e.runtime(failed, apigen.WorkspaceRuntimeStatusProvisioning.String()) // it is started in place
		e.pass()
	}
	r := e.row(id)
	if r.WorkspaceID == nil {
		e.t.Fatalf("not placed: %+v", r)
	}
	return *r.WorkspaceID
}

// One more start in place, then another workspace, and three failures of one cause stop the agent.
func TestWhichWorkspacesAnAgentTries(t *testing.T) {
	for name, c := range map[string]struct {
		causes []string
		want   []int // the workspaces in their order, from 0 on
		stops  bool
	}{
		"one cause":            {causes: []string{cloneFailed, cloneFailed, cloneFailed}, want: []int{0, 0, 1}, stops: true},
		"the cause differs":    {causes: []string{cloneFailed, "no result", "the image is gone", "no slot", "the disk is full"}, want: []int{0, 0, 1, 1, 2, 2}},
		"it changes and stays": {causes: []string{"no result", cloneFailed, cloneFailed, cloneFailed}, want: []int{0, 0, 1, 1}, stops: true},
		"a damaged clone":      {causes: []string{"fatal: loose object abc is corrupt", cloneFailed}, want: []int{0, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.dispatch("w-tries", "go")
			id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
			tried, numbers := []int{0}, map[int64]int{slot: 0}
			for i, why := range c.causes {
				e.fails(slot, why)
				e.pass()
				if c.stops && i == len(c.causes)-1 {
					break
				}
				slot = e.placedAgain(id, slot, time.Duration(i+1)*time.Hour)
				if _, ok := numbers[slot]; !ok {
					numbers[slot] = len(numbers)
				}
				tried = append(tried, numbers[slot])
			}
			if !slices.Equal(tried, c.want) {
				t.Fatalf("tried %v, want %v", tried, c.want)
			}
			r := e.row(id)
			if stopped := r.RunState == apigen.AgentRunStateStopped.String(); stopped != c.stops || len(e.projects.blocked()) > 0 != c.stops {
				t.Fatalf("%s, blocked %v", r.RunState, e.projects.blocked())
			}
			if !c.stops {
				return
			}
			if _, named, _ := strings.Cut(*r.StartRefusal, "slots tried: "); strings.Count(strings.Split(named, ".")[0], "workspace ") != 3 {
				t.Fatalf("it names other workspaces than those of the cause: %s", *r.StartRefusal)
			}
		})
	}
}

// Its start fails before the agent is placed there again: that is a failure as well.
func TestAWorkspaceThatStaysFailedIsGivenUpAfterOneStart(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-stays-failed", cloneFailed)
	before := e.lifeStarts(slot)
	e.pass()
	e.later(50 * time.Second)
	e.pass()
	if r := e.row(id); e.lifeStarts(slot)-before != 1 || e.discarded(slot) || r.ProvisionFailures != 1 {
		t.Fatalf("%d starts, discarded %v: %+v", e.lifeStarts(slot)-before, e.discarded(slot), r)
	}
	e.later(2 * time.Minute)
	e.pass()
	if r := e.row(id); r.ProvisionFailures != 2 || r.WorkspaceID != nil {
		t.Fatalf("not counted, or without a pause: %+v", r)
	}
	e.later(4 * time.Minute)
	e.pass()
	r := e.row(id)
	if r.WorkspaceID == nil || *r.WorkspaceID == slot || !e.discarded(slot) || e.lifeStarts(slot)-before != 1 {
		t.Fatalf("not given up: %+v", r)
	}
	e.fails(*r.WorkspaceID, cloneFailed)
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("the third failure does not stop it: %+v", r)
	}
}

// The provision fails before a pass sees it, and the daemon that connected ends the pause of its starts.
func TestAWorkspaceWhoseDaemonConnectsAndFailsAtOnceIsGivenUpAfterOneStart(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-fails-at-once", cloneFailed)
	before := e.lifeStarts(slot)
	for i := range 6 {
		e.later(time.Duration(i) * time.Hour)
		e.pass()
		e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
		e.svc.Listener().DaemonDisconnected(slot)
		e.idle()
	}
	if r := e.row(id); e.lifeStarts(slot)-before != 1 || r.WorkspaceID == nil || *r.WorkspaceID == slot {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-before, r)
	}
}

// restarted is the service in a new process: what it held in memory is lost.
func (e *env) restarted() {
	e.t.Helper()
	e.cancel()
	e.svc.Wait()
	old := e.svc
	e.svc = agents.New(&agents.Service{Settings: old.Settings, Domain: old.Domain, DB: old.DB, Lifecycle: old.Lifecycle,
		Repositories: old.Repositories, Projects: old.Projects, Daemon: old.Daemon, Tokens: old.Tokens, Bus: old.Bus, Log: old.Log})
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.svc.Run(ctx)
	svc := e.svc
	e.t.Cleanup(func() { cancel(); svc.Wait() })
	e.idle()
}

// The failures are on the row; a start in place that was not counted yet is made once more.
func TestARestartOfTheServiceKeepsTheCountOfFailures(t *testing.T) {
	e := newEnv(t)
	id, slot := e.requeued("w-new-process", cloneFailed)
	before := e.lifeStarts(slot)
	e.pass()
	e.restarted()
	e.pass()
	if n := e.lifeStarts(slot) - before; n != 2 {
		t.Fatalf("%d starts", n)
	}
	e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
	e.pass()
	e.fails(slot, "no result")
	e.pass()
	e.restarted()
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID == slot || e.lifeStarts(slot)-before != 2 {
		t.Fatalf("back in the workspace that was given up: %+v", r)
	}
}

// joined has a stopped agent in the workspace of a second one, whose node then refuses it.
func (e *env) joined(second string) (first, id string, slot int64) {
	e.t.Helper()
	first, slot = e.placed("w-first", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(first), "alice"); err != nil {
		e.t.Fatal(err)
	}
	e.daemon.setLive(slot, false)
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.LeaseID, w.TargetID = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
	})
	d := e.dispatch(second, "go")
	if *d.Agent.WorkspaceRowID != slot {
		e.t.Fatal("not joined")
	}
	return first, d.Agent.AgentID, slot
}

func TestAnAgentIsNotPutBackBesideAStoppedOneWhereItWasRefused(t *testing.T) {
	e := newEnv(t)
	_, id, slot := e.joined("w-second")
	e.fails(slot, cloneFailed)
	e.pass()
	e.pass()
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.Node, w.RuntimeStatus, w.RuntimeError = ptr("lab"), apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available")
	})
	e.later(time.Hour)
	e.pass()
	r := e.row(id)
	if r.WorkspaceID == nil || *r.WorkspaceID == slot {
		t.Fatalf("back where it was refused: %+v", r)
	}
	// Nor after a failure of the same cause in the other one, which is damaged.
	other := *r.WorkspaceID
	e.setAgent(id, func(a *store.AgentWorktree) { a.ProvisionFailureCause = ptr("a loose object is corrupt") })
	e.fails(other, "a loose object is corrupt")
	e.pass()
	e.later(3 * time.Hour)
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID == slot || *r.WorkspaceID == other {
		t.Fatalf("placed in %v after %d and %d", r.WorkspaceID, slot, other)
	}
}

func TestAFailedWorkspaceTheAgentCannotUseIsNotStarted(t *testing.T) {
	e := newEnv(t)
	first, id, slot := e.joined("w-neighbour")
	if _, err := e.svc.Restart(context.Background(), uuid.MustParse(first), "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.fails(slot, cloneFailed)
	// The first agent ran there, so its own tries of the workspace go on (qits-5949).
	startsOf := func(agent string) (n int) {
		for _, said := range []string{"starting it", "again in place"} {
			for _, r := range e.logs.With(said) {
				if fmt.Sprint(r["agent"]) == agent && fmt.Sprint(r["workspace"]) == strconv.FormatInt(slot, 10) {
					n++
				}
			}
		}
		return n
	}
	before, firsts := startsOf(id), startsOf(first)
	e.pass()
	e.pass()
	if r := e.row(id); r.WorkspaceID == nil || *r.WorkspaceID == slot || startsOf(id) != before {
		t.Fatalf("%d starts: %+v", startsOf(id)-before, r)
	}
	if n := startsOf(first) - firsts; n != 1 {
		t.Fatalf("%d starts for the first agent", n)
	}
	if said := *e.row(id).StartRefusal; !strings.Contains(said, "another agent works there") {
		t.Fatalf("it says %q", said)
	}
}

func TestWhyAWorkspaceIsGivenUpIsSaid(t *testing.T) {
	for name, c := range map[string]struct {
		change func(e *env, slot int64)
		why    string
		events int
	}{
		"its node refuses it": {func(e *env, slot int64) {
			e.setWorkspace(slot, func(w *store.Workspace) {
				w.Node, w.RuntimeStatus, w.RuntimeError = ptr("lab"), apigen.WorkspaceRuntimeStatusStopped.String(), ptr("no space available")
			})
		}, "it does not start on its node lab (no space available)", 2},
		"it fails again": {func(e *env, slot int64) {
			e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
			e.pass()
			e.setWorkspace(slot, func(w *store.Workspace) { w.Node = ptr("lab") })
			e.fails(slot, "no result")
			e.pass()
		}, "it failed 2 times in a row", 2},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			e := newEnvWith(t, func(s *agents.Service) { s.Log = slog.New(slog.NewTextHandler(&log, nil)) })
			id, slot := e.requeued("w-said", cloneFailed)
			e.pass()
			c.change(e, slot)
			// While no other workspace can be had, it is said once.
			e.life.read(func(f *fakeLife) { f.createErr = errors.New("no") })
			for i := range 3 {
				e.later(time.Duration(i+1) * time.Hour)
				e.pass()
			}
			q := e.payloads(agents.EventRequeued)
			last := q[len(q)-1]
			for _, said := range []string{last["detail"].(string), *e.row(id).StartRefusal} {
				if !strings.Contains(said, c.why) || !strings.Contains(said, "queued for another workspace") || strings.Contains(said, "keeping its partial clone") {
					t.Fatalf("said %q", said)
				}
			}
			if len(q) != c.events || last["reason"] != agents.RequeuedWorkspaceFailed || last["workspaceId"] != strconv.FormatInt(slot, 10) {
				t.Fatalf("AgentRequeued %v", q)
			}
			e.cancel()
			e.svc.Wait()
			var lines []string
			for _, l := range strings.Split(log.String(), "\n") {
				if strings.Contains(l, "gives its failed workspace up") {
					lines = append(lines, l)
				}
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "level=INFO") || !strings.Contains(lines[0], c.why) {
				t.Fatalf("logged %q", lines)
			}
			for _, field := range []string{"agent=" + id, "work=w-said", "workspace=" + strconv.FormatInt(slot, 10), "node=lab"} {
				if !strings.Contains(lines[0], field) {
					t.Errorf("%s is not in %q", field, lines[0])
				}
			}
		})
	}
}

// A container that is gone before its daemon connected is started again after the pause of any failed
// start; one whose daemon was there, and one that a person stopped, at once as ever. The agent has a turn to hear.
// Had it never run, a stop after the daemon was there would be a failed start of it (qits-5463).
func TestThePauseOfAWorkspaceThatNeverCameUpStays(t *testing.T) {
	for name, c := range map[string]struct {
		by        string
		connected bool
		want      int
	}{"by itself": {want: 0}, "stopped by a person": {by: "alice", want: 5}, "its daemon was there": {connected: true, want: 5}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.dispatch("w-ends", "go")
			slot := *d.Agent.WorkspaceRowID
			if c.connected {
				e.setAgent(d.Agent.AgentID, func(a *store.AgentWorktree) { a.SessionID = ptr("session-1") })
			}
			before := e.lifeStarts(slot) // the dispatch asked for one
			for range 5 {                // the clock stands still
				e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
				if c.connected {
					e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot})
					e.svc.Listener().DaemonDisconnected(slot)
				}
				e.runtime(slot, apigen.WorkspaceRuntimeStatusStopped.String())
				e.svc.Port().ContainerStopped(context.Background(), slot, repoID, c.by, "gone")
				e.pass()
			}
			if n := e.lifeStarts(slot) - before; n != c.want {
				t.Fatalf("%d starts at one instant, want %d", n, c.want)
			}
			e.later(5 * time.Minute)
			e.pass()
			if n := e.lifeStarts(slot) - before; n != c.want+1 {
				t.Fatalf("%d starts after the pause", n)
			}
		})
	}
}

// startingLife is a lifecycle whose starts are under way while starting says so.
type startingLife struct {
	*fakeLife
	starting *atomic.Bool
}

func (l startingLife) StartsNow(store.Workspace) bool { return l.starting.Load() }

func TestAWorkspaceIsNotGivenUpWhileItsStartIsUnderWay(t *testing.T) {
	var starting atomic.Bool
	e := newEnvWith(t, func(s *agents.Service) { s.Lifecycle = startingLife{s.Lifecycle.(*fakeLife), &starting} })
	id, slot := e.requeued("w-long-start", cloneFailed)
	e.pass()
	starting.Store(true)
	before := e.lifeStarts(slot)
	e.later(time.Hour)
	e.pass()
	if e.discarded(slot) || e.lifeStarts(slot) != before || e.row(id).WorkspaceID != nil {
		t.Fatalf("given up or started again: %+v", e.row(id))
	}
	starting.Store(false)
	e.pass()
	e.later(3 * time.Hour)
	e.pass()
	if !e.discarded(slot) {
		t.Fatal("not given up")
	}
}

func TestACorruptCloneIsNotStartedAgain(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-corrupt", "go")
	slot := *d.Agent.WorkspaceRowID
	e.fails(slot, "workspace-daemon self-provision failed: the existing checkout at /workspace/base is not a usable checkout")
	starts := e.lifeStarts(slot)
	e.pass()
	e.pass()
	if r := e.row(d.Agent.AgentID); r.WorkspaceID == nil || *r.WorkspaceID == slot || e.lifeStarts(slot) != starts {
		t.Fatalf("%d starts: %+v", e.lifeStarts(slot)-starts, r)
	}
	e.later(orphanSlotGrace)
	e.pass()
	if !e.discarded(slot) {
		t.Fatal("not discarded")
	}
}

const imageNotPulled = "WORKSPACE_PREPARE_FAILED: the shared volumes on node lab could not be made ready (the image r/workspace:1 could not be pulled: 503)"

// ranAndFailed is a dispatched agent that ran and has nothing to hear, whose workspace then failed with why.
func (e *env) ranAndFailed(workID, why string) (string, int64) {
	e.t.Helper()
	id, slot := e.placed(workID, "go")
	e.present(slot, id, *e.row(id).CommandID, "IDLE", "Stop")
	if a := e.row(id); a.PendingText != nil || a.RunState != apigen.AgentRunStateRunning.String() {
		e.t.Fatalf("it has something to hear: %+v", a)
	}
	e.gone(slot)
	e.fails(slot, why)
	return id, slot
}

const (
	noToken    = "WORKSPACE_TOKEN_UNAVAILABLE: qits-idp answered 503"
	noRoom     = "no space available: 6144 MiB were asked for, and the most that a fitting node has free is 512 MiB"
	nodesAway  = "NODES_CONTROL_UNAVAILABLE: nodes-control answered 503"
	stopped    = "STOPPED"
	failed     = "FAILED"
	triedAgain = "started again by itself"
)

// down writes that the slot is down with status, for why.
func (e *env) down(slot int64, status, why string) {
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus, w.RuntimeError, w.LeaseID, w.QueuedAt = status, nil, nil, nil
		if why != "" {
			w.RuntimeError = &why
		}
	})
}

// ranWorker is as ranAndFailed for a worker.
func ranWorker(t *testing.T) (*env, string, int64) {
	t.Helper()
	e := newWorkers(t)
	w, slot := e.atWork()
	e.present(slot, w.ID, *e.row(w.ID).CommandID, "IDLE", "Stop")
	e.gone(slot)
	return e, w.ID, slot
}

// startedIn are the minutes from now on, before end, in which the slot is started; before runs ahead of each pass.
func (e *env) startedIn(slot int64, end int, before func(minute int)) (at []int) {
	e.t.Helper()
	begin, seen := time.Now(), e.lifeStarts(slot)
	for minute := range end {
		e.svc.SetClock(func() time.Time { return begin.Add(time.Duration(minute) * time.Minute) })
		before(minute)
		e.pass()
		if n := e.lifeStarts(slot); n != seen {
			at, seen = append(at, minute), n
		}
	}
	return at
}

// tries are the minutes of the tries, which have no last one.
var tries = []int{0, 1, 2, 4, 8, 16, 32, 62, 92}

// A dispatched agent with nothing to hear gets the tries of a worker (qits-5925, qits-5949).
func TestAWorkspaceDownByAFailureIsStartedAgainForAnAgentWithNothingToHear(t *testing.T) {
	for name, c := range map[string]struct {
		status, why string
		text        string // of the agent
		not, worker bool
	}{
		"the image was not pulled":            {status: failed, why: imageNotPulled, text: "The image of workspace"},
		"no token":                            {status: failed, why: noToken, text: "did not start"},
		"a preparation that took too long":    {status: failed, why: "WORKSPACE_PREPARATION_FAILED: the preparation did not end within 9m0s", text: "did not start"},
		"a setting has to change":             {status: failed, why: "WORKSPACE_REQUEST_TOO_LARGE: no", text: "did not start"},
		"no room":                             {status: stopped, why: noRoom, text: "did not start"},
		"nodes-control away":                  {status: stopped, why: nodesAway, text: "did not start"},
		"it ended while it ran, or a stop":    {status: stopped, not: true},
		"an agent was killed there before":    {status: stopped, why: "AGENT_OOM_KILLED: the agent was killed", not: true},
		"no token, a worker":                  {status: failed, why: noToken, text: "did not start", worker: true},
		"no room, a worker":                   {status: stopped, why: noRoom, text: "did not start", worker: true},
		"a worker's workspace that was ended": {status: stopped, worker: true},
	} {
		t.Run(name, func(t *testing.T) {
			var e *env
			var id string
			var slot int64
			if c.worker {
				e, id, slot = ranWorker(t)
			} else {
				e = newEnv(t)
				id, slot = e.ranAndFailed("w-down", c.why)
			}
			e.down(slot, c.status, c.why)
			want := tries
			if c.not {
				want = nil
			}
			if at := e.startedIn(slot, 95, func(int) {}); !slices.Equal(at, want) {
				t.Fatalf("started in the minutes %v, want %v", at, want)
			}
			r := e.row(id)
			if said := deref(r.StartRefusal); r.RunState != apigen.AgentRunStateRunning.String() || *r.WorkspaceID != slot ||
				!strings.Contains(said, c.text) || strings.Contains(said, triedAgain) != (c.text != "") {
				t.Fatalf("%+v says %q", r, said)
			}
			if c.not || c.worker {
				return
			}
			e.up(slot)
			e.connected(slot, 0)
			e.pass()
			if req := e.startRequest(id); deref(req.SessionID) != "session-1" || !e.svc.IsStarted(uuid.MustParse(id)) || e.row(id).StartRefusal != nil {
				t.Fatalf("started with %+v: %+v", req, e.row(id))
			}
		})
	}
}

// The reason changes with each try, and the agent's text with it.
func TestThePausesGoOnWhileTheReasonChanges(t *testing.T) {
	e := newEnv(t)
	id, slot := e.ranAndFailed("w-changes", imageNotPulled)
	reasons := []struct{ status, why string }{{failed, imageNotPulled}, {failed, noToken}, {stopped, noRoom}, {stopped, nodesAway}}
	at := e.startedIn(slot, 95, func(minute int) {
		r := reasons[minute%len(reasons)]
		e.down(slot, r.status, r.why)
		if minute == 0 {
			return
		}
		was := reasons[(minute-1)%len(reasons)] // as the pass before said it
		if said := deref(e.row(id).StartRefusal); strings.Contains(said, "The image") != (was.why == imageNotPulled) || !strings.Contains(said, triedAgain) {
			t.Fatalf("minute %d, %s: %q", minute, was.why, said)
		}
	})
	if !slices.Equal(at, tries) {
		t.Fatalf("started in the minutes %v, want %v", at, tries)
	}
}

// Nor does a daemon that connects before the start fails end the pause, whatever the next try ends with.
func TestADaemonThatConnectsBeforeTheStartFailsKeepsThePause(t *testing.T) {
	for name, worker := range map[string]bool{"dispatched": false, "worker": true} {
		t.Run(name, func(t *testing.T) {
			var e *env
			var id string
			var slot int64
			if worker {
				e, id, slot = ranWorker(t)
			} else {
				e = newEnv(t)
				id, slot = e.ranAndFailed("w-connects", cloneFailed)
			}
			end := func(status, why string) {
				e.gone(slot)
				e.down(slot, status, why)
				if status == stopped {
					e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "", why)
				}
				e.idle()
			}
			e.down(slot, failed, cloneFailed)
			started := e.lifeStarts(slot)
			at := e.startedIn(slot, 95, func(minute int) {
				if e.lifeStarts(slot) == started {
					return
				}
				started = e.lifeStarts(slot)
				e.runtime(slot, apigen.WorkspaceRuntimeStatusProvisioning.String())
				switch minute % 3 {
				case 0:
					e.connected(slot, 0)
					end(failed, cloneFailed)
				case 1:
					end(stopped, noRoom) // without a daemon: the one of the try before says nothing of it
				case 2:
					e.connected(slot, 0)
					end(stopped, noRoom)
				}
			})
			if !slices.Equal(at, tries) {
				t.Fatalf("%s started in the minutes %v, want %v", id, at, tries)
			}
		})
	}
}

// The daemon of a try that failed says nothing of the next one, which ends without a reason before its daemon connects.
func TestTheDaemonOfAnEarlierTryDoesNotEndThePause(t *testing.T) {
	e, _, slot := ranWorker(t)
	e.down(slot, failed, cloneFailed)
	begin := time.Now()
	e.svc.SetClock(func() time.Time { return begin })
	e.pass()
	e.connected(slot, 0)
	e.gone(slot)
	e.down(slot, failed, cloneFailed)
	e.svc.SetClock(func() time.Time { return begin.Add(time.Minute) })
	before := e.lifeStarts(slot)
	e.pass()
	if n := e.lifeStarts(slot) - before; n != 1 {
		t.Fatalf("%d starts after the pause", n)
	}
	e.down(slot, stopped, "")
	e.svc.Port().ContainerStopped(context.Background(), slot, repoID, "", "the lease ended")
	e.pass()
	if n := e.lifeStarts(slot) - before; n != 1 {
		t.Fatalf("%d starts, the last without a pause", n)
	}
}

func TestWhatEndsTheTriesOfAFailedWorkspace(t *testing.T) {
	agent := func(change func(a *store.AgentWorktree)) func(e *env, id string, slot int64) {
		return func(e *env, id string, _ int64) { e.setAgent(id, change) }
	}
	stopIt := func(e *env, _ string, slot int64) {
		if err := e.life.Stop(context.Background(), slot, "alice"); err != nil {
			e.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		then func(e *env, id string, slot int64)
		says string
	}{
		"the agent is stopped":     {then: func(e *env, id string, _ int64) { _, _ = e.svc.Stop(context.Background(), uuid.MustParse(id), "alice") }},
		"the workspace is stopped": {then: stopIt, says: "is stopped"},
		"the workspace is removed": {then: func(e *env, _ string, slot int64) { _ = e.life.Discard(context.Background(), slot, "removed") }},
		"the agent is removed":     {then: agent(func(a *store.AgentWorktree) { a.State = apigen.AgentStateRemoved.String() })},
		"its item is closed":       {then: agent(func(a *store.AgentWorktree) { a.EntityStatus = ptr("VERIFIED") })},
		"another holds its item": {then: func(e *env, _ string, _ int64) {
			e.projects.set(func(f *fakeProjects) {
				f.items = map[string]agents.WorkItem{"w-ends": {ID: "w-ends", Assignee: ptr("bob"), AssigneeType: ptr("USER"), AssigneeID: ptr("bob-1")}}
			})
		}},
	} {
		for _, down := range []struct{ status, why string }{{failed, noToken}, {stopped, noRoom}} {
			for _, anew := range []bool{false, true} {
				t.Run(name+", "+down.status+", a new process: "+strconv.FormatBool(anew), func(t *testing.T) {
					e := newEnv(t)
					id, slot := e.ranAndFailed("w-ends", down.why)
					e.down(slot, down.status, down.why)
					e.leaseWaits() // so that no agent is placed anew
					before := e.lifeStarts(slot)
					e.pass()
					if e.lifeStarts(slot) != before+1 {
						t.Fatal("not tried before")
					}
					c.then(e, id, slot)
					e.idle()
					before = e.lifeStarts(slot)
					if anew {
						e.restarted()
					}
					for i := range 3 {
						e.later(time.Duration(i+1) * time.Hour)
						e.pass()
					}
					if n := e.lifeStarts(slot) - before; n != 0 {
						t.Fatalf("%d starts", n)
					}
					if said := deref(e.row(id).StartRefusal); c.says != "" && (!strings.Contains(said, c.says) || strings.Contains(said, triedAgain)) {
						t.Fatalf("it says %q", said)
					}
				})
			}
		}
	}
}

// heldLife is a lifecycle whose starts of one workspace take until a test lets them go.
type heldLife struct {
	*fakeLife
	slow      *atomic.Int64
	began, on chan struct{}
}

func (l heldLife) Start(ctx context.Context, id int64) (string, error) {
	if id == l.slow.Load() {
		l.began <- struct{}{}
		<-l.on
	}
	return l.fakeLife.Start(ctx, id)
}

// The starts are made one after another, so a stop can come between the ask and the start.
func TestAStopWhileTheTryWaitsForItsTurnHolds(t *testing.T) {
	for name, stops := range map[string]bool{"stopped": true, "not stopped": false} {
		t.Run(name, func(t *testing.T) {
			var slow atomic.Int64
			began, on := make(chan struct{}), make(chan struct{})
			e := newEnvWith(t, func(s *agents.Service) { s.Lifecycle = heldLife{s.Lifecycle.(*fakeLife), &slow, began, on} })
			id, slot := e.ranAndFailed("w-waits", noToken)
			e.down(slot, stopped, "") // not tried yet
			_, first := e.ranAndFailed("w-slow", noToken)
			slow.Store(first)
			e.svc.Reconcile(context.Background())
			<-began
			e.fails(slot, noToken)
			before := e.lifeStarts(slot)
			e.svc.Reconcile(context.Background())
			if said := deref(e.row(id).StartRefusal); !strings.Contains(said, triedAgain) {
				t.Fatalf("not asked for: %q", said)
			}
			if stops {
				if err := e.life.Stop(context.Background(), slot, "alice"); err != nil {
					t.Fatal(err)
				}
			}
			close(on)
			e.idle()
			if n := e.lifeStarts(slot) - before; n != 0 == stops {
				t.Fatalf("%d starts", n)
			}
		})
	}
}
