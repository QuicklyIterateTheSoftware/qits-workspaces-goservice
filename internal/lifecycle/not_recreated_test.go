package lifecycle_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed/feedtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A recreate that ends without a new container says why on its row (qits-5924, imagefirst.go).

var notRecreatedText = regexp.MustCompile(`^not recreated \(asked for \d{4}-\d\d-\d\d \d\d:\d\d UTC\): (.*); the old container runs on\. Recreate it again$`)

const oldNote = "not recreated (asked for 2026-01-01 00:00 UTC): something; the old container runs on. Recreate it again"

// breaksLater is nodes-control, of which one call fails once it is told to.
type breaksLater struct {
	lifecycle.Containers
	list, giveUp atomic.Bool
	container    string
}

func (b *breaksLater) ListNodes(ctx context.Context) ([]nodescontrol.Node, error) {
	if b.list.Load() {
		return nil, errors.New("connection refused")
	}
	return b.Containers.ListNodes(ctx)
}

func (b *breaksLater) GiveUpContainer(ctx context.Context, id string) (bool, error) {
	if b.giveUp.Load() && id == b.container {
		return false, errors.New("connection refused")
	}
	return b.Containers.GiveUpContainer(ctx, id)
}

// saysNow has the row say why, as a start or a daemon would.
func saysNow(t *testing.T, e *lt.Env, id int64, why string) {
	t.Helper()
	if _, err := e.Service.DB.Exec(ctx, "update workspace set runtime_error = $1 where id = $2", why, id); err != nil {
		t.Fatal(err)
	}
}

// jobEnds has the job that the image is pulled with end: well, or with the problem why.
func jobEnds(t *testing.T, e *lt.Env, why string) {
	t.Helper()
	eventually(t, "the pull runs", func() bool { return len(e.Nodes.PullPuts()) == 1 })
	code := 0
	e.Nodes.Set(e.Nodes.PullPuts()[0].ID, func(c *nodescontrol.Container) {
		if c.State, c.ExitCode = nodescontrol.StateExited, &code; why != "" {
			c.State, c.ExitCode, c.Problem = nodescontrol.StateFailed, nil, &why
		}
	})
	e.Nodes.Snapshot(func(n *lt.NodesControl) { // until then the fake shows it as pulling
		for image, at := range n.OnNode {
			if at.After(time.Now()) {
				n.OnNode[image] = time.Now()
			}
		}
	})
}

func TestARecreateThatEndsAfterItsAnswerSaysWhy(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(t *testing.T, e *lt.Env, w store.Workspace, b *breaksLater, end func())
		why    string
	}{
		"the pull fails": {func(t *testing.T, e *lt.Env, _ store.Workspace, _ *breaksLater, _ func()) {
			jobEnds(t, e, "manifest unknown")
		},
			"its image could not be pulled (node nas: manifest unknown)"},
		"an agent begins to work": {func(t *testing.T, e *lt.Env, w store.Workspace, _ *breaksLater, _ func()) {
			agent := agentOn(t, e, w.ID, true)
			e.Daemons.Answer(map[string]lifecycle.CleanupAnswer{agent.String(): {Found: true, Check: lifecycle.CleanupCheck{Dirty: []string{"invoices"}}}})
			jobEnds(t, e, "")
		}, "its agents' worktrees hold work"},
		"a maintenance begins": {func(t *testing.T, e *lt.Env, _ store.Workspace, _ *breaksLater, _ func()) {
			until, _ := inHours(2)
			e.Nodes.Maintain(lt.NodeNas, until, upgrade, false)
			jobEnds(t, e, "")
		}, "node nas is in maintenance until "},
		"nodes-control does not answer": {func(t *testing.T, e *lt.Env, _ store.Workspace, b *breaksLater, _ func()) {
			b.list.Store(true)
			jobEnds(t, e, "")
		}, "nodes-control could not be asked (connection refused)"},
		"the old container is not given up": {func(t *testing.T, e *lt.Env, _ store.Workspace, b *breaksLater, _ func()) {
			b.giveUp.Store(true)
			jobEnds(t, e, "")
		}, "connection refused"},
		"the service ends": {func(t *testing.T, e *lt.Env, _ store.Workspace, _ *breaksLater, end func()) {
			eventually(t, "the pull runs", func() bool { return len(e.Nodes.PullPuts()) == 1 })
			end()
			e.Service.Wait()
		}, "qits-workspaces was stopped meanwhile"},
	} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			e.Service.Settings.ImageVersion = newImage
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = time.Hour })
			lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
			back, end := context.WithCancel(ctx)
			defer end()
			e.Service.SetBackground(back)
			b := &breaksLater{Containers: e.Service.Containers, container: w.ContainerID.String()}
			e.Service.Containers = b
			recreate(t, e, w.ID)
			if got := runsOn(t, e, w); got.RuntimeError != nil {
				t.Fatalf("during the pull the row says %q", *got.RuntimeError)
			}
			c.breaks(t, e, w, b, end)
			eventually(t, "the row says why", func() bool { return row(t, e, w.ID).RuntimeError != nil })
			got := str(runsOn(t, e, w).RuntimeError)
			if m := notRecreatedText.FindStringSubmatch(got); m == nil || !strings.Contains(m[1], c.why) || strings.Contains(m[1], "recreate") {
				t.Fatalf("the row says %q", got)
			}
		})
	}
}

