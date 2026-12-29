package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// issues is a fake of the issues of qits-projects.
type issues struct {
	filed []issue
	// lost: the issue is filed, and the answer does not arrive. noResolve: none can be resolved.
	lost, noResolve bool
}

type issue struct{ title, text, resolved string }

func (i *issues) OpenIssue(_ context.Context, project, title, text string) (string, error) {
	i.filed = append(i.filed, issue{title: title, text: project + ": " + text})
	if i.lost {
		i.lost = false
		return "", errors.New("no answer")
	}
	return fmt.Sprint(len(i.filed) - 1), nil
}

func (i *issues) FindOpenIssue(_ context.Context, title string) (string, error) {
	for n, f := range i.filed {
		if f.title == title && f.resolved == "" {
			return fmt.Sprint(n), nil
		}
	}
	return "", nil
}

func (i *issues) ResolveIssue(_ context.Context, id, reason string) error {
	if i.noResolve {
		return errors.New("403")
	}
	for n := range i.filed {
		if fmt.Sprint(n) == id {
			if i.filed[n].resolved != "" {
				return errors.New("it is resolved already")
			}
			i.filed[n].resolved = reason
		}
	}
	return nil
}

// told is e with a desk of the project billing, whose issues go to filed, a second process, and a clock for both. look is a look of
// both processes after d.
func told(t *testing.T, e *lt.Env, filed *issues) (d store.Workspace, other *lifecycle.Service, look func(d time.Duration)) {
	t.Helper()
	d = desk(t, e)
	if _, err := e.Service.DB.Exec(ctx, "update workspace set repository_project = 'billing', repository_name = 'invoices' where id = $1", d.ID); err != nil {
		t.Fatal(err)
	}
	other = otherProcess(t, e)
	other.Subject, other.TargetReserves = lt.Subject, e.Reserves
	e.Service.Issues, other.Issues = filed, filed
	pass := clock(e, other)
	return d, other, func(d time.Duration) {
		pass(d)
		e.Service.TellOfDeskWaits(ctx)
		other.TellOfDeskWaits(ctx)
	}
}

// split is nas without percentages, with room for mb MiB of workspaces.
func split(e *lt.Env, mb int64) {
	e.Reserves.List = []lifecycle.TargetReserve{{ID: lt.NodeNasID, Name: lt.NodeNas, ReleaseMb: 1000, MemoryMaxBytes: (1000 + mb) << 20}}
}

func gone(e *lt.Env, w store.Workspace) {
	e.Nodes.Set(w.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
	e.Daemons.Disconnect(w.ID)
}

// A desk that waits for memory for 5 minutes is told of once, by whichever of two processes, and its issue is resolved when it has
// its memory: with percentages, where its start waits, and without, where only the scheduler of its agents asks again. A lost answer
// files no second issue.
func TestADeskThatWaitsForMemoryIsToldOf(t *testing.T) {
	stop := func(t *testing.T, e *lt.Env, d store.Workspace) {
		if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
			t.Fatal(err)
		}
		e.Daemons.Disconnect(d.ID)
	}
	wentAway := func(_ *testing.T, e *lt.Env, d store.Workspace) { gone(e, d) }
	for name, c := range map[string]struct {
		percentages, lost bool
		lose              func(*testing.T, *lt.Env, store.Workspace)
	}{
		"percentages, gone":                     {true, false, wentAway},
		"percentages, gone, the answer is lost": {true, true, wentAway},
		"percentages, renewed":                  {true, false, stop},
		"no percentages, gone":                  {false, false, wentAway},
		"no percentages, renewed":               {false, true, stop},
	} {
		t.Run(name, func(t *testing.T) {
			var e *lt.Env
			if c.percentages {
				e = shared(t, 20)
			} else {
				e = onNodes(t, lt.NodeNas)
				split(e, 12400)
			}
			filed := &issues{lost: c.lost}
			d, _, look := told(t, e, filed)
			c.lose(t, e, d)
			another(e, "c1", 39000)
			e.Nodes.StartNoSpace = !c.percentages
			e.Service.ReconcileContainers(ctx)
			scheduler := func() {
				if row(t, e, d.ID).QueuedAt == nil {
					_, err := e.Service.Start(ctx, d.ID)
					if err != nil && !lifecycle.IsNoSpace(err) {
						t.Fatal(err)
					}
				}
			}
			scheduler()
			if (row(t, e, d.ID).QueuedAt != nil) != c.percentages {
				t.Fatal("queued_at")
			}
			look(time.Second)
			for range 4 {
				look(time.Minute)
				scheduler()
			}
			if len(filed.filed) != 0 {
				t.Fatalf("told too early: %v", filed.filed)
			}
			for range 5 {
				look(time.Minute + time.Second)
				scheduler()
			}
			if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
				t.Fatalf("%+v", filed)
			}
			if f := filed.filed[0]; !strings.HasPrefix(f.title, "The desk of billing waits for memory since ") || !strings.HasPrefix(f.text, "billing: ") ||
				!strings.Contains(f.text, "o space available") || !strings.Contains(f.text, "`qits nodes allotments set`") || strings.Contains(f.text, "qits nodes memory") {
				t.Fatalf("%+v", f)
			}
			e.Nodes.Forget("c1")
			e.Service.StartWaiting(ctx)
			scheduler()
			runs(t, e, d.ID)
			look(time.Second)
			look(time.Second)
			if len(filed.filed) != 1 || filed.filed[0].resolved != "The desk has its memory." {
				t.Fatalf("%+v", filed)
			}
		})
	}
}

