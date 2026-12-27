package lifecycle_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Two starts of one workspace at once (qits-5219).

// logged is what the service logs, for the level a start ends with.
type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(p) }

func (l *logged) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func logging(e *lt.Env) *logged {
	l := &logged{}
	e.Service.Log = slog.New(slog.NewTextHandler(l, nil))
	return l
}

func quiet(t *testing.T, e *lt.Env, l *logged) {
	t.Helper()
	if out := l.String(); strings.Contains(out, "level=ERROR") || !strings.Contains(out, "level=INFO") {
		t.Errorf("logged: %s", out)
	}
	if slices.Contains(e.Names(), "WorkspaceFailed") {
		t.Errorf("events: %v", e.Names())
	}
}

// comesUp runs the row's lease until the row is RUNNING.
func comesUp(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	got := row(t, e, id)
	if got.LeaseID == nil {
		t.Fatalf("no lease: %+v %s", got, str(got.RuntimeError))
	}
	e.System.Set(got.LeaseID.String(), leases.StateRunning, func(l *leases.Lease) { l.TargetID = uuid.NewString() })
	e.Service.ReconcileLeases(ctx)
	e.Daemons.Connect(lifecycle.DaemonInfo{RowID: id, ConnectedAt: time.Now()})
	e.Service.DaemonConnected(id, daemonVersion)
	e.Service.Provisioned(id, true, "")
	eventually(t, "RUNNING", func() bool { return row(t, e, id).RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() })
}

// The winner holds its token and has no lease yet when the loser comes.
func TestAStartLosesToATokenAndLeavesTheRow(t *testing.T) {
	for name, idp := range map[string]error{"minted": nil, "not minted": errors.New("qits-idp answered 503")} {
		t.Run(name, func(t *testing.T) {
			e := lt.New(t, "")
			w, log := slot(t, e), logging(e)
			stored, goOn, won := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
				close(stored)
				<-goOn
				return lifecycle.AgentConfigurationResult{Raw: agentConfig}, nil
			})
			e.Tokens.OnCommission = func() {
				go func() { _, err := e.Service.Start(ctx, w.ID); won <- err }()
				<-stored
				e.Tokens.Fail = idp
			}
			id, err := e.Service.Start(ctx, w.ID)
			got, minted := row(t, e, w.ID), e.Tokens.Minted
			close(goOn)
			if err != nil || id == "" {
				t.Errorf("the loser: %q %v", id, err)
			}
			if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil ||
				str(got.CommissionedTokenID) != minted[0].ID {
				t.Errorf("the row: %+v %s", got, str(got.RuntimeError))
			}
			if deleted := e.Tokens.DeletedIDs(); slices.Contains(deleted, minted[0].ID) || idp == nil && !slices.Contains(deleted, minted[1].ID) {
				t.Errorf("deleted %v of %v", deleted, minted)
			}
			if p, ok := e.Service.Processes.Find(id); !ok {
				t.Error("no process")
			} else if done, ok := p.Done(); !done || !ok {
				t.Errorf("the loser's process: done %v, ok %v", done, ok)
			}
			if err := <-won; err != nil {
				t.Fatal(err)
			}
			comesUp(t, e, w.ID)
			quiet(t, e, log)
		})
	}
}

// The winner has its lease already: FAILED written now would stay, since a
// lease moves no FAILED row.
func TestAStartLosesToALeaseAndLeavesTheRow(t *testing.T) {
	for name, idp := range map[string]error{"minted": nil, "not minted": errors.New("qits-idp answered 503")} {
		t.Run(name, func(t *testing.T) {
			e := lt.New(t, "")
			w, log := slot(t, e), logging(e)
			var winner string
			var before store.Workspace
			e.Tokens.OnCommission = func() {
				winner, _ = e.Service.Start(ctx, w.ID)
				before = row(t, e, w.ID)
				e.Tokens.Fail = idp
			}
			id, err := e.Service.Start(ctx, w.ID)
			if err != nil || id == "" || id != winner {
				t.Errorf("the loser answers %q %v, the winner %q", id, err, winner)
			}
			if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() ||
				str(got.RuntimeError) != str(before.RuntimeError) || *got.LeaseID != *before.LeaseID || str(got.CommissionedTokenID) != str(before.CommissionedTokenID) {
				t.Errorf("the row: %+v %s", got, str(got.RuntimeError))
			}
			comesUp(t, e, w.ID)
			quiet(t, e, log)
		})
	}
}

// A workspace closed while it starts is not found, and nothing failed.
func TestAWorkspaceClosedWhileItStarts(t *testing.T) {
	for name, idp := range map[string]error{"minted": nil, "not minted": errors.New("qits-idp answered 503")} {
		t.Run(name, func(t *testing.T) {
			e := lt.New(t, "")
			w, log := slot(t, e), logging(e)
			e.Tokens.OnCommission = func() {
				if err := e.Service.Discard(ctx, w.ID, ""); err != nil {
					t.Error(err)
				}
				e.Tokens.Fail = idp
			}
			_, err := e.Service.Start(ctx, w.ID)
			refusal(t, err, 404, "")
			got := row(t, e, w.ID)
			if got.Status != apigen.WorkspaceStatusAbandoned.String() || got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
				got.RuntimeError != nil || got.CommissionedTokenID != nil || len(created(e)) != 0 {
				t.Errorf("the row: %+v %s", got, str(got.RuntimeError))
			}
			quiet(t, e, log)
		})
	}
}

