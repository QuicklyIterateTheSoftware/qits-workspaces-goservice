package agents_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// fakeMemory is the sync of the memory files.
type fakeMemory func(ctx context.Context, row int64) error

func (f fakeMemory) Sync(ctx context.Context, row int64) error { return f(ctx, row) }

// The project's memory files are synced before each start, for 30 seconds at most, and the start goes on
// without them: a WARN names the workspace and the reason (qits-5408).
func TestTheMemoryFilesComeBeforeTheStart(t *testing.T) {
	for _, failure := range []error{nil, errors.New("the daemon answered 503"), context.DeadlineExceeded} {
		logs := &testkit.Logs{}
		var e *env
		var synced []int64
		early := true
		e = newEnvWith(t, func(s *agents.Service) {
			s.Log = slog.New(slog.NewTextHandler(logs, nil))
			s.Memory = fakeMemory(func(ctx context.Context, row int64) error {
				synced = append(synced, row)
				early = early && len(e.daemon.starts()) == 0
				if at, ok := ctx.Deadline(); !ok || time.Until(at) > 30*time.Second {
					t.Errorf("the sync is not bounded: %v %v", at, ok)
				}
				return failure
			})
		})
		_, slot := e.placed("w-1", "Go.")
		if len(synced) != 1 || synced[0] != slot || !early {
			t.Errorf("synced %v, before the start %v", synced, early)
		}
		if starts := e.daemon.starts(); len(starts) != 1 || starts[0].body["instruction"] != "Go." {
			t.Errorf("started %+v", starts)
		}
		var warned string
		for _, l := range logs.Take() {
			if strings.Contains(l, "memory files") {
				warned += l
			}
		}
		if failure == nil {
			if warned != "" {
				t.Errorf("logged %s", warned)
			}
		} else if !strings.Contains(warned, "level=WARN") || !strings.Contains(warned, failure.Error()) ||
			!strings.Contains(warned, "workspace="+itoa(slot)) {
			t.Errorf("logged %q", warned)
		}
	}
}

// An agent that is stopped while its memory files are synced does not keep the harness that was then started.
func TestAStopDuringTheMemorySyncWins(t *testing.T) {
	var e *env
	stopped := false
	e = newEnvWith(t, func(s *agents.Service) {
		s.Memory = fakeMemory(func(ctx context.Context, _ int64) error {
			if !stopped {
				stopped = true
				if _, err := e.db.Exec(ctx, "update agent_worktree set run_state = 'STOPPED'"); err != nil {
					t.Error(err)
				}
			}
			return nil
		})
	})
	d := e.dispatch("w-1", "Go.")
	e.up(*d.Agent.WorkspaceRowID)
	e.pass()
	if !stopped || e.svc.IsStarted(uuid.MustParse(d.Agent.AgentID)) || len(e.daemon.callsTo("POST", "/yield")) != 1 {
		t.Errorf("the harness of a stopped agent runs: %+v", e.daemon.callsTo("POST", ""))
	}
}