// What a stop wrote during the pull stays.
func TestAStopDuringThePullLeavesNoNote(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	w := startedOnNodes(t, e)
	e.Service.Settings.ImageVersion = newImage
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullTakes = time.Hour })
	lifecycle.SetAnswerWithin(e.Service, 10*time.Millisecond)
	p, _ := e.Service.Processes.Find(recreate(t, e, w.ID))
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	jobEnds(t, e, "manifest unknown")
	eventually(t, "the process ends", func() bool { done, _ := p.Done(); return done })
	e.Service.Wait()
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
		t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
	}
}

// The caller that still waits gets the refusal, and finds the reason on the row; other texts there stay.
func TestWhatTheNoteReplaces(t *testing.T) {
	for before, stays := range map[string]bool{
		"":      false,
		oldNote: false,
		"AGENT_OOM_KILLED: the coding agent (command 1) was killed": false,
		"AGENT_KILLED: the coding agent (command 1) was killed":     false,
		"not renewed yet: its new image is not on the node":         true,
		"node away: nodes-control has heard nothing of node nas":    true,
		"stopped by the maintenance of node nas":                    true,
		"something else":                                            true,
	} {
		t.Run(before, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			w := startedOnNodes(t, e)
			e.Service.Settings.ImageVersion = newImage
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
			if before != "" {
				saysNow(t, e, w.ID, before)
			}
			_, err := e.Service.Recreate(ctx, w.ID, "", "alice")
			refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED")
			got := str(runsOn(t, e, w).RuntimeError)
			if stays && got != before || !stays && (got == before || !notRecreatedText.MatchString(got)) {
				t.Fatalf("the row says %q", got)
			}
		})
	}
}

