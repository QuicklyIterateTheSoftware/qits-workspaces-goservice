package lifecycle_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Which rows, as the real code leaves them, are down by a failure (qits-5949).
func TestWhichRowsAreDownByAFailure(t *testing.T) {
	onNas := func(t *testing.T) *lt.Env {
		e := lt.New(t, "")
		e.WithNodes(t)
		e.PlaceOn(t, lt.NodeNas)
		return e
	}
	leased := func(t *testing.T) *lt.Env { return lt.New(t, "") }
	start := func(t *testing.T, e *lt.Env) store.Workspace {
		w := slot(t, e)
		_, _ = e.Service.Start(ctx, w.ID)
		return w
	}
	stop := func(t *testing.T, e *lt.Env, w store.Workspace) {
		t.Helper()
		if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		env    func(t *testing.T) *lt.Env
		do     func(t *testing.T, e *lt.Env) store.Workspace
		status apigen.WorkspaceRuntimeStatus
		why    string
		down   bool
	}{
		"no token": {env: leased, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.Tokens.Fail = errors.New("qits-idp answered 503")
			return start(t, e)
		}, status: apigen.WorkspaceRuntimeStatusFailed, why: "WORKSPACE_TOKEN_UNAVAILABLE", down: true},
		"no room": {env: onNas, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.Nodes.NoSpace[lt.NodeNas] = 100
			return start(t, e)
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "no space available", down: true},
		"nodes-control away": {env: onNas, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.Nodes.Snapshot(func(n *lt.NodesControl) { n.Away = true })
			return start(t, e)
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "NODES_CONTROL_UNAVAILABLE", down: true},
		"qits-system away": {env: leased, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.System.RefuseCreate = &lt.Refusal{Status: 503, Code: "NO", Message: "no"}
			return start(t, e)
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "TARGET_UNAVAILABLE", down: true},
		"a start that was lost": {env: leased, do: func(t *testing.T, e *lt.Env) store.Workspace {
			now := time.Now()
			lifecycle.SetClock(e.Service, func() time.Time { return now })
			w := slot(t, e)
			if _, err := e.Service.DB.Exec(ctx, "update workspace set commissioned_token_id = 'dead' where id = $1", w.ID); err != nil {
				t.Fatal(err)
			}
			e.Service.ReconcileLeases(ctx)
			now = now.Add(6 * time.Minute)
			e.Service.ReconcileLeases(ctx)
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "WORKSPACE_START_LOST", down: true},
		"a container that nodes-control has lost": {env: onNas, do: func(t *testing.T, e *lt.Env) store.Workspace {
			w := start(t, e)
			e.Nodes.Forget(row(t, e, w.ID).ContainerID.String())
			e.Service.ReconcileContainers(ctx)
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "nodes-control does not know the container", down: true},
		"stopped by a person": {env: onNas, do: func(t *testing.T, e *lt.Env) store.Workspace {
			w := start(t, e)
			stop(t, e, w)
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped},
		"stopped by a person after a start on leases failed": {env: leased, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.System.RefuseCreate = &lt.Refusal{Status: 503, Code: "NO", Message: "no"}
			w := start(t, e)
			stop(t, e, w)
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped},
		"stopped by a person after no room": {env: onNas, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.Nodes.NoSpace[lt.NodeNas] = 100
			w := start(t, e)
			stop(t, e, w)
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped},
		"closed after it failed": {env: leased, do: func(t *testing.T, e *lt.Env) store.Workspace {
			e.Tokens.Fail = errors.New("qits-idp answered 503")
			w := start(t, e)
			if err := e.Service.Discard(ctx, w.ID, ""); err != nil {
				t.Fatal(err)
			}
			return w
		}, status: apigen.WorkspaceRuntimeStatusStopped, why: "WORKSPACE_TOKEN_UNAVAILABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			e := c.env(t)
			w := c.do(t, e)
			got := row(t, e, w.ID)
			if got.RuntimeStatus != c.status.String() || !strings.HasPrefix(str(got.RuntimeError), c.why) || c.why == "" && got.RuntimeError != nil {
				t.Fatalf("%s: %s", got.RuntimeStatus, str(got.RuntimeError))
			}
			if lifecycle.DownByFailure(got) != c.down {
				t.Fatalf("down by a failure: %v", !c.down)
			}
			if !c.down {
				return
			}
			lease, since := uuid.New(), time.Now()
			if other := got; other.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() {
				if other.LeaseID = &lease; lifecycle.DownByFailure(other) {
					t.Error("also with a lease")
				}
				if other.LeaseID, other.QueuedAt = nil, &since; lifecycle.DownByFailure(other) {
					t.Error("also while its start waits by itself")
				}
			}
		})
	}
}

// A person stops the workspace while a try is under way, which then ends without a word on the row: with a reason there,
// the next try would start what was stopped (qits-5949).
func TestAStopDuringATryLeavesNoReason(t *testing.T) {
	for name, idp := range map[string]error{"the token comes": nil, "no token": errors.New("qits-idp answered 503")} {
		for _, status := range []apigen.WorkspaceRuntimeStatus{apigen.WorkspaceRuntimeStatusFailed, apigen.WorkspaceRuntimeStatusStopped} {
			t.Run(name+", after "+status.String(), func(t *testing.T) {
				e := lt.New(t, "")
				w := slot(t, e)
				w.RuntimeStatus, w.RuntimeError = status.String(), ref("no space available: 100 MiB")
				e.Row(t, w)
				e.Tokens.OnCommission = func() {
					if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
						t.Error(err)
					}
					e.Tokens.Fail = idp
				}
				if _, err := e.Service.Start(ctx, w.ID); err != nil {
					t.Error(err)
				}
				stoppedAndSilent(t, e, w.ID)
			})
		}
	}
	t.Run("before its lease", func(t *testing.T) {
		e := lt.New(t, "")
		w := slot(t, e)
		e.System.RefuseCreate = &lt.Refusal{Status: 503, Code: "NO", Message: "no"}
		e.Service.AgentConfigurations = fetches(func() (lifecycle.AgentConfigurationResult, error) {
			if err := e.Service.Stop(ctx, w.ID, "alice"); err != nil {
				t.Error(err)
			}
			return lifecycle.AgentConfigurationResult{Raw: agentConfig}, nil
		})
		_, _ = e.Service.Start(ctx, w.ID)
		stoppedAndSilent(t, e, w.ID)
	})
}

func stoppedAndSilent(t *testing.T, e *lt.Env, id int64) {
	t.Helper()
	got := row(t, e, id)
	if got.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() || got.RuntimeError != nil || got.CommissionedTokenID != nil || got.LeaseID != nil {
		t.Fatalf("%s: %q, token %v, lease %v", got.RuntimeStatus, str(got.RuntimeError), got.CommissionedTokenID, got.LeaseID)
	}
	for _, m := range e.Tokens.Minted {
		if d := e.Tokens.DeletedIDs(); !strings.Contains(strings.Join(d, " "), m.ID) {
			t.Errorf("token %s is left at qits-idp", m.ID)
		}
	}
}
