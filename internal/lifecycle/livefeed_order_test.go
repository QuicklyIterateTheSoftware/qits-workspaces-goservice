package lifecycle_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

// The process that asked for the lease ends before it is granted; the new one hears GRANTED and RUNNING
// between two of its reconciles. How: "live" is qits-system after this change, "events" before it.
func TestAStartWhoseProcessEnds(t *testing.T) {
	for _, how := range []string{"events", "live"} {
		t.Run(how, func(t *testing.T) {
			e := lt.New(t, "")
			e.System.Live(true)
			other := otherProcess(t, e)
			other.ReconcileLeases(ctx) // before the start
			w, l := asks(t, e)
			// e.Service is gone from here on: nothing is given to it.
			was := e.Service
			e.Service = other
			follow(t, other)
			followed(t, e, 1)
			for _, state := range []leases.LeaseState{leases.StateGranted, leases.StateRunning} {
				tells(e, l.ID, state, onTarget)
				if how == "events" {
					says(t, e, l.ID, state)
				}
				time.Sleep(50 * time.Millisecond)
			}
			other.ReconcileLeases(ctx)
			t.Logf("after the reconcile, with no daemon ever: %s, events %v", status(t, e, w.ID), e.Names())
			connect(e, other, w.ID)
			other.Provisioned(w.ID, false, "clone failed")
			time.Sleep(500 * time.Millisecond)
			got := row(t, e, w.ID)
			t.Logf("after the checkout failed: %s %s, events %v", got.RuntimeStatus, str(got.RuntimeError), e.Names())
			if got.RuntimeStatus != "FAILED" {
				t.Errorf("a workspace with no checkout is %s", got.RuntimeStatus)
			}
			e.Service = was
		})
	}
}

// flakyDB fails the next commits.
type flakyDB struct {
	lifecycle.DB
	fail atomic.Int32
}
type flakyTx struct {
	pgx.Tx
	db      *flakyDB
	updates bool
}

func (d *flakyDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	return &flakyTx{Tx: tx, db: d}, err
}
func (x *flakyTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return x.Tx.QueryRow(ctx, sql, args...)
}
func (x *flakyTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return x.Tx.Exec(ctx, sql, args...)
}
func (x *flakyTx) Commit(ctx context.Context) error {
	if x.db.fail.Add(-1) >= 0 {
		x.Tx.Rollback(ctx)
		return errors.New("the database went away")
	}
	return x.Tx.Commit(ctx)
}

// One commit fails while RUNNING is applied.
func TestACommitThatFailsAtRunning(t *testing.T) {
	for _, how := range []string{"live", "reconcile"} {
		t.Run(how, func(t *testing.T) {
			e := lt.New(t, "")
			e.System.Live(true)
			if how == "live" {
				follow(t, e.Service)
				followed(t, e, 1)
			}
			w, l := asks(t, e)
			db := &flakyDB{DB: e.Service.DB}
			e.Service.DB = db
			db.fail.Store(1)
			if how == "live" {
				tells(e, l.ID, leases.StateRunning, onTarget)
				eventually(t, "the failed commit", func() bool { return db.fail.Load() < 1 })
				time.Sleep(100 * time.Millisecond)
			} else {
				e.System.Set(l.ID, leases.StateRunning, onTarget)
				e.Service.ReconcileLeases(ctx)
			}
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			for range 5 {
				e.Service.ReconcileLeases(ctx)
				time.Sleep(50 * time.Millisecond)
			}
			slots, waits, _ := lifecycle.Kept(e.Service)
			if got := status(t, e, w.ID); got != "RUNNING" {
				t.Errorf("%s after five reconciles; slots %d waits %d", got, slots, waits)
			}
		})
	}
}

