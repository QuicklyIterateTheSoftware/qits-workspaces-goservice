package lifecycle_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// issues is a fake of the issues of qits-projects. It refuses what that refuses.
type issues struct {
	filed []issue
	// lost: the issue is filed, and the answer does not arrive. noResolve: none can be resolved.
	lost, noResolve bool
	// refuses, when it is not "", is why every issue is refused, with status, 400 when it is 0; asked counts the requests for one.
	refuses string
	status  int
	asked   int
}

// refusal is why qits-projects refuses the issue, "" when it does not (its internal/work/create.go: requireShortIssue, intake, resolveProject).
func (i *issues) refusal(project, title, text string) string {
	switch {
	case i.refuses != "":
		return i.refuses
	case strings.TrimSpace(project) == "":
		return "projectId is required"
	case strings.TrimSpace(title) == "":
		return "title is required"
	case utf8.RuneCountInString(text) > 280:
		return "An issue's description holds at most 280 characters. Put the analysis on the related work item."
	}
	return ""
}

// serve is a qits-projects that has these issues, and its client.
func (i *issues) serve(t *testing.T) *agents.ProjectsClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := func(status int, v any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(v)
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /projects/api/work":
			open := []map[string]string{}
			for n, f := range i.filed {
				if f.resolved == "" {
					open = append(open, map[string]string{"title": f.title, "qualifiedId": fmt.Sprint(n)})
				}
			}
			answer(200, map[string]any{"entities": open})
		case "POST /projects/api/work":
			var b struct{ Archetype, Project, Title, Description string }
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b.Archetype != "ISSUE" {
				t.Errorf("%+v %v", b, err)
			}
			id, err := i.OpenIssue(r.Context(), b.Project, b.Title, b.Description)
			if err != nil {
				answer(cmp.Or(i.status, 400), map[string]string{"message": err.Error()})
				return
			}
			answer(201, map[string]string{"qualifiedId": id})
		default:
			t.Errorf("asked %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return &agents.ProjectsClient{URL: srv.URL}
}

type issue struct{ title, text, resolved string }

func (i *issues) OpenIssue(_ context.Context, project, title, text string) (string, error) {
	i.asked++
	if why := i.refusal(project, title, text); why != "" {
		return "", errors.New(why)
	}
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
				!strings.Contains(f.text, " MiB were asked for") || !strings.Contains(f.text, "node nas ") || !strings.HasSuffix(f.text, " Once the desk starts, this issue closes by itself.") {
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
			for _, part := range []string{fmt.Sprintf("workspace %d ", d.ID), "(the image does not exist)", fmt.Sprintf("`qits workspaces start %d`", d.ID)} {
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
			for _, part := range []string{"billing: ", fmt.Sprintf("Workspace %d has waited over 60 minutes", w.ID), "10240 MiB of memory on nas,",
				"`qits workspaces stop <number>`"} {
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

// silent is a nodes-control that does not tell its containers, or what each service may use.
type silent struct {
	lifecycle.Containers
	containers, allotments bool
}

func (s silent) ListContainers(ctx context.Context, consumer string) ([]nodescontrol.Container, error) {
	if s.containers {
		return nil, errors.New("no list now")
	}
	return s.Containers.ListContainers(ctx, consumer)
}

func (s silent) ListAllotments(ctx context.Context, node string) ([]nodescontrol.ServiceMemory, error) {
	if s.allotments {
		return nil, errors.New("no list now")
	}
	return s.Containers.ListAllotments(ctx, node)
}

// Only a workspace that has memory on one of the named nodes is to be stopped, and only a percentage that is too small on all of them is
// the cause. What nobody can tell, the issue does not claim. The start asks for 10240 MiB, and a node has 40000.
func TestTheIssueOfAPassedStartAdvisesWhatHelps(t *testing.T) {
	const (
		stopOne   = " Stop one there: `qits workspaces list`, then `qits workspaces stop <number>`. This issue then closes by itself."
		noOther   = " No other workspace has memory there; `qits nodes allotments list` shows what each service has. Once it starts, this closes by itself."
		unknown   = " Stop a workspace there, if any; `qits nodes allotments list` shows what each service has. Once it starts, this closes by itself."
		tooSmall  = " The percentage of the workspaces there is too small: `qits nodes allotments set` raises it. Once it starts, this closes by itself."
		noPercent = " The workspaces have no percentage there: `qits nodes allotments set` gives them one. Once it starts, this closes by itself."
	)
	nas, lab := lt.NodeNas, lt.NodeLab
	on := func(e *lt.Env, node, consumer, reference string, mb int, change func(*nodescontrol.Container)) {
		c := nodescontrol.Container{ID: node + " " + reference, Consumer: consumer, Reference: &reference, Node: nodescontrol.NodeRef{Target: node},
			MemoryMb: mb, Wanted: "running", State: nodescontrol.StateRunning}
		if change != nil {
			change(&c)
		}
		e.Nodes.Add(c)
	}
	full := func(e *lt.Env, node string) { on(e, node, "someone", "service", 39000, nil) }
	nothing := func(*lt.Env, store.Workspace) {}
	fullNas := func(e *lt.Env, _ store.Workspace) { full(e, nas) }
	exited, off := 0, -2
	for name, c := range map[string]struct {
		percent []int                              // of nas and lab, -1 for no row there, off where they do not apply
		there   func(e *lt.Env, w store.Workspace) // when the issue is written
		silent  silent
		want    string
	}{
		"another service":   {[]int{50}, fullNas, silent{}, noOther},
		"another workspace": {[]int{50}, func(e *lt.Env, _ store.Workspace) { ours(e, "c1", 19000) }, silent{}, stopOne},
		"both":              {[]int{50}, func(e *lt.Env, _ store.Workspace) { on(e, nas, "someone", "service", 30000, nil); ours(e, "c2", 5000) }, silent{}, stopOne},
		"a workspace on a node that it may not go to": {[]int{50}, func(e *lt.Env, _ store.Workspace) {
			full(e, nas)
			on(e, lab, lifecycle.Consumer, "ws-99", 5000, nil)
		}, silent{}, noOther},
		"its own container": {[]int{50}, func(e *lt.Env, w store.Workspace) {
			full(e, nas)
			on(e, nas, lifecycle.Consumer, fmt.Sprintf("ws-%d", w.ID), 500, nil)
		}, silent{}, noOther},
		"a container that ended": {[]int{50}, func(e *lt.Env, _ store.Workspace) {
			full(e, nas)
			on(e, nas, lifecycle.Consumer, "ws-99", 500, func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &exited })
		}, silent{}, noOther},
		"the preparation of another": {[]int{50}, func(e *lt.Env, _ store.Workspace) {
			full(e, nas)
			on(e, nas, lifecycle.Consumer, "ws-99 preparation", 500, nil)
		}, silent{}, noOther},

		"a small percentage": {[]int{20}, nothing, silent{}, tooSmall},
		"no percentage":      {[]int{-1}, nothing, silent{}, noPercent},
		"a small percentage, only the free memory is told": {[]int{20}, func(e *lt.Env, _ store.Workspace) {
			share(e, func(s *lt.Share) { s.FreeOnly = true })
		}, silent{}, tooSmall},
		"small percentages on both nodes":                        {[]int{20, 20}, nothing, silent{}, tooSmall},
		"no percentage on both nodes":                            {[]int{-1, -1}, nothing, silent{}, noPercent},
		"a small percentage, and none on the other":              {[]int{20, -1}, nothing, silent{}, tooSmall},
		"none on the first, a small one there":                   {[]int{-1, 20}, nothing, silent{}, tooSmall},
		"a small percentage, the other node full":                {[]int{20, 50}, func(e *lt.Env, _ store.Workspace) { full(e, lab) }, silent{}, noOther},
		"a small percentage, the other node has none that apply": {[]int{20, off}, nothing, silent{}, noOther},
		"a full node, a small percentage there":                  {[]int{50, 20}, fullNas, silent{}, noOther},

		"the containers are not told":                       {[]int{50}, fullNas, silent{containers: true}, unknown},
		"the containers are not told, a small percentage":   {[]int{20}, nothing, silent{containers: true}, tooSmall},
		"the percentages are not told":                      {[]int{20}, nothing, silent{allotments: true}, noOther},
		"neither the containers nor the percentages, small": {[]int{20}, nothing, silent{containers: true, allotments: true}, unknown},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := []string{nas, lab}[:len(c.percent)]
			e := onNodes(t, nodes...)
			for i, percent := range c.percent {
				if percent == off {
					continue
				}
				e.Nodes.Shares[nodes[i]] = &lt.Share{UsableMb: 40000, Percent: percent}
			}
			roomFor(e, 0)
			for _, n := range nodes { // so that it is refused; what is there afterwards decides
				on(e, n, "someone", "first", 39000, nil)
			}
			filed := &issues{}
			e.Service.Issues = filed
			pass := clock(e)
			w := waitingWorker(t, e, "")
			if _, err := e.Service.DB.Exec(ctx, "update workspace set repository_project = 'billing' where id = $1", w.ID); err != nil {
				t.Fatal(err)
			}
			for _, n := range nodes {
				e.Nodes.Forget(n + " first")
			}
			c.there(e, w)
			c.silent.Containers = e.Service.Containers
			e.Service.Containers = c.silent
			pass(61 * time.Minute)
			for range 3 {
				e.Service.TellOfDeskWaits(ctx)
			}
			if len(filed.filed) != 1 || !strings.HasSuffix(filed.filed[0].text, c.want) {
				t.Fatalf("want%s: %+v", c.want, filed.filed)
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

// longest is a workspace whose issue has the longest variable parts that can be.
func longest() store.Workspace {
	why, node := "no space available: "+strings.Repeat("`größer` 😀 ", 200), strings.Repeat("n", 255)
	return store.Workspace{ID: math.MaxInt64, WorkspaceID: fmt.Sprintf("ws-%d", int64(math.MaxInt64)), RuntimeError: &why, Node: &node}
}

// Every issue fits into the limit of qits-projects, tells what is wrong, why and what helps, and marks a cut.
func TestTheIssuesFitIntoTheirLimit(t *testing.T) {
	manyNodes := slices.Repeat([]string{strings.Repeat("n", 255)}, 100)
	node, why := "ws-proof", "no space available: 10240 MiB were asked for, and the most that a fitting node has free is 512 MiB"
	row := store.Workspace{ID: 1000178, RuntimeError: &why, Node: &node}
	because := func(why string) string {
		row := row
		why = "no space available: " + why
		row.RuntimeError = &why
		return lifecycle.DeskIssueText(row, "MEMORY")
	}
	longestBecause := func(why string) string {
		row := longest()
		why = "no space available: " + why + *row.RuntimeError
		row.RuntimeError = &why
		return lifecycle.DeskIssueText(row, "MEMORY")
	}
	share := "10240 MiB were asked for, and the most that a fitting node has free is 1 MiB for the workspaces. The percentage of the workspaces on node ws-proof is the reason, " +
		"not its memory: the percentage of the workspaces there is 20 %, which is "
	nodeIsWhy := "10240 MiB were asked for, and the most that a fitting node has free is 1000 MiB for the workspaces. The memory of node ws-proof is the reason, " +
		"not the percentage of the workspaces: the percentage of the workspaces there is 50 %, which is 20000 MiB, and their other containers have 8000 MiB of it; the node has 1000 MiB free, and "
	const once = " Once the desk starts, this issue closes by itself."
	const ifOthers = "If others have enough there, stop one: `qits workspaces list`, `qits workspaces stop <number>`." + once
	const notEnough = "Stopping other workspaces does not free enough there; `qits nodes allotments list` shows what each service has." + once
	const stopOthers = "Stop one or more others there: `qits workspaces list`, then `qits workspaces stop <number>`." + once
	const smallPercentage = "The percentage of the workspaces there is too small: `qits nodes allotments set` raises it."
	const onceStarted = " Once it starts, this closes by itself."
	const noOther = "No other workspace has memory there; `qits nodes allotments list` shows what each service has." + onceStarted
	const whoHasIt = "Stop a workspace there, if any; `qits nodes allotments list` shows what each service has." + onceStarted
	yes, no := true, false
	small, none := int64(131071), int64(-1)
	// The names of real nodes, an id as they are now and more memory than any has.
	passed := func(othersHave *bool, mayUseMb *int64) string {
		return lifecycle.PassedIssueText(store.Workspace{ID: 1000178}, 131072, []string{"qits-laptop", "ubuntu-16gb-fsn1-1", "workstation", "ws-proof"}, othersHave, mayUseMb)
	}
	passedOn := "Workspace 1000178 has waited over 60 minutes for 131072 MiB of memory on qits-laptop, ubuntu-16gb-fsn1-1 and 2 more, and smaller ones may go first. "
	broken := "the image registry.example/qits-workspace:2026.1229.1 does not exist."
	failed := store.Workspace{ID: 1000178, RuntimeError: &broken}
	notRenewed := "not renewed yet: its new image is not on the node, and the old container runs on; it is tried again (node ws-proof has less than the 16 MiB free that a pull takes)"
	window := "stopped by the maintenance of node ws-proof until 2026-12-29 18:00 UTC (kernel upgrade); it goes on by itself then"
	refused := "no space available: node ws-proof is in maintenance until 2026-12-29 18:00 UTC (kernel upgrade); it starts by itself once a node has room"
	waitsForWindow := "The desk is down: workspace 7 waits for the end of the maintenance of node ws-proof (until 2026-12-29 18:00 UTC (kernel upgrade)). " +
		"That may change: `qits workspaces show 7` tells. The desk then goes on and this issue closes by itself."
	for name, c := range map[string]struct {
		text, want string
		cut        bool
	}{
		"memory":                 {lifecycle.DeskIssueText(row, "MEMORY"), "", true},
		"others' memory":         {because(nodeIsWhy + "9000 MiB without them"), "", true},
		"used memory":            {because(nodeIsWhy + "10240 MiB without them"), "", true},
		"longest others' memory": {longestBecause(nodeIsWhy + "9000 MiB without them "), "", true},
		"longest used memory":    {longestBecause(nodeIsWhy + "10240 MiB without them "), "", true},
		"no node takes it": {because("no node can take the workspace now: the node ws-proof cannot take it: it is away: its agent has not called for a minute"),
			"The desk is down: workspace 1000178 waits for a node (no node can take the workspace now: the node ws-proof cannot take it: it is away: its agent has not " +
				"c…). Stopping another one does not help; `qits nodes list` shows the nodes. Once the desk starts, this issue closes by itself.", true},
		"no node is listed": {because("no node is listed for workspaces"), "The desk is down: workspace 1000178 waits for a node (no node is listed for workspaces). " +
			"Name one: `qits workspaces placement-nodes set <node>`. Once the desk starts, this issue closes by itself.", false},
		"no node is known": {because("nodes-control knows none of the nodes nas, lab"), "The desk is down: workspace 1000178 waits for a node (nodes-control knows none of the nodes nas, lab). " +
			"Name one: `qits workspaces placement-nodes set <node>`. Once the desk starts, this issue closes by itself.", false},
		"no percentage": {because("10240 MiB were asked for, and the most that a fitting node has free is 0 MiB for the workspaces. The percentage of the workspaces on node ws-proof " +
			"is the reason, not its memory: the workspaces have no percentage of the memory of node ws-proof, so they get nothing there"), "The desk is down: workspace 1000178 waits for memory " +
			"on node ws-proof (10240 MiB were asked for, and the most that a fitting node has free is…). The workspaces have no percentage there: " +
			"`qits nodes allotments set` gives them one. Once the desk starts, this issue closes by itself.", true},
		"small percentage": {because(share + "8000 MiB, and their other containers have 500 MiB of it; the node has 9000 MiB free, and 9500 MiB without them"), "", true},
		"used percentage":  {because(share + "20480 MiB, and their other containers have 20479 MiB of it; the node has 9000 MiB free, and 29479 MiB without them"), "", true},
		"release budget": {because("node ws-proof: no room is counted: qits-system could not tell the release budget of node ws-proof (502)"), "The desk is down: workspace 1000178 waits for memory " +
			"on node ws-proof (node ws-proof: no room is counted: qits-system could not tell the release budget of node ws-proof (5…). Stopping another one does not help. It is tried again." + once, true},
		"repeated": {lifecycle.RepeatedIssueText(row, 12, "the container exited with code 137"), "The desk does not keep running: workspace 1000178 failed 12 times within an hour " +
			"(the container exited with code 137). It is started again by itself; `qits workspaces show 1000178` tells more. After an hour without a failure this issue closes by itself.", false},
		"longest repeated":         {lifecycle.RepeatedIssueText(longest(), 999, *longest().RuntimeError), "", true},
		"longest no node takes it": {longestBecause("no node can take the workspace now: "), "", true},
		"longest none is known":    {longestBecause("nodes-control knows none of the nodes "), "", true},
		"longest no percentage":    {longestBecause("the workspaces have no percentage of the memory of node "), "", true},
		"longest small percentage": {longestBecause(share + "8000 MiB, and their other containers have 500 MiB of it; the node has 9000 MiB free, and 9500 MiB without them "), "", true},
		"longest release budget":   {longestBecause("no room is counted: qits-system could not tell the release budget of node "), "", true},
		"failed": {lifecycle.DeskIssueText(failed, "FAILED"), "The desk is down: workspace 1000178 fails to start (the image registry.example/qits-workspace:2026.1229.1 does not exist). " +
			"It is tried again by itself. With the cause gone, `qits workspaces start 1000178` starts it at once. This issue then closes by itself.", false},
		"failed, no reason": {lifecycle.DeskIssueText(store.Workspace{ID: 7}, "FAILED"), "The desk is down: workspace 7 fails to start. " +
			"It is tried again by itself. With the cause gone, `qits workspaces start 7` starts it at once. This issue then closes by itself.", false},
		"passed": {lifecycle.PassedIssueText(row, 10240, []string{"ws-proof", "workstation"}, &yes, &small), "Workspace 1000178 has waited over 60 minutes for 10240 MiB of memory on ws-proof, workstation, " +
			"and smaller ones may go first. Stop one there: `qits workspaces list`, then `qits workspaces stop <number>`. This issue then closes by itself.", false},
		"renewal": {lifecycle.DeskIssueText(store.Workspace{ID: 7, Node: &node, RuntimeError: &notRenewed}, "RENEWAL"), "The desk runs on an old image: workspace 7 cannot get the new one on node ws-proof " +
			"(node ws-proof has less than the 16 MiB free that a pull takes). It is tried again. Once that works, this issue closes by itself.", false},
		"maintenance":                      {lifecycle.DeskIssueText(store.Workspace{ID: 7, Node: &node, RuntimeError: &window}, "MAINTENANCE"), waitsForWindow, false},
		"maintenance, refused":             {lifecycle.DeskIssueText(store.Workspace{ID: 7, Node: &node, RuntimeError: &refused}, "MAINTENANCE"), waitsForWindow, false},
		"longest maintenance":              {lifecycle.DeskIssueText(longest(), "MAINTENANCE"), "", true},
		"longest renewal":                  {lifecycle.DeskIssueText(longest(), "RENEWAL"), "", true},
		"longest memory":                   {lifecycle.DeskIssueText(longest(), "MEMORY"), "", true},
		"longest failed":                   {lifecycle.DeskIssueText(longest(), "FAILED"), "", true},
		"longest passed":                   {lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, &yes, nil), "", true},
		"passed, others' memory":           {passed(&no, nil), strings.Replace(passedOn, ", ubuntu-16gb-fsn1-1 and 2", " and 3", 1) + noOther, false},
		"passed, unknown":                  {passed(nil, nil), passedOn + whoHasIt, false},
		"passed, small percentage":         {passed(&no, &small), passedOn + smallPercentage + onceStarted, false},
		"passed, no percentage":            {passed(&no, &none), passedOn + "The workspaces have no percentage there: `qits nodes allotments set` gives them one." + onceStarted, false},
		"longest passed, others' memory":   {lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, &no, nil), "", true},
		"longest passed, unknown":          {lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, nil, nil), "", true},
		"longest passed, small percentage": {lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, &no, &small), "", true},
		"longest passed, no percentage":    {lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, &no, &none), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			n := utf8.RuneCountInString(c.text)
			t.Logf("%d: %s", n, c.text)
			if why := (&issues{}).refusal("billing", "It waits", c.text); why != "" {
				t.Fatalf("%d characters: %s", n, why)
			}
			if c.want != "" && c.text != c.want {
				t.Fatalf("want %s", c.want)
			}
			ticks := 2
			if strings.HasSuffix(name, "renewal") || strings.HasSuffix(name, "release budget") {
				ticks = 0
			} else if stops := strings.Contains(c.text, "`qits workspaces stop <number>`"); stops {
				ticks = 4
				if !strings.Contains(c.text, "`qits workspaces list`") {
					t.Fatal("it does not say where the number is from")
				}
			}
			if stops := map[string]bool{"memory": true, "used percentage": true, "used memory": true, "longest used memory": true, "passed": true, "longest memory": true, "longest passed": true}[name]; stops != (ticks == 4) {
				t.Fatal("whether it advises to stop another workspace")
			}
			if others := strings.HasSuffix(name, "others' memory") && !strings.Contains(name, "passed"); others != strings.Contains(c.text, notEnough) {
				t.Fatal("whether it says that stopping others is not enough")
			}
			if sure, unsure := strings.Contains(c.text, stopOthers), strings.Contains(c.text, ifOthers); sure != strings.Contains(name, "used ") || unsure != (name == "memory" || name == "longest memory") {
				t.Fatal("whether it is sure that stopping others helps")
			}
			if none := strings.Contains(name, "passed") && strings.HasSuffix(name, "others' memory"); none != strings.Contains(c.text, noOther) {
				t.Fatal("whether it says that no other workspace has memory")
			}
			if unknown := strings.HasSuffix(name, "passed, unknown"); unknown != strings.Contains(c.text, whoHasIt) {
				t.Fatal("whether it leaves open who has the memory")
			}
			if small := strings.HasSuffix(name, "small percentage"); small != strings.Contains(c.text, "`qits nodes allotments set` raises it") {
				t.Fatal("whether it advises a larger percentage")
			}
			if strings.Contains(c.text, "…") != c.cut || strings.Count(c.text, "`") != ticks || !strings.HasSuffix(c.text, " by itself.") {
				t.Fatal("not as it should be")
			}
		})
	}
	if text := lifecycle.PassedIssueText(longest(), math.MaxInt64, manyNodes, &yes, nil); !strings.Contains(text, "… and 99 more,") {
		t.Fatal(text)
	}
}

// The advice is true for every reason and for all that the other workspaces may have there, on one node and on several. Nobody has to
// believe the text: stopping the others lets the desk start where the issue says so, and does not where it says that this does not help.
// The desk asks for 3072 MiB, and a node with percentages has 40000.
func TestTheMemoryIssueAdvisesWhatHelps(t *testing.T) {
	const (
		stop      = "Stop one or more others there: "
		notEnough = "Stopping other workspaces does not free enough there; `qits nodes allotments list` shows what each service has. "
		tooSmall  = "The percentage of the workspaces there is too small: "
		noPercent = "The workspaces have no percentage there: "
		unknown   = "If others have enough there, stop one: "
	)
	nas, lab := lt.NodeNas, lt.NodeLab
	service := func(e *lt.Env, node string, mb int) {
		e.Nodes.Add(nodescontrol.Container{ID: "service " + node, Consumer: "someone", Reference: ref("service"), Node: nodescontrol.NodeRef{Target: node},
			MemoryMb: mb, Wanted: "running", State: nodescontrol.StateRunning})
	}
	refuses := func(e *lt.Env) { e.Nodes.NoSpace[nas] = 100 }
	for name, c := range map[string]struct {
		// percent are the percentages of nas and lab, below 0 for no row there. Without any, nas has room for free MiB of workspaces.
		percent []int
		free    int64
		full    func(e *lt.Env)
		on      string // what the issue says of the place
		want    string
		helps   bool // stopping the others
	}{
		"percentage, others nothing":    {[]int{5}, 0, func(*lt.Env) {}, "node nas", tooSmall, false},
		"percentage, others too little": {[]int{5}, 0, func(e *lt.Env) { ours(e, "c1", 500) }, "node nas", tooSmall, false},
		"percentage, others enough":     {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 19000) }, "node nas", stop, true},
		"percentage and node too small": {[]int{5}, 0, func(e *lt.Env) { ours(e, "c1", 500); service(e, nas, 39000) }, "node nas", tooSmall, false},
		"no percentage":                 {[]int{-1}, 0, func(*lt.Env) {}, "node nas", noPercent, false},

		"node, others nothing":    {[]int{50}, 0, func(e *lt.Env) { service(e, nas, 39000) }, "node nas", notEnough, false},
		"node, others too little": {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 300); service(e, nas, 38000) }, "node nas", notEnough, false},
		"node, others enough":     {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 6000); service(e, nas, 33000) }, "node nas", stop, true},

		// The node gave away more than it has: what is missing comes first.
		"node given away twice, others too little":     {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 4000); service(e, nas, 39000) }, "node nas", notEnough, false},
		"node given away twice, more than others have": {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 4000); service(e, nas, 45000) }, "node nas", notEnough, false},
		"node full, others enough":                     {[]int{50}, 0, func(e *lt.Env) { ours(e, "c1", 6000); service(e, nas, 34000) }, "node nas", stop, true},
		"node full, nodes-control tells no more": {[]int{50}, 0, func(e *lt.Env) {
			share(e, func(s *lt.Share) { s.FreeOnly = true })
			ours(e, "c1", 6000)
			service(e, nas, 34000)
		}, "node nas", unknown, true},
		"percentage, nodes-control tells no more": {[]int{5}, 0, func(e *lt.Env) {
			share(e, func(s *lt.Share) { s.FreeOnly = true })
			ours(e, "c1", 500)
		}, "node nas", tooSmall, false},

		"refused by nodes-control, others nothing": {[]int{50}, 0, refuses, "node nas", unknown, false},
		"refused by nodes-control, others enough":  {[]int{50}, 0, func(e *lt.Env) { refuses(e); ours(e, "c1", 6000) }, "node nas", unknown, false},

		"no percentages, others nothing": {nil, 100, func(*lt.Env) {}, "node nas", unknown, false},
		"no percentages, others enough":  {nil, 5000, func(e *lt.Env) { ours(e, "c1", 5000) }, "node nas", unknown, true},

		"two nodes, the better one's percentage is too small": {[]int{50, 5}, 0, func(e *lt.Env) { ours(e, "c1", 19500) }, "node lab", tooSmall, true},
		"two nodes, others enough on the better one":          {[]int{50, 50}, 0, func(e *lt.Env) { ours(e, "c1", 18000); service(e, lab, 39000) }, "node nas", stop, true},
		"two nodes, services have both":                       {[]int{50, 50}, 0, func(e *lt.Env) { service(e, nas, 39000); service(e, lab, 38000) }, "node lab", notEnough, false},
		"two nodes, no percentage and others enough":          {[]int{50, -1}, 0, func(e *lt.Env) { ours(e, "c1", 19000) }, "node nas", stop, true},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := []string{nas, lab}[:max(len(c.percent), 1)]
			e := onNodes(t, nodes...)
			split(e, 12400)
			for i := range c.percent {
				e.Nodes.Shares[nodes[i]] = &lt.Share{UsableMb: 40000, Percent: 50}
			}
			filed := &issues{}
			d, _, look := told(t, e, filed)
			if err := e.Service.Stop(ctx, d.ID, "the renewal of a project workspace"); err != nil {
				t.Fatal(err)
			}
			e.Daemons.Disconnect(d.ID)
			if len(nodes) > 1 { // it may go to each of them
				for _, q := range []string{"delete from workspace_directory", "update workspace set node = null, container_id = null, container_generation = null"} {
					if _, err := e.Service.DB.Exec(ctx, q); err != nil {
						t.Fatal(err)
					}
				}
			}
			e.Nodes.Snapshot(func(n *lt.NodesControl) {
				for i, percent := range c.percent {
					n.Shares[nodes[i]].Percent = percent
				}
			})
			if c.percent == nil {
				split(e, c.free)
			}
			c.full(e)
			pass := func() {
				for range 14 {
					e.Service.ReconcileContainers(ctx)
					e.Service.StartWaiting(ctx)
					if row(t, e, d.ID).QueuedAt == nil {
						_, _ = e.Service.Start(ctx, d.ID) // refused, which the row says
					}
					look(30 * time.Second)
				}
			}
			pass()
			if len(filed.filed) != 1 || filed.filed[0].resolved != "" {
				t.Fatalf("%+v; %s", filed.filed, str(row(t, e, d.ID).RuntimeError))
			}
			if text := filed.filed[0].text; !strings.Contains(text, " waits for memory on "+c.on+" (") || !strings.Contains(text, "). "+c.want) {
				t.Fatalf("want %s, %s: %s", c.on, c.want, text)
			}
			e.Nodes.Forget("c1")
			pass()
			if closed := filed.filed[0].resolved != ""; closed != c.helps {
				t.Fatalf("without the others: %+v; %s", filed.filed, str(row(t, e, d.ID).RuntimeError))
			}
		})
	}
}

