package lifecycle_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// faultyDesk is a desk whose failures both processes see at the same time.
type faultyDesk struct {
	t     *testing.T
	e     *lt.Env
	other *lifecycle.Service
	id    int64
}

func (b faultyDesk) set(change func(c *nodescontrol.Container)) {
	b.t.Helper()
	b.e.Nodes.Set(row(b.t, b.e, b.id).ContainerID.String(), change)
}

func (b faultyDesk) seen() {
	b.t.Helper()
	b.e.Daemons.Disconnect(b.id)
	var both sync.WaitGroup
	for _, s := range []*lifecycle.Service{b.e.Service, b.other} {
		both.Go(func() { s.ReconcileContainers(ctx) })
	}
	both.Wait()
}

func (b faultyDesk) is(want apigen.WorkspaceRuntimeStatus) {
	b.t.Helper()
	if got := row(b.t, b.e, b.id); got.RuntimeStatus != want.String() {
		b.t.Fatalf("the desk is %s (%s), want %s", got.RuntimeStatus, str(got.RuntimeError), want)
	}
}

// exits has the container end by itself.
func (b faultyDesk) exits() {
	b.t.Helper()
	code := 137
	b.set(func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, &code })
	b.seen()
}

// fails has nodes-control say that the container failed.
func (b faultyDesk) fails() {
	b.t.Helper()
	why := "the image does not exist"
	b.set(func(c *nodescontrol.Container) { c.State, c.Problem = nodescontrol.StateFailed, &why })
	b.seen()
	b.is(apigen.WorkspaceRuntimeStatusFailed)
}

