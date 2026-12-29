package lifecycle_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
)

// issues is a fake of the issues of qits-projects.
type issues struct {
	open     []string // titles
	texts    []string
	resolved []string
	// lost: the issue is filed, and the answer does not arrive.
	lost bool
}

func (i *issues) OpenIssue(_ context.Context, project, title, text string) (string, error) {
	i.open, i.texts = append(i.open, title), append(i.texts, project+": "+text)
	if i.lost {
		i.lost = false
		return "", errors.New("no answer")
	}
	return "billing-9", nil
}

func (i *issues) FindOpenIssue(_ context.Context, title string) (string, error) {
	if slices.Contains(i.open, title) {
		return "billing-9", nil
	}
	return "", nil
}

func (i *issues) ResolveIssue(_ context.Context, id, reason string) error {
	i.resolved = append(i.resolved, id+": "+reason)
	return nil
}

// A desk that waits for memory for 5 minutes is told of once, by whichever of two processes, and its issue is resolved when it has
// its memory. A lost answer files no second issue.
func TestADeskThatWaitsForMemoryIsToldOf(t *testing.T) {
	for name, lost := range map[string]bool{"filed": false, "the answer is lost": true} {
		t.Run(name, func(t *testing.T) {
			e := shared(t, 20)
			filed := &issues{lost: lost}
			e.Service.Issues = filed
			now := time.Now()
			clock := func() time.Time { return now }
			lifecycle.SetClock(e.Service, clock)
			d := desk(t, e)
			if _, err := e.Service.DB.Exec(ctx, "update workspace set repository_project = 'billing', repository_name = 'invoices' where id = $1", d.ID); err != nil {
				t.Fatal(err)
			}
			e.Nodes.Set(d.ContainerID.String(), func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
			e.Daemons.Disconnect(d.ID)
			another(e, "c1", 39000)
			e.Service.ReconcileContainers(ctx)
			startRefused(t, e, "no space available") // no desk: nobody is told of it
			other := otherProcess(t, e)
			other.Issues = filed
			lifecycle.SetClock(other, clock)
			look := func(d time.Duration) {
				now = now.Add(d)
				e.Service.TellOfDeskWaits(ctx)
				other.TellOfDeskWaits(ctx)
			}
			look(4 * time.Minute)
			if len(filed.open) != 0 {
				t.Fatalf("told too early: %v", filed.open)
			}
			for range 5 {
				look(time.Minute + time.Second)
			}
			if len(filed.open) != 1 || !strings.HasPrefix(filed.open[0], "The desk of billing waits for memory since ") ||
				!strings.HasPrefix(filed.texts[0], "billing: ") || !strings.Contains(filed.texts[0], memoryIs) || len(filed.resolved) != 0 {
				t.Fatalf("%+v", filed)
			}
			w, err := q(e).ListDeskMemoryWaits(ctx)
			if err != nil || len(w) != 1 || str(w[0].Issue) != "billing-9" {
				t.Fatalf("%+v %v", w, err)
			}
			e.Nodes.Forget("c1")
			e.Service.StartWaiting(ctx)
			runs(t, e, d.ID)
			look(time.Second)
			look(time.Second)
			if !slices.Equal(filed.resolved, []string{"billing-9: The desk has its memory."}) {
				t.Fatalf("resolved: %v", filed.resolved)
			}
			if w, err = q(e).ListDeskMemoryWaits(ctx); err != nil || len(w) != 0 {
				t.Fatalf("%+v %v", w, err)
			}
		})
	}
}

// Without anybody to file an issue the WARN stays, and the wait ends too.
func TestADeskIsToldOfWithoutIssues(t *testing.T) {
	e := shared(t, 0)
	e.Service.Settings.ProjectContainerMemoryMb = 3072
	w, err := e.Service.CreateProjectSlot(ctx, lt.RepoID)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "it waits", func() bool { return row(t, e, w.ID).QueuedAt != nil })
	pass := clock(e)
	pass(6 * time.Minute)
	told := func(want int) {
		t.Helper()
		e.Service.TellOfDeskWaits(ctx)
		if l, err := q(e).ListDeskMemoryWaits(ctx); err != nil || len(l) != want {
			t.Fatalf("%+v %v", l, err)
		}
	}
	told(1)
	if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	told(0)
}
