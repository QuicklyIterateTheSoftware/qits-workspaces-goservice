package lifecycle_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The states of a lease come over qits-system's live stream (qits-5566). No test here runs the lease
// reconcile after the start, so what moves a row is the stream, or the event it names.

// follow lets s follow the leases until the test ends, or until the answer is called.
func follow(t *testing.T, s *lifecycle.Service) (stop func()) {
	t.Helper()
	following, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { lifecycle.FollowLeases(following, s); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func followed(t *testing.T, e *lt.Env, by int) {
	t.Helper()
	eventually(t, "the leases are followed", func() bool { return e.System.Followers() == by })
}

// asks starts a slot: its lease is QUEUED.
func asks(t *testing.T, e *lt.Env) (store.Workspace, leases.Lease) {
	t.Helper()
	w := slot(t, e)
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	return isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued), e.System.Last()
}

// tells changes the lease and tells it on the stream.
func tells(e *lt.Env, id string, state leases.LeaseState, change ...func(*leases.Lease)) {
	e.System.Tell(e.System.Set(id, state, change...))
}

// says hands the durable listener the event of a lease's state.
func says(t *testing.T, e *lt.Env, id string, state leases.LeaseState) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"leaseId": id, "ownerApp": lifecycle.OwnerApp, "ownerRef": "x",
		"slotType": "WORKSPACE", "targetId": e.System.Lease(id).TargetID, "state": state})
	for _, l := range e.Service.Listeners() {
		if l.ConsumerID == lifecycle.LeaseListenerID {
			if err := l.Handle(ctx, nil, eventstream.Frame{ID: uuid.NewString(), Name: "TargetLeaseChanged", Payload: string(raw), OccurredAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func onTarget(l *leases.Lease) { l.TargetID = "00000000-0000-4000-8000-0000000000b1" }

// staysFor: the row keeps its state for a while.
func staysFor(t *testing.T, e *lt.Env, id int64, want apigen.WorkspaceRuntimeStatus) {
	t.Helper()
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		isStatus(t, e, id, want)
	}
}

func TestAWorkspaceStartsOnTheLiveStreamAlone(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	running, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.Service.Run(running); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	followed(t, e, 1)
	if q := e.System.LiveQuery(); q != "slotType=WORKSPACE" {
		t.Errorf("asked for %q", q)
	}
	w, l := asks(t, e)
	asked := time.Now()
	tells(e, l.ID, leases.StateGranted, onTarget)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	tells(e, l.ID, leases.StateRunning)
	eventually(t, "the start waits for the daemon", func() bool { _, waits, _ := lifecycle.Kept(e.Service); return waits == 1 })
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if took := time.Since(asked); took > 10*time.Second {
		t.Errorf("the start took %s: that was the reconcile", took)
	}
	if n := count(e.Names(), "WorkspaceStarted"); n != 1 {
		t.Errorf("%d WorkspaceStarted: %v", n, e.Names())
	}
}

// A state that comes twice, from the stream and as an event, and one that comes late change nothing.
func TestALateLeaseStateTurnsNothingBack(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetOutcomeAfter(e.Service, 0)
	e.System.Live(true)
	follow(t, e.Service)
	followed(t, e, 1)
	w, l := asks(t, e)
	tells(e, l.ID, leases.StateRunning, onTarget) // GRANTED was left out
	eventually(t, "the start waits for the daemon", func() bool { _, waits, _ := lifecycle.Kept(e.Service); return waits == 1 })
	for _, late := range []leases.LeaseState{leases.StateQueued, leases.StateGranted, leases.StateRunning} {
		says(t, e, l.ID, late)
	}
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
	for _, late := range []leases.LeaseState{leases.StateQueued, leases.StateGranted, leases.StateRunning} {
		says(t, e, l.ID, late)
		tells(e, l.ID, late)
	}
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)

	exited := func(l *leases.Lease) { code := 3; l.ExitCode = &code }
	says(t, e, l.ID, leases.StateExited)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped)
	tells(e, l.ID, leases.StateExited, exited)
	for _, late := range []leases.LeaseState{leases.StateGranted, leases.StateRunning} {
		says(t, e, l.ID, late)
		tells(e, l.ID, late)
	}
	tells(e, l.ID, leases.StateEnded)
	eventually(t, "the row names no lease", func() bool { return row(t, e, w.ID).LeaseID == nil })
	says(t, e, l.ID, leases.StateRunning)
	says(t, e, l.ID, leases.StateEnded)
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped)
	names := e.Names()
	if count(names, "WorkspaceStarted") != 1 || count(names, "WorkspaceStopped") != 1 || slices.Contains(names, "WorkspaceFailed") {
		t.Errorf("events: %v", names)
	}
}

// An end that no stream and no event told is found once the stream is back.
func TestAnEndMissedWhileTheStreamWasAway(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetOutcomeAfter(e.Service, 0)
	w, l := started(t, e)
	e.System.Live(true)
	follow(t, e.Service)
	followed(t, e, 1)
	e.System.Live(false)
	e.System.Set(l.ID, leases.StateEnded)
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	e.System.Live(true)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped)
}

// The end came while this service was down: the stream never names the lease, the rows do.
func TestAnEndMissedOverARestart(t *testing.T) {
	e := lt.New(t, "")
	w, l := started(t, e)
	e.System.Set(l.ID, leases.StateEnded)
	e.System.Live(true)
	other := otherProcess(t, e)
	lifecycle.SetOutcomeAfter(other, 0)
	follow(t, other)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped)
	if got := row(t, e, w.ID); got.LeaseID != nil || got.CommissionedTokenID != nil {
		t.Errorf("the row keeps its lease %v or its token", got.LeaseID)
	}
}