// An issue that cannot be resolved does not keep the next wait from being told of, and is resolved once that works.
func TestAnIssueThatCannotBeResolvedSilencesNothing(t *testing.T) {
	e := shared(t, 20)
	filed := &issues{noResolve: true}
	d, _, look := told(t, e, filed)
	for i := range 2 {
		c := fmt.Sprint("c", i)
		gone(e, row(t, e, d.ID))
		another(e, c, 39000)
		e.Service.ReconcileContainers(ctx)
		look(time.Second)
		look(6 * time.Minute)
		if len(filed.filed) != i+1 {
			t.Fatalf("wait %d: %+v", i, filed)
		}
		e.Nodes.Forget(c)
		e.Service.StartWaiting(ctx)
		runs(t, e, d.ID)
		look(time.Hour)
	}
	filed.noResolve = false
	look(time.Minute)
	if filed.filed[0].resolved == "" || filed.filed[1].resolved == "" {
		t.Fatalf("%+v", filed)
	}
}

// Without anybody to file an issue there is one WARN for each wait. A stop ends the wait.
func TestADeskIsToldOfWithoutIssues(t *testing.T) {
	e := shared(t, 0)
	e.Service.Settings.ProjectContainerMemoryMb = 3072
	w, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	agentOn(t, e, w.ID, true)
	eventually(t, "it waits", func() bool { return lifecycle.WaitIsRefused(row(t, e, w.ID)) })
	pass := clock(e)
	out := logging(e)
	warns := func(want int) {
		t.Helper()
		for range 3 {
			pass(3 * time.Minute)
			e.Service.TellOfDeskWaits(ctx)
		}
		if n := strings.Count(out.String(), "level=WARN"); n != want {
			t.Fatalf("%d, want %d: %s", n, want, out)
		}
	}
	warns(1)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	warns(1)
	if _, err := e.Service.Start(ctx, w.ID); !lifecycle.IsNoSpace(err) {
		t.Fatal(err)
	}
	warns(2)
}

// fails has nodes-control say that the container of the desk failed.
func fails(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	why := "the image does not exist"
	e.Nodes.Set(row(t, e, id).ContainerID.String(), func(c *nodescontrol.Container) { c.State, c.Problem = nodescontrol.StateFailed, &why })
	e.Daemons.Disconnect(id)
	e.Service.ReconcileContainers(ctx)
	if got := status(t, e, id); got != apigen.WorkspaceRuntimeStatusFailed.String() {
		t.Fatalf("the desk is %s", got)
	}
}