func (b faultyDesk) starts() {
	b.t.Helper()
	if _, err := b.e.Service.Start(ctx, b.id); err != nil {
		b.t.Fatal(err)
	}
	eventually(b.t, "PROVISIONING", func() bool { return status(b.t, b.e, b.id) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
}

func (b faultyDesk) comesUp() {
	b.t.Helper()
	b.starts()
	runs(b.t, b.e, b.id)
}

// failures are those that are noted.
func (b faultyDesk) failures() []store.DeskFailure {
	b.t.Helper()
	l, err := q(b.e).ListDeskFailures(ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	return l
}

func faulty(t *testing.T) (b faultyDesk, filed *issues, look func(time.Duration)) {
	t.Helper()
	e := onNodes(t, lt.NodeNas)
	split(e, 8000)
	filed = &issues{}
	d, other, look := told(t, e, filed)
	return faultyDesk{t, e, other, d.ID}, filed, look
}

// A desk that fails 3 times within an hour is told of at once and once, by whichever of two processes, though no look sees it down: its
// container exits after it ran, or fails, or its checkout does. The issue is resolved an hour after it ran again.
func TestADeskThatFailsAgainAndAgainIsToldOf(t *testing.T) {
	exits := func(b faultyDesk) { b.exits(); b.is(apigen.WorkspaceRuntimeStatusStopped) }
	fails := func(b faultyDesk) { b.fails() }
	checkout := func(b faultyDesk) {
		b.exits()
		b.starts()
		b.e.Daemons.Connect(lifecycle.DaemonInfo{RowID: b.id, ConnectedAt: time.Now()})
		b.e.Service.DaemonConnected(b.id, daemonVersion)
		b.e.Service.Provisioned(b.id, false, "no such branch")
		eventually(b.t, "FAILED", func() bool { return status(b.t, b.e, b.id) == apigen.WorkspaceRuntimeStatusFailed.String() })
	}
	for name, c := range map[string]struct {
		how [3]func(faultyDesk)
		why string
	}{
		"exits":                    {[3]func(faultyDesk){exits, exits, exits}, "the container exited with code 137"},
		"failed":                   {[3]func(faultyDesk){fails, fails, fails}, "the image does not exist"},
		"mixed":                    {[3]func(faultyDesk){checkout, exits, fails}, "the image does not exist"},
		"mixed, the checkout last": {[3]func(faultyDesk){fails, exits, checkout}, "workspace-daemon self-provision failed: no such branch"},
	} {
		t.Run(name, func(t *testing.T) {
			b, filed, look := faulty(t)
			out := logging(b.e)
			b.other.Log = b.e.Service.Log
			for i, down := range c.how {
				look(25 * time.Minute)
				if len(filed.filed) != 0 {
					t.Fatalf("told after %d: %+v", i, filed)
				}
				down(b)
				if i < 2 {
					b.comesUp()
				}
			}
			for range 3 {
				look(30 * time.Second)
			}
			if len(filed.filed) != 1 || !strings.HasPrefix(filed.filed[0].title, "The desk of billing fails again and again since ") {
				t.Fatalf("%+v", filed)
			}
			want := fmt.Sprintf("billing: The desk does not keep running: workspace %d failed 3 times within an hour (%s). It is started again by itself; "+
				"`qits workspaces show %d` tells more. After an hour without a failure this issue closes by itself.", b.id, c.why, b.id)
			if filed.filed[0].text != want {
				t.Fatalf("%s\nwant %s", filed.filed[0].text, want)
			}
			if n := strings.Count(out.String(), "fails again and again"); n != 1 {
				t.Fatalf("%d WARNs: %s", n, out)
			}
			b.comesUp()
			look(59 * time.Minute)
			if filed.filed[0].resolved != "" {
				t.Fatal("resolved too early")
			}
			look(2 * time.Minute)
			look(30 * time.Second)
			if len(filed.filed) != 1 || filed.filed[0].resolved != "The desk has not failed for an hour." {
				t.Fatalf("%+v", filed)
			}
			if l := b.failures(); len(l) != 0 {
				t.Fatalf("kept %+v", l)
			}
		})
	}
}

// Two failures in an hour are no issue, nor are three in more than one.
func TestADeskThatFailsSeldomIsNotToldOf(t *testing.T) {
	b, filed, look := faulty(t)
	for range 6 {
		b.exits()
		b.comesUp()
		look(31 * time.Minute)
	}
	if len(filed.filed) != 0 {
		t.Fatalf("%+v", filed)
	}
}

// Starts that fail one after the other are one failure, whose reason is the last one's, whatever wrote them.
func TestFailedStartsInARowAreOneFailure(t *testing.T) {
	b, filed, look := faulty(t)
	b.exits()
	for range 4 {
		look(time.Minute)
		b.starts()
		b.fails()
	}
	l := b.failures()
	if len(l) != 1 || l[0].OverAt != nil || l[0].Why != "the image does not exist" || l[0].LastAt.Sub(l[0].FailedAt) < 3*time.Minute || len(filed.filed) != 0 {
		t.Fatalf("%+v %+v", l, filed)
	}
	b.comesUp()
	if l = b.failures(); len(l) != 1 || l[0].OverAt == nil {
		t.Fatalf("%+v", l)
	}
}

// A start that fails before there is a container is a failure too.
func TestAStartThatCannotBePlacedIsAFailure(t *testing.T) {
	e := shared(t, 50)
	d, other, _ := told(t, e, &issues{})
	b := faultyDesk{t, e, other, d.ID}
	if err := e.Service.Stop(ctx, d.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	e.Nodes.Snapshot(func(n *lt.NodesControl) { n.TooLarge[lt.NodeNas] = true })
	_, _ = e.Service.Start(ctx, d.ID)
	b.is(apigen.WorkspaceRuntimeStatusFailed)
	if l := b.failures(); len(l) != 1 || l[0].Why != str(row(t, e, d.ID).RuntimeError) {
		t.Fatalf("%+v", l)
	}
}

// A new process counts on from what the one before noted.
func TestARestartLosesNoFailure(t *testing.T) {
	b, filed, look := faulty(t)
	for i := range 3 {
		b.exits()
		if i < 2 {
			b.comesUp()
			next := otherProcess(t, b.e)
			next.Subject, next.TargetReserves, next.Issues = lt.Subject, b.e.Reserves, filed
			b.other = next
			lifecycle.SetClock(next, func() time.Time { return time.Now().Add(time.Duration(i+1) * time.Minute) })
			look(time.Minute)
		}
	}
	b.other.TellOfDeskWaits(ctx)
	if len(filed.filed) != 1 || !strings.Contains(filed.filed[0].text, "failed 3 times") {
		t.Fatalf("%+v", filed)
	}
}

// A desk that is down for long after its third failure has one issue, which is not resolved while that lasts. When it was down for long
// before, the issue of that is the one, until it runs.
func TestADeskHasOneIssueForItsFailures(t *testing.T) {
	open := func(filed *issues) (titles []string) {
		for _, f := range filed.filed {
			if f.resolved == "" {
				titles = append(titles, f.title)
			}
		}
		return titles
	}
	t.Run("the third lasts", func(t *testing.T) {
		b, filed, look := faulty(t)
		for i := range 3 {
			b.fails()
			if i < 2 {
				b.comesUp()
			}
		}
		for range 100 {
			look(time.Minute)
		}
		if len(filed.filed) != 1 || filed.filed[0].resolved != "" || !strings.Contains(filed.filed[0].title, "again and again") {
			t.Fatalf("%+v", filed)
		}
	})
	t.Run("the third had its issue", func(t *testing.T) {
		b, filed, look := faulty(t)
		b.fails()
		b.comesUp()
		b.fails()
		b.comesUp()
		b.fails()
		// The 15 minutes went by without a look that counted.
		if _, err := b.e.Service.DB.Exec(ctx, "insert into desk_trouble (workspace_id, kind, since, told_at, filing_at, issue) values ($1, 'FAILED', now(), now(), now(), '0')", b.id); err != nil {
			t.Fatal(err)
		}
		filed.filed = append(filed.filed, issue{title: "The desk of billing does not start"})
		for range 5 {
			look(time.Minute)
		}
		if len(open(filed)) != 1 || len(filed.filed) != 1 {
			t.Fatalf("%+v", filed)
		}
		b.comesUp()
		look(time.Second)
		look(time.Second)
		if l := open(filed); len(filed.filed) != 2 || len(l) != 1 || !strings.Contains(l[0], "again and again") {
			t.Fatalf("%+v", filed)
		}
	})
}

// The memory is kept for 15 minutes as ever while the desk fails again and again, and not for longer.
func TestADeskThatFailsAgainAndAgainKeepsItsMemoryFor15Minutes(t *testing.T) {
	b, filed, look := faulty(t)
	for i := range 3 {
		b.fails()
		if i < 2 {
			b.comesUp()
		}
	}
	w := slot(t, b.e)
	look(time.Second)
	for range 14 {
		look(time.Minute)
		if _, err := b.other.Start(ctx, w.ID); !lifecycle.IsNoSpace(err) {
			t.Fatalf("the worker took the memory of the desk: %v", err)
		}
	}
	if len(filed.filed) != 1 {
		t.Fatalf("%+v", filed)
	}
	look(2 * time.Minute)
	startedOnNodes2(t, b.e, w.ID)
}

// A desk that somebody stops, or closes, is not down through a fault any more.
func TestADeskThatNobodyWantsEndsItsFailure(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprint("closed ", closed), func(t *testing.T) {
			b, filed, look := faulty(t)
			for i := range 3 {
				b.fails()
				if i < 2 {
					b.comesUp()
				}
			}
			look(time.Second)
			set, want := "update agent_worktree set run_state = 'STOPPED' where workspace_id = $1", "The desk has not failed for an hour."
			if closed {
				set, want = "update workspace set status = 'ABANDONED' where id = $1", "The workspace of the desk is closed."
			}
			if _, err := b.e.Service.DB.Exec(ctx, set, b.id); err != nil {
				t.Fatal(err)
			}
			look(time.Second)
			if l := b.failures(); l[2].OverAt == nil {
				t.Fatalf("%+v", l)
			}
			if (filed.filed[0].resolved != "") != closed {
				t.Fatalf("%+v", filed)
			}
			look(61 * time.Minute)
			if len(filed.filed) != 1 || filed.filed[0].resolved != want {
				t.Fatalf("%+v", filed)
			}
		})
	}
}

// What is no fault of the desk is no failure, however often it happens.
func TestWhatIsNoFailureOfADesk(t *testing.T) {
	stopped := func(by string) func(*testing.T, faultyDesk) {
		return func(t *testing.T, b faultyDesk) {
			if err := b.e.Service.Stop(ctx, b.id, by); err != nil {
				t.Fatal(err)
			}
			b.exits()
		}
	}
	for name, happens := range map[string]func(*testing.T, faultyDesk){
		"a stop":    stopped("alice"),
		"a renewal": stopped("the renewal of a project workspace"),
		"a stop that the watch sees first": func(_ *testing.T, b faultyDesk) {
			b.set(func(c *nodescontrol.Container) { c.Wanted = "stopped" })
			b.exits()
			b.is(apigen.WorkspaceRuntimeStatusStopped)
		},
		"a maintenance": func(_ *testing.T, b faultyDesk) {
			b.set(func(c *nodescontrol.Container) { c.StoppedByMaintenance = true })
			b.exits()
			b.set(func(c *nodescontrol.Container) { c.StoppedByMaintenance = false })
			b.exits() // the container has not been started again yet
			b.is(apigen.WorkspaceRuntimeStatusStopped)
		},
		"a node that is away": func(_ *testing.T, b faultyDesk) {
			b.set(func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
			b.seen()
			b.exits()
			b.is(apigen.WorkspaceRuntimeStatusStopped)
		},
		"a node that is away during a start": func(_ *testing.T, b faultyDesk) {
			b.set(func(c *nodescontrol.Container) { c.Wanted = "stopped" })
			b.exits()
			b.starts()
			b.set(func(c *nodescontrol.Container) { c.State = nodescontrol.StateNodeAway })
			b.seen()
			b.e.Service.Provisioned(b.id, false, "the connection is gone")
			eventually(b.t, "FAILED", func() bool { return status(b.t, b.e, b.id) == apigen.WorkspaceRuntimeStatusFailed.String() })
		},
		"refused for memory": func(t *testing.T, b faultyDesk) {
			if err := b.e.Service.Stop(ctx, b.id, "alice"); err != nil {
				t.Fatal(err)
			}
			split(b.e, 100)
			if _, err := b.e.Service.Start(ctx, b.id); !lifecycle.IsNoSpace(err) {
				t.Fatal(err)
			}
			split(b.e, 8000)
		},
		"gone": func(_ *testing.T, b faultyDesk) {
			b.set(func(c *nodescontrol.Container) { c.State = nodescontrol.StateGone })
			b.seen()
			b.set(func(c *nodescontrol.Container) { c.Wanted = "stopped" })
			b.exits()
		},
		"unknown to nodes-control": func(_ *testing.T, b faultyDesk) {
			b.e.Nodes.Forget(row(b.t, b.e, b.id).ContainerID.String())
			b.seen()
			b.is(apigen.WorkspaceRuntimeStatusStopped)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _, _ := faulty(t)
			happens(t, b)
			if l := b.failures(); len(l) != 0 {
				t.Fatalf("%+v", l)
			}
			b.comesUp()
			b.exits()
			if l := b.failures(); len(l) != 1 { // that it would have been noted
				t.Fatalf("%+v", l)
			}
		})
	}
	t.Run("another workspace", func(t *testing.T) {
		b, _, _ := faulty(t)
		split(b.e, 20000)
		b.id = startedOnNodes(t, b.e).ID
		b.exits()
		b.is(apigen.WorkspaceRuntimeStatusStopped)
		if l := b.failures(); len(l) != 0 {
			t.Fatalf("%+v", l)
		}
	})
}

// The end of this service during a start leaves the start waiting, which is no failure.
func TestADeployDuringTheStartOfADeskIsNoFailure(t *testing.T) {
	b, _, _ := faulty(t)
	if err := b.e.Service.Stop(ctx, b.id, "alice"); err != nil {
		t.Fatal(err)
	}
	ended, end := context.WithCancel(ctx)
	b.other.SetBackground(ended)
	end()
	_, _ = b.other.Start(ctx, b.id)
	b.other.Wait()
	if l := b.failures(); len(l) != 0 || status(t, b.e, b.id) == apigen.WorkspaceRuntimeStatusFailed.String() {
		t.Fatalf("%s %+v", status(t, b.e, b.id), l)
	}
}

// A refused issue is asked for again, also when the desk has not failed for long since, and it says the real number.
func TestALateIssueCountsAllFailures(t *testing.T) {
	b, filed, look := faulty(t)
	filed.refuses = "Not today."
	for i := range 4 {
		b.fails()
		look(time.Second)
		if i < 3 {
			b.comesUp()
		}
	}
	look(3 * time.Hour)
	filed.refuses = ""
	look(3 * time.Minute)
	if len(filed.filed) != 1 || !strings.Contains(filed.filed[0].text, "failed 4 times within an hour") {
		t.Fatalf("%+v", filed)
	}
}

// The version before says that the desk runs without ending its failure: the next exit is one more, and a look ends it.
func TestAFailureThatTheVersionBeforeLeftOpen(t *testing.T) {
	b, _, look := faulty(t)
	reopened := func() {
		t.Helper()
		if _, err := b.e.Service.DB.Exec(ctx, "update desk_failure set over_at = null where id = (select max(id) from desk_failure)"); err != nil {
			t.Fatal(err)
		}
	}
	b.exits()
	b.comesUp()
	reopened()
	b.exits()
	if l := b.failures(); len(l) != 2 || l[0].OverAt == nil || l[1].OverAt != nil {
		t.Fatalf("%+v", l)
	}
	b.comesUp()
	reopened()
	look(time.Second)
	if l := b.failures(); len(l) != 2 || l[1].OverAt == nil {
		t.Fatalf("%+v", l)
	}
}

// meeting are issues for two looks at once: a request for one is answered when the other look is over, or asks for one too.
type meeting struct {
	mu         sync.Mutex
	filed      *issues
	asked      int
	both, over chan struct{}
}

func (m *meeting) OpenIssue(ctx context.Context, project, title, text string) (string, error) {
	m.mu.Lock()
	if m.asked++; m.asked == 2 {
		close(m.both)
	}
	m.mu.Unlock()
	select {
	case <-m.both:
	case <-m.over:
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filed.OpenIssue(ctx, project, title, text)
}

func (m *meeting) FindOpenIssue(ctx context.Context, title string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filed.FindOpenIssue(ctx, title)
}

func (m *meeting) ResolveIssue(ctx context.Context, id, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.filed.ResolveIssue(ctx, id, reason)
}

// Two processes that look at the same moment, and both see a trouble that nobody told of, give one WARN (told_at) and one issue (filing_at).
func TestTwoProcessesThatLookAtOnceTellOnce(t *testing.T) {
	b, filed, _ := faulty(t)
	out := logging(b.e)
	b.other.Log = b.e.Service.Log
	m := &meeting{filed: filed, both: make(chan struct{}), over: make(chan struct{})}
	b.e.Service.Issues, b.other.Issues = m, m
	for i := range 3 {
		if i > 0 {
			b.comesUp()
		}
		b.fails()
	}
	if _, err := b.e.Service.DB.Exec(ctx, "insert into desk_trouble (workspace_id, kind, since) select workspace_id, 'REPEATED', min(failed_at) from desk_failure group by 1"); err != nil {
		t.Fatal(err)
	}
	// Both have read the trouble when they wait for its row.
	held, err := b.e.Service.DB.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(ctx) }()
	if _, err := held.Exec(ctx, "select 1 from desk_trouble where kind = 'REPEATED' for update"); err != nil {
		t.Fatal(err)
	}
	var looks sync.WaitGroup
	var once sync.Once
	for _, s := range []*lifecycle.Service{b.e.Service, b.other} {
		looks.Go(func() {
			defer once.Do(func() { close(m.over) })
			s.TellOfDeskWaits(ctx)
		})
	}
	eventually(t, "both looks wait for the trouble", func() bool {
		var n int
		err := b.e.Service.DB.QueryRow(ctx, "select count(*) from pg_stat_activity where wait_event_type = 'Lock' and datname = current_database()").Scan(&n)
		return err == nil && n == 2
	})
	if err := held.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	looks.Wait()
	if n := strings.Count(out.String(), "a desk fails again and again"); n != 1 {
		t.Errorf("%d WARNs", n)
	}
	if m.asked != 1 || len(filed.filed) != 1 {
		t.Errorf("asked for %d issues: %+v", m.asked, filed.filed)
	}
}

// One process asks for the issue of the 15 minutes just while another one begins to tell that the desk fails again and again: whoever
// comes second sees the other.
func TestTwoProcessesTellOfADeskInOneWayOnly(t *testing.T) {
	for name, c := range map[string]struct {
		failures  int
		meanwhile string
		after     time.Duration
		repeated  int
	}{
		"again and again first": {1, "insert into desk_trouble (workspace_id, kind, since) values ($1, 'REPEATED', now())", 16 * time.Minute, 1},
		"the 15 minutes first":  {3, "update desk_trouble set filing_at = now() where workspace_id = $1 and kind = 'FAILED'", time.Minute, 0},
	} {
		t.Run(name, func(t *testing.T) {
			b, filed, look := faulty(t)
			b.fails()
			look(time.Second)
			for range c.failures - 1 { // no look yet
				b.comesUp()
				b.exits() // FAILED, the look would wait for the first process already when it notes that
			}
			if c.failures == 1 {
				look(14 * time.Minute)
			} else if _, err := b.e.Service.DB.Exec(ctx, "insert into desk_trouble (workspace_id, kind, since) values ($1, 'FAILED', now())", b.id); err != nil {
				t.Fatal(err)
			}
			first, err := b.e.Service.DB.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = first.Rollback(ctx) }()
			if _, err := store.New(first).LockWorkspace(ctx, b.id); err != nil {
				t.Fatal(err)
			}
			if _, err := first.Exec(ctx, c.meanwhile, b.id); err != nil {
				t.Fatal(err)
			}
			lifecycle.SetClock(b.other, func() time.Time { return time.Now().Add(c.after) })
			done := make(chan struct{})
			go func() { defer close(done); b.other.TellOfDeskWaits(ctx) }()
			eventually(t, "the second process waits for the first", func() bool {
				var n int
				err := b.e.Service.DB.QueryRow(ctx, "select count(*) from pg_stat_activity where wait_event_type = 'Lock' and datname = current_database()").Scan(&n)
				return err == nil && n > 0
			})
			if err := first.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			var n int
			if err := b.e.Service.DB.QueryRow(ctx, "select count(*) from desk_trouble where kind = 'REPEATED' and over_at is null").Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != c.repeated || len(filed.filed) != 0 {
				t.Fatalf("%d %+v", n, filed)
			}
		})
	}
}