// qits-system does not know the ad-hoc leases, which says nothing about them.
func TestAnAdhocWorkspaceIsNotEndedByTheStream(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetOutcomeAfter(e.Service, 0)
	w, _ := runningHere(t, e)
	other, l := started(t, e)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	before := row(t, e, w.ID)
	e.System.Set(l.ID, leases.StateEnded)
	e.System.Live(true)
	follow(t, e.Service)
	becomes(t, e, other.ID, apigen.WorkspaceRuntimeStatusStopped) // so the ends were read
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if got := row(t, e, w.ID); got.LeaseID == nil || *got.LeaseID != *before.LeaseID {
		t.Errorf("the ad-hoc workspace lost its lease: %v", got.LeaseID)
	}
}

// An older qits-system has no stream: the events move the workspace, as before.
func TestAnOlderQitsSystemHasNoLiveStream(t *testing.T) {
	e := lt.New(t, "")
	log := logging(e)
	follow(t, e.Service)
	eventually(t, "the client says so", func() bool { return strings.Contains(log.String(), "no live stream yet") })
	w, l := asks(t, e)
	e.System.Set(l.ID, leases.StateRunning, onTarget)
	says(t, e, l.ID, leases.StateGranted)
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	says(t, e, l.ID, leases.StateRunning)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if out := log.String(); strings.Contains(out, "level=ERROR") || strings.Contains(out, "level=WARN") {
		t.Errorf("logged: %s", out)
	}
}

// During a deploy both processes hear every state. The one that did not ask for the lease has no daemon to
// wait for: it would write the row FAILED while the checkout still runs at the other one.
func TestTheOtherProcessLeavesAStartAlone(t *testing.T) {
	e := lateEnv(t) // the daemon has 300ms to connect
	e.System.Live(true)
	other := otherProcess(t, e)
	follow(t, e.Service)
	follow(t, other)
	followed(t, e, 2)
	w, l := asks(t, e)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: w.ID, ConnectedAt: time.Now()})
	tells(e, l.ID, leases.StateGranted, onTarget)
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	tells(e, l.ID, leases.StateRunning)
	staysProvisioning(t, e, w.ID, 700*time.Millisecond)
	keepsNothing(t, other)
	e.Service.DaemonConnected(w.ID, daemonVersion)
	e.Service.Provisioned(w.ID, true, "")
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	nothingWaits(t, e)
	if names := e.Names(); count(names, "WorkspaceStarted") != 1 || slices.Contains(names, "WorkspaceFailed") {
		t.Errorf("events: %v", names)
	}
}

// A lease that waited in the queue over a restart is followed by the process that is left.
func TestALeaseOfAProcessThatIsGoneIsFollowed(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	w, l := asks(t, e)
	other := otherProcess(t, e)
	follow(t, other)
	followed(t, e, 1)
	tells(e, l.ID, leases.StateGranted, onTarget)
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued) // the other may live yet: for the reconcile
	lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap + time.Minute) })
	tells(e, l.ID, leases.StateGranted, func(l *leases.Lease) { l.Detail = "pulling the image" }) // the same row is not sent twice
	becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
	tells(e, l.ID, leases.StateRunning)
	waitsToo(t, other)
}

// The stream tells an end before the stop that asked for it is written: the stop still says who it was,
// or the agents would take it for a crash and start the workspace again.
func TestAStopIsNotOvertakenByItsLiveEnd(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	follow(t, e.Service)
	followed(t, e, 1)
	w, l := asks(t, e)
	ended := l
	ended.State = leases.StateEnded
	e.System.Tell(ended)
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued)
	if err := e.Service.Stop(ctx, w.ID, "a person"); err != nil {
		t.Fatal(err)
	}
	isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusStopped)
	e.Agents.Read(func(a *lt.Agents) {
		if len(a.Stopped) != 1 || !strings.Contains(a.Stopped[0], " a person: ") {
			t.Errorf("the agents heard %q", a.Stopped)
		}
	})
}

// Each connection repeats every live lease: what is known already is not written again, nor warned of.
func TestAStreamThatBreaksOftenCostsLittle(t *testing.T) {
	e := lt.New(t, "")
	log := logging(e)
	w, l := started(t, e)
	e.System.Live(true)
	lifecycle.SetClock(e.Service, func() time.Time { return time.Now().Add(lifecycle.Overlap + time.Minute) })
	follow(t, e.Service)
	version := func() (v string) {
		t.Helper()
		if err := e.Service.DB.QueryRow(ctx, "select xmin::text from workspace where id = $1", w.ID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()
	eventually(t, "the lease is applied once", func() bool { return version() != before })
	before = version()
	for range 2 {
		e.System.Live(false)
		e.System.Live(true)
		followed(t, e, 1)
	}
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
	if version() != before {
		t.Error("the row was written again")
	}
	kills := int64(1)
	tells(e, l.ID, leases.StateRunning, func(l *leases.Lease) { l.OOMKills = &kills })
	eventually(t, "a change is applied", func() bool { got := row(t, e, w.ID).OomKills; return got != nil && *got == 1 })
	if out := log.String(); strings.Contains(out, "level=WARN") || strings.Contains(out, "level=ERROR") {
		t.Errorf("logged: %s", out)
	}
}