// The loser has gone, trusting in the winner, which then gets no lease: the
// row says why, FAILED only for a refusal that stays.
func TestAWinnerThatFailsSaysWhy(t *testing.T) {
	for status, want := range map[int]struct{ runtime, why string }{
		403: {apigen.WorkspaceRuntimeStatusFailed.String(), "TARGET_REFUSED: no"},
		503: {apigen.WorkspaceRuntimeStatusStopped.String(), "TARGET_UNAVAILABLE: no"},
	} {
		e := lt.New(t, "")
		w := slot(t, e)
		e.System.RefuseCreate = &lt.Refusal{Status: status, Code: "NO", Message: "no"}
		e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
			// The loser: its decommission is behind it, so it finds the winner's token.
			token := str(row(t, e, w.ID).CommissionedTokenID)
			if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = null where id = $1", w.ID); err != nil {
				t.Error(err)
			}
			e.Tokens.OnCommission = func() {
				if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = $2 where id = $1", w.ID, token); err != nil {
					t.Error(err)
				}
			}
			if _, err := e.Service.Start(ctx, w.ID); err != nil {
				t.Error(err)
			}
			return lifecycle.AgentConfigurationResult{Raw: agentConfig}, nil
		})
		_, _ = e.Service.Start(ctx, w.ID)
		if got := row(t, e, w.ID); got.RuntimeStatus != want.runtime || str(got.RuntimeError) != want.why || got.CommissionedTokenID != nil {
			t.Errorf("%d: %+v %s", status, got, str(got.RuntimeError))
		}
	}
}

// A start whose caller goes away is no failure of the workspace, and it leaves
// a reason and no token.
func TestAStartCutShortSaysWhy(t *testing.T) {
	e := lt.New(t, "")
	w := slot(t, e)
	cut, cancel := context.WithCancel(ctx)
	e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
		cancel()
		return lifecycle.AgentConfigurationResult{Raw: agentConfig}, nil
	})
	_, err := e.Service.Start(cut, w.ID)
	refusal(t, err, 409, "TARGET_UNAVAILABLE")
	if got := row(t, e, w.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() ||
		!strings.HasPrefix(str(got.RuntimeError), "TARGET_UNAVAILABLE: ") || got.CommissionedTokenID != nil {
		t.Fatalf("the row: %+v %s", got, str(got.RuntimeError))
	}
}

// A start died with the service between its token and its lease: the next
// start takes its token off and works; with no next one the row says so.
func TestADeadStartIsFound(t *testing.T) {
	e := lt.New(t, "")
	now := time.Now()
	lifecycle.SetClock(e.Service, func() time.Time { return now })
	dead := func(token string) store.Workspace {
		w := slot(t, e)
		if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = $2 where id = $1", w.ID, token); err != nil {
			t.Fatal(err)
		}
		return w
	}
	restarted, left, moving := dead("dead-1"), dead("dead-2"), dead("dead-3")
	if _, err := e.Service.Start(ctx, restarted.ID); err != nil {
		t.Fatal(err)
	}
	if got := row(t, e, restarted.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || got.LeaseID == nil ||
		!slices.Contains(e.Tokens.DeletedIDs(), "dead-1") {
		t.Fatalf("started again: %+v %s", got, str(got.RuntimeError))
	}
	e.Service.ReconcileLeases(ctx)
	now = now.Add(4 * time.Minute)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, left.ID); got.RuntimeError != nil || str(got.CommissionedTokenID) != "dead-2" {
		t.Fatalf("before the grace: %+v", got)
	}
	// Another start's token is not the one seen first.
	if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = 'alive' where id = $1", moving.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(61 * time.Second)
	e.Service.ReconcileLeases(ctx)
	if got := row(t, e, left.ID); got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.CommissionedTokenID != nil ||
		!strings.HasPrefix(str(got.RuntimeError), "WORKSPACE_START_LOST: ") || !slices.Contains(e.Tokens.DeletedIDs(), "dead-2") {
		t.Fatalf("after the grace: %+v %s", got, str(got.RuntimeError))
	}
	if got := row(t, e, moving.ID); got.RuntimeError != nil || str(got.CommissionedTokenID) != "alive" {
		t.Fatalf("a start under way: %+v %s", got, str(got.RuntimeError))
	}
	if got := row(t, e, restarted.ID); got.LeaseID == nil || got.CommissionedTokenID == nil {
		t.Fatalf("a workspace with a lease: %+v", got)
	}
	if e.Agents.Kicks == 0 {
		t.Error("the agents were not told")
	}
}

// Many starts and recreates at once end in one lease, the row's.
func TestStartsAtOnceEndInOneLease(t *testing.T) {
	e := lt.New(t, "")
	lifecycle.SetPause(e.Service, 5*time.Millisecond)
	log := logging(e)
	for range 10 {
		w := slot(t, e)
		var all sync.WaitGroup
		for range 4 {
			all.Go(func() {
				if _, err := e.Service.Start(ctx, w.ID); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		got := row(t, e, w.ID)
		if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusQueued.String() || got.LeaseID == nil || got.CommissionedToken == nil {
			t.Fatalf("the row: %+v %s", got, str(got.RuntimeError))
		}
		l := e.System.Lease(got.LeaseID.String())
		if l.State != leases.StateQueued || l.Spec.Env["QITS_TOKEN"] != *got.CommissionedToken || slices.Contains(e.Tokens.DeletedIDs(), *got.CommissionedTokenID) {
			t.Fatalf("the lease is %s and its token is not the row's", l.State)
		}
	}
	quiet(t, e, log)
}