// A desk that failed keeps its memory for 15 minutes, also when a start in between fails too. Then it is told of, and others get the
// memory. The issue is resolved once it runs.
func TestAFailedDeskKeepsItsMemoryFor15Minutes(t *testing.T) {
	for name, percentages := range map[string]bool{"percentages": true, "no percentages": false} {
		t.Run(name, func(t *testing.T) {
			e := onNodes(t, lt.NodeNas)
			if percentages {
				e.Nodes.Shares[lt.NodeNas] = &lt.Share{UsableMb: 40000, Percent: 20} // 8000
			}
			split(e, 8000)
			filed := &issues{}
			d, other, look := told(t, e, filed)
			fails(t, e, d.ID)
			w := slot(t, e)
			worker := func(s *lifecycle.Service) bool {
				t.Helper()
				if _, err := s.Start(ctx, w.ID); err != nil && !lifecycle.IsNoSpace(err) {
					t.Fatal(err)
				}
				s.StartWaiting(ctx)
				return status(t, e, w.ID) != apigen.WorkspaceRuntimeStatusStopped.String()
			}
			look(time.Second)
			for range 7 {
				look(time.Minute)
				if worker(e.Service) || worker(other) {
					t.Fatal("the worker took the memory of the desk")
				}
			}
			if _, err := e.Service.Start(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			look(time.Second)
			fails(t, e, d.ID)
			for range 7 {
				look(time.Minute)
				if worker(e.Service) || worker(other) {
					t.Fatal("the worker took the memory of the desk")
				}
			}
			if len(filed.filed) != 0 {
				t.Fatalf("told too early: %+v", filed)
			}
			look(time.Minute + time.Second)
			look(time.Minute + time.Second)
			if !worker(other) {
				t.Fatalf("the desk keeps its memory after 15 minutes: %s", str(row(t, e, w.ID).RuntimeError))
			}
			if len(filed.filed) != 1 || !strings.HasPrefix(filed.filed[0].title, "The desk of billing does not start since ") {
				t.Fatalf("%+v", filed)
			}
			for _, part := range []string{d.WorkspaceID, "The image does not exist", fmt.Sprintf("`qits workspaces start %d`", d.ID)} {
				if !strings.Contains(filed.filed[0].text, part) {
					t.Fatalf("%q is not in %s", part, filed.filed[0].text)
				}
			}
			// It finds no memory now, and comes first again. Its first issue stays until it runs.
			if _, err := e.Service.Start(ctx, d.ID); !lifecycle.IsNoSpace(err) {
				t.Fatal(err)
			}
			look(time.Second)
			if filed.filed[0].resolved != "" {
				t.Fatal("resolved though the desk does not run")
			}
			e.Nodes.Forget(row(t, e, w.ID).ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			look(2 * time.Minute)
			if worker(other) {
				t.Fatal("a desk that waits for memory comes first")
			}
			if status(t, e, d.ID) == apigen.WorkspaceRuntimeStatusStopped.String() {
				if _, err := e.Service.Start(ctx, d.ID); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, "the desk has a container", func() bool { return status(t, e, d.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
			look(time.Second)
			if filed.filed[0].resolved != "" {
				t.Fatal("resolved though the desk does not run")
			}
			runs(t, e, d.ID)
			look(time.Second)
			if filed.filed[0].resolved != "The desk runs." || slices.ContainsFunc(filed.filed, func(i issue) bool { return i.resolved == "" }) {
				t.Fatalf("%+v", filed)
			}
		})
	}
}

// The start of the desk failed before its agents ever ran: they are queued again without the workspace, and it keeps its memory.
func TestAFailedDeskKeepsItsMemoryForAgentsThatNeverRan(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	split(e, 8000)
	d, _, look := told(t, e, &issues{})
	fails(t, e, d.ID)
	agent, _ := e.ProjectAgent(t, d.ID, "desk")
	for _, set := range []string{"run_state = 'STOPPED' where id <> $1", "run_state = 'QUEUED', workspace_id = null where id = $1"} {
		if _, err := e.Service.DB.Exec(ctx, "update agent_worktree set "+set, agent); err != nil {
			t.Fatal(err)
		}
	}
	w := slot(t, e)
	look(time.Second)
	look(14 * time.Minute)
	if _, err := e.Service.Start(ctx, w.ID); !lifecycle.IsNoSpace(err) {
		t.Fatalf("the worker took the memory of the desk: %v", err)
	}
	look(2 * time.Minute)
	startedOnNodes2(t, e, w.ID)
}

// A desk that failed, was repaired and ran for less than the time between two looks has its full 15 minutes when it fails again, and
// the issue of the first time is resolved.
func TestARepairedDeskThatFailsAgainHasItsFull15Minutes(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	split(e, 8000)
	filed := &issues{}
	d, other, look := told(t, e, filed)
	fails(t, e, d.ID)
	look(time.Second)
	look(16 * time.Minute)
	if len(filed.filed) != 1 {
		t.Fatalf("%+v", filed)
	}
	if _, err := e.Service.Start(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	runs(t, e, d.ID)
	fails(t, e, d.ID) // no look saw it run
	w := slot(t, e)
	for range 14 {
		look(time.Minute)
		if _, err := other.Start(ctx, w.ID); !lifecycle.IsNoSpace(err) {
			t.Fatalf("the worker took the memory of the desk: %v", err)
		}
	}
	if len(filed.filed) != 1 || !strings.HasPrefix(filed.filed[0].resolved, "The desk ran.") {
		t.Fatalf("%+v", filed)
	}
	look(2 * time.Minute)
	if len(filed.filed) != 2 || filed.filed[1].resolved != "" {
		t.Fatalf("%+v", filed)
	}
	startedOnNodes2(t, e, w.ID)
}

// An issue that cannot be resolved gives one WARN of two processes, however long that lasts.
func TestAnIssueThatCannotBeResolvedWarnsOnce(t *testing.T) {
	e := shared(t, 20)
	filed := &issues{noResolve: true}
	d, other, look := told(t, e, filed)
	fails(t, e, d.ID)
	look(time.Second)
	look(16 * time.Minute)
	if _, err := e.Service.Start(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	runs(t, e, d.ID)
	out := logging(e)
	other.Log = e.Service.Log
	for range 20 {
		look(30 * time.Second)
	}
	if n := strings.Count(out.String(), "level=WARN"); n != 1 {
		t.Fatalf("%d: %s", n, out)
	}
	filed.noResolve = false
	look(30 * time.Second)
	if filed.filed[0].resolved != "The desk runs." {
		t.Fatalf("%+v", filed)
	}
}

// A start that waits where the percentages apply is told of once, by whichever of two processes, when it has waited for its hour. The
// issue is resolved when it starts, or when somebody stops it.
func TestAStartThatOthersMayPassIsToldOf(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprint("stopped ", stopped), func(t *testing.T) {
			e := shared(t, 50)
			filed := &issues{}
			_, _, look := told(t, e, filed)
			ours(e, "c1", 12000)
			w := waitingWorker(t, e, percentIs)
			if _, err := e.Service.DB.Exec(ctx, "update workspace set repository_project = 'billing' where id = $1", w.ID); err != nil {
				t.Fatal(err)
			}
			for range 59 {
				look(time.Minute)
			}
			if len(filed.filed) != 0 {
				t.Fatalf("told too early: %+v", filed)
			}
			for range 10 {
				look(time.Minute)
				e.Service.StartWaiting(ctx)
			}
			if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
				t.Fatalf("%+v", filed)
			}
			f := filed.filed[0]
			if !strings.HasPrefix(f.title, "The workspace "+w.WorkspaceID+" waits for memory since ") {
				t.Fatal(f.title)
			}
			for _, part := range []string{"billing: ", fmt.Sprintf("number %d", w.ID), "10240 MiB", "nodes: nas", "o space available",
				"`qits nodes allotments set`", fmt.Sprintf("`qits workspaces stop %d`", w.ID)} {
				if !strings.Contains(f.text, part) {
					t.Fatalf("%q is not in %s", part, f.text)
				}
			}
			want := "The workspace has its memory."
			if stopped {
				want = "Its start does not wait any more."
				if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
					t.Fatal(err)
				}
			} else {
				e.Nodes.Forget("c1")
				look(2 * time.Minute)
				e.Service.StartWaiting(ctx)
			}
			look(30 * time.Second)
			look(30 * time.Second)
			if len(filed.filed) != 1 || filed.filed[0].resolved != want {
				t.Fatalf("%+v", filed)
			}
		})
	}
}

// Without percentages there is no hour, and nothing is told.
func TestAStartThatWaitsWithoutPercentagesIsNotToldOf(t *testing.T) {
	e := shared(t, 50)
	filed := &issues{}
	_, _, look := told(t, e, filed)
	another(e, "c1", 36000)
	startRefused(t, e, memoryIs)
	e.Nodes.Snapshot(func(n *lt.NodesControl) { delete(n.Shares, lt.NodeNas) })
	look(2 * time.Hour)
	if len(filed.filed) != 0 {
		t.Fatalf("%+v", filed)
	}
}