// Any order of the stream, the events and the reconciles of two processes ends right.
func TestAnyOrder(t *testing.T) {
	rank := map[string]int{"QUEUED": 0, "PROVISIONING": 1, "RUNNING": 2, "STOPPED": 3, "FAILED": 3}
	for seed := range uint64(25) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 7))
			e := lt.New(t, "")
			e.System.Live(true)
			other := otherProcess(t, e)
			for _, s := range []*lifecycle.Service{e.Service, other} {
				lifecycle.SetOutcomeAfter(s, time.Duration(r.IntN(30))*time.Millisecond)
				if r.IntN(2) == 0 {
					lifecycle.SetClock(s, func() time.Time { return time.Now().Add(lifecycle.Overlap + time.Minute) })
				}
				follow(t, s)
			}
			followed(t, e, 2)
			w, l := asks(t, e)
			path := []leases.LeaseState{leases.StateQueued, leases.StateGranted, leases.StateRunning}
			end := []leases.LeaseState{leases.StateExited, leases.StateFailed, leases.StateEnded}[r.IntN(3)]
			path = append(path, end, leases.StateEnded)
			last := 0
			look := func() {
				got := status(t, e, w.ID)
				if rank[got] < last {
					t.Fatalf("turned back to %s", got)
				}
				last = rank[got]
			}
			at := 0
			for step := range 40 {
				if step%8 == 7 && at < len(path)-1 {
					at++
					e.System.Set(l.ID, path[at], onTarget)
				}
				if at == 2 && step%8 == 3 && r.IntN(3) > 0 {
					connect(e, e.Service, w.ID)
					e.Service.Provisioned(w.ID, true, "")
				}
				some := path[r.IntN(at+1)] // late, or now
				switch r.IntN(5) {
				case 0, 1:
					says(t, e, l.ID, some)
				case 2, 3:
					told := e.System.Lease(l.ID)
					told.State = some
					e.System.Tell(told)
				default:
					s := []*lifecycle.Service{e.Service, other}[r.IntN(2)]
					s.ReconcileLeases(ctx)
				}
				look()
			}
			for at < len(path)-1 {
				at++
				e.System.Set(l.ID, path[at], onTarget)
			}
			eventually(t, "the end", func() bool {
				look()
				e.Service.ReconcileLeases(ctx)
				return row(t, e, w.ID).LeaseID == nil
			})
			time.Sleep(50 * time.Millisecond)
			look()
			names := e.Names()
			if last != 3 || count(names, "WorkspaceStarted") > 1 || count(names, "WorkspaceStopped")+count(names, "WorkspaceFailed") != 1 {
				t.Errorf("%s, events %v", status(t, e, w.ID), names)
			}
		})
	}
}

// The workspace has a new lease while the outcome of the old one still waits.
func TestAnOldOutcomeAfterANewStart(t *testing.T) {
	for _, state := range []leases.LeaseState{leases.StateExited, leases.StateFailed, leases.StateEnded} {
		t.Run(string(state), func(t *testing.T) {
			e := lt.New(t, "")
			e.System.Live(true)
			lifecycle.SetOutcomeAfter(e.Service, time.Second)
			follow(t, e.Service)
			followed(t, e, 1)
			w, old := started(t, e)
			tells(e, old.ID, state)
			says(t, e, old.ID, state)
			if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			l := e.System.Last()
			if l.ID == old.ID {
				t.Fatal("no new lease")
			}
			tells(e, l.ID, leases.StateRunning, onTarget)
			connect(e, e.Service, w.ID)
			e.Service.Provisioned(w.ID, true, "")
			becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			for end := time.Now().Add(1500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				isStatus(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
			}
			if got := row(t, e, w.ID); got.LeaseID.String() != l.ID || got.CommissionedTokenID == nil {
				t.Errorf("lease %v token %v", got.LeaseID, got.CommissionedTokenID)
			}
		})
	}
}

// After one failed commit at RUNNING, a stop and a new start do not help either.
func TestAStuckWaitOutlivesAStop(t *testing.T) {
	e := lt.New(t, "")
	w, l := asks(t, e)
	db := &flakyDB{DB: e.Service.DB}
	e.Service.DB = db
	e.System.Set(l.ID, leases.StateRunning, onTarget)
	db.fail.Store(1)
	e.Service.ReconcileLeases(ctx)
	if err := e.Service.Stop(ctx, w.ID, "a person"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.Start(ctx, w.ID); err != nil {
		t.Fatal(err)
	}
	e.System.Set(e.System.Last().ID, leases.StateRunning, onTarget)
	connect(e, e.Service, w.ID)
	e.Service.Provisioned(w.ID, true, "")
	for range 5 {
		e.Service.ReconcileLeases(ctx)
		time.Sleep(50 * time.Millisecond)
	}
	if got := status(t, e, w.ID); got != "RUNNING" {
		t.Errorf("%s", got)
	}
}

// Both processes live, the daemon is connected to the one that asked and its checkout takes longer than the
// connect limit. What the reconcile of the other one does, whether it saw GRANTED or not.
func TestTheOthersReconcileDuringACheckout(t *testing.T) {
	for _, sawGranted := range []bool{false, true} {
		for _, long := range []bool{false, true} { // the other process has run for longer than a deploy takes
			t.Run(fmt.Sprintf("saw GRANTED %v, long %v", sawGranted, long), func(t *testing.T) {
				e := lateEnv(t)
				e.System.Live(true)
				other := otherProcess(t, e)
				if long {
					lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap + time.Minute) })
				}
				follow(t, e.Service)
				follow(t, other)
				followed(t, e, 2)
				w, l := asks(t, e)
				tells(e, l.ID, leases.StateGranted, onTarget)
				becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusProvisioning)
				if sawGranted {
					other.ReconcileLeases(ctx)
				}
				connect(e, e.Service, w.ID)
				tells(e, l.ID, leases.StateRunning)
				time.Sleep(100 * time.Millisecond)
				other.ReconcileLeases(ctx)
				staysProvisioning(t, e, w.ID, 700*time.Millisecond)
				e.Service.Provisioned(w.ID, true, "")
				becomes(t, e, w.ID, apigen.WorkspaceRuntimeStatusRunning)
				nothingWaits(t, e)
				other.ReconcileLeases(ctx)
				keepsNothing(t, other)
				if names := e.Names(); count(names, "WorkspaceStarted") != 1 || slices.Contains(names, "WorkspaceFailed") {
					t.Errorf("events: %v", names)
				}
			})
		}
	}
}