// What qits-projects refuses is in the log once with its reason, though it is asked again as ever, and a new reason once more. The
// detail that the issue has no room for is there too.
func TestARefusedIssueIsLoggedOnceWithItsReason(t *testing.T) {
	e := onNodes(t, lt.NodeNas)
	split(e, 8000)
	filed := &issues{refuses: "Not today."}
	d, _, _ := told(t, e, filed)
	pass := clock(e)
	e.Service.Issues = filed.serve(t)
	fails(t, e, d.ID)
	out := logging(e)
	look := func(d time.Duration) {
		pass(d)
		e.Service.TellOfDeskWaits(ctx)
	}
	refused := func(why string, want, asked int) {
		t.Helper()
		n := 0
		for line := range strings.Lines(out.String()) {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, "no issue could be filed") && strings.Contains(line, why) {
				n++
			}
		}
		if n != want || filed.asked != asked {
			t.Fatalf("%d WARNs, want %d; asked %d times, want %d: %s", n, want, filed.asked, asked, out)
		}
	}
	look(time.Second)
	look(16 * time.Minute)
	refused("Not today.", 1, 1)
	for range 4 {
		look(2*time.Minute + time.Second)
	}
	refused("Not today.", 1, 5)
	filed.refuses = "Not here."
	for range 2 {
		look(2*time.Minute + time.Second)
	}
	refused("Not here.", 1, 7)
	// Told already, and in turn.
	for _, why := range []string{"Not today.", "Not here."} {
		filed.refuses = why
		look(2*time.Minute + time.Second)
		refused(why, 1, filed.asked)
	}
	// Only a number is another one.
	for i := range 3 {
		filed.refuses = fmt.Sprintf("dial tcp 10.0.0.7:%d: connection refused after %dms", 40000+i, 7*i)
		look(2*time.Minute + time.Second)
	}
	refused("dial tcp 10.0.0.7:40000: connection refused after 0ms", 1, 12)
	refused("dial tcp", 1, 12)
	filed.status = http.StatusBadGateway
	look(2*time.Minute + time.Second)
	refused("dial tcp", 2, 13)
	filed.refuses = ""
	look(2*time.Minute + time.Second)
	refused("", 4, 14)
	if len(filed.filed) != 1 || !strings.Contains(filed.filed[0].text, "(the image does not exist)") {
		t.Fatalf("%+v", filed)
	}
	if n := strings.Count(out.String(), "does not run\" "); n != 1 || !strings.Contains(out.String(), `why="the image does not exist"`) {
		t.Fatalf("%d: %s", n, out)
	}
}
