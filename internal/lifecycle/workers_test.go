package lifecycle_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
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
