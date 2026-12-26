package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// The memory files of a project (qits-5408): held, deleted and held again, their versions, and what each
// volume had.
func TestProjectMemoryQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	project, volume, other := uuid.New(), uuid.New(), uuid.New()
	const path = "-workspace/a.md"
	sha := func(c string) string { return strings.Repeat(c, 64) }
	put := func(c string, minute int) {
		t.Helper()
		must(t, "put", q.PutProjectMemoryFile(ctx, store.PutProjectMemoryFileParams{ProjectID: project, Path: path,
			Content: []byte(c), Sha256: sha(c), ModifiedAt: at(minute)}))
	}
	get := func() store.ProjectMemoryFile {
		t.Helper()
		f, err := q.GetProjectMemoryFile(ctx, store.GetProjectMemoryFileParams{ProjectID: project, Path: path})
		must(t, "get", err)
		return f
	}
	put("a", 1)
	must(t, "delete", q.DeleteProjectMemoryFile(ctx, store.DeleteProjectMemoryFileParams{ProjectID: project, Path: path, DeletedAt: at(2)}))
	if f := get(); f.DeletedAt == nil || !f.DeletedAt.Equal(at(2)) || string(f.Content) != "a" {
		t.Errorf("deleted: %+v", f)
	}
	if list, err := q.ListProjectMemoryFiles(ctx, project); err != nil || len(list) != 1 || list[0].DeletedAt == nil {
		t.Errorf("listed %+v, %v", list, err)
	}
	put("b", 3)
	if f := get(); f.DeletedAt != nil || f.Sha256 != sha("b") || !f.ModifiedAt.Equal(at(3)) {
		t.Errorf("held again: %+v", f)
	}

	must(t, "keep held", q.KeepHeldProjectMemoryVersion(ctx, store.KeepHeldProjectMemoryVersionParams{ProjectID: project, Path: path, KeptAt: at(4)}))
	for i, c := range []string{"c", "d", "c"} {
		must(t, "keep", q.KeepProjectMemoryVersion(ctx, store.KeepProjectMemoryVersionParams{ProjectID: project, Path: path,
			Sha256: sha(c), Content: []byte(c), ModifiedAt: at(1), KeptAt: at(5 + i)}))
	}
	versions := func() string {
		t.Helper()
		rows, err := q.ListProjectMemoryVersions(ctx, store.ListProjectMemoryVersionsParams{ProjectID: project, Path: path})
		must(t, "versions", err)
		out := ""
		for _, r := range rows {
			out += string(r.Content)
		}
		return out
	}
	if got := versions(); got != "cdb" {
		t.Errorf("versions %q", got)
	}
	must(t, "trim", q.TrimProjectMemoryVersions(ctx, store.TrimProjectMemoryVersionsParams{ProjectID: project, Path: path, Keep: 2}))
	if got := versions(); got != "cd" {
		t.Errorf("trimmed to %q", got)
	}

	see := func(v uuid.UUID, c string) {
		t.Helper()
		must(t, "see", q.SeeProjectMemory(ctx, store.SeeProjectMemoryParams{ProjectID: project, VolumeID: v, Path: path, Sha256: sha(c)}))
	}
	seen := func(v uuid.UUID) string {
		t.Helper()
		rows, err := q.ListProjectMemorySeen(ctx, store.ListProjectMemorySeenParams{ProjectID: project, VolumeID: v})
		must(t, "seen", err)
		if len(rows) == 0 {
			return ""
		}
		return rows[0].Sha256[:1]
	}
	see(volume, "a")
	see(volume, "b")
	see(other, "b")
	forgetElsewhere := func(c string) {
		t.Helper()
		must(t, "forget elsewhere", q.ForgetProjectMemorySeenElsewhere(ctx, store.ForgetProjectMemorySeenElsewhereParams{
			ProjectID: project, Path: path, Sha256: sha(c), VolumeID: volume}))
	}
	if forgetElsewhere("a"); seen(volume) != "b" || seen(other) != "b" {
		t.Error("another content was forgotten")
	}
	if forgetElsewhere("b"); seen(volume) != "b" || seen(other) != "" {
		t.Error("the content is still seen elsewhere, or not here")
	}
	must(t, "forget", q.ForgetProjectMemorySeen(ctx, store.ForgetProjectMemorySeenParams{ProjectID: project, VolumeID: volume, Path: path}))
	if seen(volume) != "" {
		t.Error("not forgotten")
	}

	conn, err := pool.Acquire(ctx)
	must(t, "acquire", err)
	defer conn.Release()
	locked := store.New(conn)
	must(t, "lock", locked.LockProjectMemory(ctx, project))
	for _, want := range []bool{true, false} {
		if ok, err := locked.UnlockProjectMemory(ctx, project); err != nil || ok != want {
			t.Errorf("unlock: %v, %v", ok, err)
		}
	}
}