func TestWhenTheNoteOfARecreateGoes(t *testing.T) {
	noted := func(t *testing.T) (*lt.Env, store.Workspace) {
		e, d := deskBefore(t, 0)
		e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
		_, err := e.Service.Recreate(ctx, d.ID, "", "alice")
		refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED")
		if got := str(runsOn(t, e, d).RuntimeError); !notRecreatedText.MatchString(got) {
			t.Fatalf("the row says %q", got)
		}
		return e, d
	}
	mended := func(n *lt.NodesControl) { n.PullFails = "" }
	t.Run("a recreate that works", func(t *testing.T) {
		e, d := noted(t)
		e.Nodes.Snapshot(mended)
		recreate(t, e, d.ID)
		hasEnded(e, d.ContainerID.String())
		e.Daemons.Disconnect(d.ID)
		e.Service.StartWaiting(ctx)
		runs(t, e, d.ID)
		if got := row(t, e, d.ID); got.RuntimeError != nil {
			t.Fatalf("the row still says %q", *got.RuntimeError)
		}
	})
	t.Run("a renewal", func(t *testing.T) {
		e, d := noted(t)
		pass := clock(e)
		pass(6 * time.Minute)
		eventually(t, "a renewal that is put off has its own text", func() bool {
			ready(t, e.Service, d.ID)
			return strings.HasPrefix(str(row(t, e, d.ID).RuntimeError), "not renewed yet")
		})
		saysNow(t, e, d.ID, oldNote)
		e.Nodes.Snapshot(mended)
		pass(6 * time.Minute)
		eventually(t, "ready", func() bool { return ready(t, e.Service, d.ID) })
		if got := runsOn(t, e, d); got.RuntimeError != nil {
			t.Fatalf("the row still says %q", *got.RuntimeError)
		}
	})
	t.Run("a stop", func(t *testing.T) {
		e, d := noted(t)
		if err := e.Service.Stop(ctx, d.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		if got := row(t, e, d.ID); got.RuntimeError != nil {
			t.Fatalf("the row still says %q", *got.RuntimeError)
		}
	})
	t.Run("the container exits, and not before", func(t *testing.T) {
		e, d := noted(t)
		e.Service.Settings.ImageVersion = daemonVersion // a recreate may be for the image that it has
		e.Daemons.Connect(lifecycle.DaemonInfo{RowID: d.ID, ConnectedAt: time.Now(), Version: daemonVersion})
		e.Service.ReconcileContainers(ctx)
		if got := runsOn(t, e, d); got.RuntimeError == nil {
			t.Fatal("the note went while the old container runs")
		}
		code := 1
		e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
		e.Service.ReconcileContainers(ctx)
		if got := row(t, e, d.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
			t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
		}
	})
	for _, state := range []leases.LeaseState{leases.StateExited, leases.StateEnded} {
		t.Run("the lease is "+string(state), func(t *testing.T) {
			e := lt.New(t, "")
			w, l := started(t, e)
			saysNow(t, e, w.ID, oldNote)
			e.Service.ReconcileLeases(ctx)
			if got := row(t, e, w.ID); str(got.RuntimeError) != oldNote {
				t.Fatalf("while it runs the row says %q", str(got.RuntimeError))
			}
			e.System.Set(l.ID, state)
			e.Service.ReconcileLeases(ctx)
			if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil {
				t.Fatalf("%s %q", got.RuntimeStatus, str(got.RuntimeError))
			}
		})
	}
}

// The note is no renewal that is put off: it begins no trouble of the desk, and keeps none open.
func TestTheNoteOfARecreateIsNoTroubleOfTheDesk(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	filed := &issues{}
	d, _, look := told(t, e, filed)
	saysNow(t, e, d.ID, oldNote)
	for range 5 {
		look(time.Hour)
	}
	if len(filed.filed) != 0 {
		t.Fatalf("%+v", filed.filed)
	}
	saysNow(t, e, d.ID, "not renewed yet: its new image is not on the node")
	for range 5 {
		look(time.Hour)
	}
	if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
		t.Fatalf("%+v", filed.filed)
	}
	saysNow(t, e, d.ID, oldNote)
	look(time.Second)
	look(time.Second)
	if len(filed.filed) != 1 || filed.filed[0].resolved == "" {
		t.Fatalf("%+v", filed.filed)
	}
}

// An open page follows the agents of a workspace, so it is told of both notes.
func TestAnOpenPageIsToldOfTheNotes(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	pages, live := feedtest.Listen(t)
	e.Service.Feed = pages // before the first start, which reads it
	d := desk(t, e)
	e.Service.Settings.ImageVersion = newImage
	live.Forget()
	ids, err := e.Service.LiveAgentIDs(ctx, d.ID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("%v %v", ids, err)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.PullFails = "manifest unknown" })
	_, err = e.Service.Recreate(ctx, d.ID, "", "alice")
	refusal(t, err, 409, "WORKSPACE_IMAGE_NOT_PULLED")
	live.Hears(ids[0])
	live.Forget()
	eventually(t, "the renewal is put off", func() bool {
		ready(t, e.Service, d.ID)
		return strings.HasPrefix(str(row(t, e, d.ID).RuntimeError), "not renewed yet")
	})
	live.Hears(ids[0])
}
