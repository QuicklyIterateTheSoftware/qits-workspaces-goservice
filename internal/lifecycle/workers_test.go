package lifecycle_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func newWorker(t *testing.T, e *lt.Env) uuid.UUID {
	t.Helper()
	q, id, now := store.New(e.Service.DB), uuid.New(), time.Now().Truncate(time.Microsecond)
	if _, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{ID: id, RepositoryID: lt.RepoID, Harness: "CLAUDE", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.InsertWorker(ctx, store.InsertWorkerParams{AgentID: id, CreatedAt: now, CreatedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// A worker needs every project, so its workspace is filled though the toggle is off for the others.
func TestAWorkersWorkspaceIsFilledWithoutTheToggle(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30 // for the other workspace too
	e.Service.FillFromMirror = func(context.Context, int64) bool { return false }
	w, err := e.Service.CreateWorkerSlot(ctx, lt.RepoID, newWorker(t, e))
	if err != nil {
		t.Fatal(err)
	}
	if !w.Standing {
		t.Fatalf("%+v", w)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	if len(e.Nodes.FillPuts()) != 1 {
		t.Fatalf("%d filling containers", len(e.Nodes.FillPuts()))
	}
	inDirectory(t, e.Nodes.WorkspacePuts()[0], w.ID)
	if got := e.Nodes.WorkspacePuts()[0].Request.MemoryMb; got != 6144 {
		t.Fatalf("it may use %d MB", got)
	}
	other := startedOnNodes(t, e)
	if puts := e.Nodes.WorkspacePuts(); len(e.Nodes.FillPuts()) != 1 || len(puts) != 2 || len(puts[1].Request.Directories) != 0 {
		t.Fatalf("the workspace %d is filled too", other.ID)
	}
}

func TestAnEndedWorkerGetsNoWorkspace(t *testing.T) {
	e := lt.New(t, "")
	id := newWorker(t, e)
	if _, err := e.Service.DB.Exec(ctx, "update worker set ending_at = now(), ending_by = 'bob', ended_at = now() where agent_id = $1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.CreateWorkerSlot(ctx, lt.RepoID, id); err == nil {
		t.Fatal("it got one")
	}
	var n int
	if err := e.Service.DB.QueryRow(ctx, "select count(*) from workspace").Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d workspaces are left over (%v)", n, err)
	}
}

// Two instances of this service place one worker at once, as during a start-first deploy: one makes the workspace.
func TestTwoInstancesMakeOneWorkspaceForAWorker(t *testing.T) {
	e := lt.New(t, "")
	id, other := newWorker(t, e), otherProcess(t, e)
	made := make(chan error, 2)
	for _, s := range []*lifecycle.Service{e.Service, other} {
		go func() {
			_, err := s.CreateWorkerSlot(ctx, lt.RepoID, id)
			made <- err
		}()
	}
	if a, b := <-made, <-made; (a == nil) == (b == nil) {
		t.Fatalf("both have one, or none: %v, %v", a, b)
	}
	count := func() (n int) {
		if err := e.Service.DB.QueryRow(ctx, "select count(*) from workspace").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(); n != 1 {
		t.Fatalf("%d workspaces", n)
	}
	// Another one only when the first is gone.
	if _, err := e.Service.DB.Exec(ctx, "update workspace set status = 'ABANDONED', resolved_at = now()"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Service.CreateWorkerSlot(ctx, lt.RepoID, id); err != nil || count() != 2 {
		t.Fatalf("%v, %d workspaces", err, count())
	}
}

func TestAWorkersWorkspaceHasItsOwnMemory(t *testing.T) {
	e := filled(t, lt.NodeLab)
	e.Nodes.Resources[0].Memory.AvailableBytes = 32 << 30
	e.Service.Settings.WorkerContainerMemoryMb = 8192
	w, err := e.Service.CreateWorkerSlot(ctx, lt.RepoID, newWorker(t, e))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "PROVISIONING", func() bool { return status(t, e, w.ID) == apigen.WorkspaceRuntimeStatusProvisioning.String() })
	startedOnNodes(t, e)
	if puts := e.Nodes.WorkspacePuts(); puts[0].Request.MemoryMb != 8192 || puts[1].Request.MemoryMb != 6144 {
		t.Fatalf("the worker's may use %d MiB, the other %d", puts[0].Request.MemoryMb, puts[1].Request.MemoryMb)
	}
}

func TestTheRoomForWorkers(t *testing.T) {
	for name, c := range map[string]struct {
		change func(e *lt.Env)
		want   int
		code   string
	}{
		"on a node with a mirror":              {func(*lt.Env) {}, 4, ""},
		"each takes its own memory":            {func(e *lt.Env) { e.Service.Settings.WorkerContainerMemoryMb = 16384 }, 2, ""},
		"no node has a mirror":                 {func(e *lt.Env) { e.Reserves.List = nil }, 0, lifecycle.CodeWorkerNotFilled},
		"workspaces go to leases":              {func(e *lt.Env) { e.PlaceOn(t) }, 0, lifecycle.CodeWorkerNotFilled},
		"nothing fills":                        {func(e *lt.Env) { e.Service.FillProjects = nil }, 0, lifecycle.CodeWorkerNotFilled},
		"its repository is no wrapper":         {func(e *lt.Env) { noWrapper(e) }, 0, lifecycle.CodeWorkerNotFilled},
		"it cannot be told who has the mirror": {func(e *lt.Env) { e.Reserves.Err = errors.New("away") }, 0, "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			e := filled(t, lt.NodeLab)
			e.Nodes.Resources[0].Memory.AvailableBytes = 4*6144<<20 + 8<<30
			e.Service.Settings.WorkerContainerMemoryMb = 8192
			c.change(e)
			n, err := e.Service.WorkerRoom(ctx, lt.RepoID)
			refused, isRefusal := lifecycle.AsRefusal(err)
			switch {
			case c.code == "" && (err != nil || n != c.want):
				t.Fatalf("%d, %v", n, err)
			case c.code == "unknown" && (err == nil || isRefusal):
				t.Fatalf("%d, %v", n, err)
			case c.code != "" && c.code != "unknown" && (!isRefusal || refused.Code != c.code):
				t.Fatalf("%d, %v", n, err)
			}
		})
	}
}

func noWrapper(e *lt.Env) {
	e.Service.FillProjects = func(context.Context) ([]workspacefill.Project, error) { return nil, nil }
}