// A process that is new leaves a lease alone that waited long: the old process may still wait for its daemon.
func TestANewProcessLeavesAnOldLeaseAlone(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	w, l := asks(t, e)
	other := otherProcess(t, e)
	follow(t, other)
	followed(t, e, 1)
	tells(e, l.ID, leases.StateGranted, onTarget, func(l *leases.Lease) { l.RequestedAt = time.Now().Add(-time.Hour) })
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued)
}

// An old process leaves a young lease alone, which the new one asked for.
func TestAnOldProcessLeavesAYoungLeaseAlone(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	w, l := asks(t, e)
	other := otherProcess(t, e)
	lifecycle.SetClock(other, func() time.Time { return time.Now().Add(lifecycle.Overlap + time.Minute) })
	follow(t, other)
	followed(t, e, 1)
	tells(e, l.ID, leases.StateGranted, onTarget, func(l *leases.Lease) { l.RequestedAt = time.Now().Add(2 * time.Minute) })
	staysFor(t, e, w.ID, apigen.WorkspaceRuntimeStatusQueued)
}

// As TestAStartWhoseProcessEnds, but the daemon said its good result to the new process before the reconcile
// saw RUNNING. A fix that only waits for the daemon there waits for a result that was said already.
func TestADaemonThatWasFasterThanTheReconcile(t *testing.T) {
	e := lt.New(t, "")
	e.System.Live(true)
	other := otherProcess(t, e)
	other.Settings.ProvisionTimeout = 500 * time.Millisecond
	w, l := asks(t, e)
	was := e.Service
	e.Service = other
	defer func() { e.Service = was }()
	other.Registry = e.Daemons
	follow(t, other)
	followed(t, e, 1)
	tells(e, l.ID, leases.StateGranted, onTarget)
	tells(e, l.ID, leases.StateRunning, onTarget)
	time.Sleep(50 * time.Millisecond)
	connect(e, other, w.ID)
	other.Provisioned(w.ID, true, "")
	time.Sleep(50 * time.Millisecond)
	other.ReconcileLeases(ctx)
	time.Sleep(900 * time.Millisecond)
	if got := row(t, e, w.ID); got.RuntimeStatus != "RUNNING" {
		t.Errorf("%s: %s", got.RuntimeStatus, str(got.RuntimeError))
	}
}
