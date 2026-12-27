package projectmemory_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/projectmemory"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	projectA = "00000000-0000-4000-8000-0000000000a0"
	projectB = "00000000-0000-4000-8000-0000000000b0"
	index    = "-workspace/MEMORY.md"
	note     = "-workspace/note.md"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(redact.Tokens(s)))
	return hex.EncodeToString(sum[:])
}

type file struct {
	text string
	at   time.Time
}

// volume is a sessions volume and the doors of the daemons on it, as the daemon's contract says them.
type volume struct {
	mu         sync.Mutex
	id         string
	files      map[string]file
	skipped    []string
	incomplete bool
	// before runs before a call is answered, without the lock; an answer of its own is given instead.
	before func(method, path string) (*daemonhost.Answer, error)
	calls  []string
}

func newVolume() *volume { return &volume{id: uuid.NewString(), files: map[string]file{}} }

func (v *volume) put(path, text string, at time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.files[path] = file{text, at}
}

func (v *volume) remove(path string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.files, path)
}

func (v *volume) texts() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := map[string]string{}
	for p, f := range v.files {
		out[p] = f.text
	}
	return out
}

// took answers the calls since the last took.
func (v *volume) took() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := v.calls
	v.calls = nil
	return out
}

func reply(status int, body any) *daemonhost.Answer {
	raw, _ := json.Marshal(body)
	return &daemonhost.Answer{Status: status, Body: raw}
}

func refused(status int, code string) *daemonhost.Answer {
	return reply(status, map[string]string{"code": code, "message": "no"})
}

func (v *volume) do(r daemonhost.Request) (*daemonhost.Answer, error) {
	path, expected := r.Query.Get("path"), (*string)(nil)
	var body struct {
		Path, Content  string
		ModifiedAt     time.Time
		ExpectedSha256 *string
	}
	switch r.Method {
	case http.MethodPut:
		raw, _ := json.Marshal(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		path, expected = body.Path, body.ExpectedSha256
	case http.MethodDelete:
		e := r.Query.Get("expectedSha256")
		expected = &e
	}
	v.mu.Lock()
	v.calls = append(v.calls, strings.TrimSpace(r.Method+" "+path))
	before := v.before
	v.mu.Unlock()
	if before != nil {
		if a, err := before(r.Method, path); a != nil || err != nil {
			return a, err
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	wire := func(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
	if r.Path == "memory-files" {
		files := []map[string]any{}
		for _, p := range slices.Sorted(maps.Keys(v.files)) {
			if f := v.files[p]; !slices.Contains(v.skipped, p) {
				files = append(files, map[string]any{"path": p, "sha256": sha(f.text), "size": len(f.text), "modifiedAt": wire(f.at)})
			}
		}
		return reply(200, map[string]any{"volumeId": v.id, "complete": !v.incomplete, "files": files, "skipped": append([]string{}, v.skipped...)}), nil
	}
	f, there := v.files[path]
	if slices.Contains(v.skipped, path) {
		return refused(409, "MEMORY_FILE_CHANGED"), nil
	}
	if r.Method == http.MethodGet {
		if !there {
			return refused(404, "NO_SUCH_MEMORY_FILE"), nil
		}
		return reply(200, map[string]any{"path": path, "sha256": sha(f.text), "modifiedAt": wire(f.at), "content": redact.Tokens(f.text)}), nil
	}
	if r.Method == http.MethodDelete && !there {
		return refused(404, "NO_SUCH_MEMORY_FILE"), nil
	}
	if there != (expected != nil) || there && sha(f.text) != *expected {
		return refused(409, "MEMORY_FILE_CHANGED"), nil
	}
	if r.Method == http.MethodDelete {
		delete(v.files, path)
		return reply(200, map[string]any{"path": path}), nil
	}
	v.files[path] = file{body.Content, body.ModifiedAt}
	return reply(200, map[string]any{"path": path, "sha256": sha(body.Content), "modifiedAt": wire(body.ModifiedAt)}), nil
}

// env is the sync over a fresh database; each workspace has a volume.
type env struct {
	t     *testing.T
	db    *db.Pool
	svc   *projectmemory.Service
	repos *lt.Repos
	logs  *testkit.Logs
	now   time.Time

	mu      sync.Mutex
	volumes map[int64]*volume
}

func (e *env) Do(_ context.Context, id int64, r daemonhost.Request) (*daemonhost.Answer, error) {
	e.mu.Lock()
	v := e.volumes[id]
	e.mu.Unlock()
	if v == nil {
		return nil, daemonhost.ErrNoTunnel
	}
	return v.do(r)
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, db: testkit.Database(t), logs: &testkit.Logs{}, volumes: map[int64]*volume{},
		now: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
		repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
			"a":    {ID: "a", Name: "a", ProjectID: projectA},
			"b":    {ID: "b", Name: "b", ProjectID: projectB},
			"none": {ID: "none", Name: "none"},
		}}}
	e.svc = projectmemory.New(&projectmemory.Service{DB: e.db, Daemon: e, Repositories: e.repos,
		Log: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now: func() time.Time { return e.now }})
	return e
}

// on is a new workspace of the repository on the volume.
func (e *env) on(repository string, v *volume) int64 {
	e.t.Helper()
	w, err := store.New(e.db).InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: repository})
	if err != nil {
		e.t.Fatal(err)
	}
	e.mu.Lock()
	e.volumes[w.ID] = v
	e.mu.Unlock()
	return w.ID
}

// sync syncs the workspace a minute later than the last one.
func (e *env) sync(id int64) {
	e.t.Helper()
	e.now = e.now.Add(time.Minute)
	if err := e.svc.Sync(context.Background(), id); err != nil {
		e.t.Fatal(err)
	}
}

// settled fails unless another sync of the workspace only lists.
func (e *env) settled(id int64, v *volume) {
	e.t.Helper()
	v.took()
	e.sync(id)
	if calls := v.took(); len(calls) != 1 || calls[0] != "GET" {
		e.t.Fatalf("a second sync called %v", calls)
	}
}

func (e *env) held(project, path string) store.ProjectMemoryFile {
	e.t.Helper()
	f, err := store.New(e.db).GetProjectMemoryFile(context.Background(),
		store.GetProjectMemoryFileParams{ProjectID: uuid.MustParse(project), Path: path})
	if err != nil {
		e.t.Fatalf("%s: %v", path, err)
	}
	return f
}

func (e *env) versions(project, path string) []string {
	e.t.Helper()
	rows, err := store.New(e.db).ListProjectMemoryVersions(context.Background(),
		store.ListProjectMemoryVersionsParams{ProjectID: uuid.MustParse(project), Path: path})
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		out = append(out, string(r.Content))
	}
	return out
}

func (e *env) count(table string) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func same(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Fatalf("%s: %q, want %q", what, got, want)
	}
}

// A workspace that moved to a machine with an empty volume finds every file, with its time.
func TestAMoveRestoresEveryFile(t *testing.T) {
	e := newEnv(t)
	old, fresh := newVolume(), newVolume()
	at := e.now.Add(-time.Hour)
	old.put(index, "- [Note](note.md)\n", at)
	old.put(note, "one\u2028<&>", at.Add(5*time.Millisecond))
	old.put("-workspace-base/MEMORY.md", "", at)
	e.sync(e.on("a", old))
	moved := e.on("a", fresh)
	e.sync(moved)
	same(t, "the new volume", fresh.texts(), old.texts())
	if got := fresh.files[note].at; !got.Equal(at.Add(5 * time.Millisecond)) {
		t.Errorf("the file's time is %s", got)
	}
	e.settled(moved, fresh)
}

// Two machines edit: a lone edit goes over, a double one keeps the later text and stores the other, and the
// index has the lines of both.
func TestTwoVolumesWithDivergingEdits(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	at := e.now
	x.put(index, "- [Note](note.md)\n", at)
	x.put(note, "base", at)
	e.sync(wx)
	e.sync(wy)

	x.put(note, "edited on x", e.now)
	e.sync(wx)
	e.sync(wy)
	if got := y.texts()[note]; got != "edited on x" {
		t.Fatalf("a lone edit is %q on the other machine", got)
	}

	early, late := e.now.Add(-2*time.Second), e.now.Add(-time.Second)
	x.put(note, "early", early)
	x.put("-workspace/x.md", "x", early)
	x.put(index, "- [Note](note.md)\n- [X](x.md)\n", early)
	y.put(note, "late", late)
	y.put("-workspace/y.md", "y", late)
	y.put(index, "- [Note](note.md)\n- [Y](y.md)\n", late)
	e.sync(wx)
	e.sync(wy)
	e.sync(wx)
	want := map[string]string{note: "late", "-workspace/x.md": "x", "-workspace/y.md": "y",
		index: "- [Note](note.md)\n- [Y](y.md)\n- [X](x.md)\n"}
	same(t, "x", x.texts(), want)
	same(t, "y", y.texts(), want)
	if got := e.versions(projectA, note); !slices.Equal(got, []string{"early"}) {
		t.Errorf("the note's versions are %q", got)
	}
	if got := e.versions(projectA, index); !slices.Equal(got, []string{"- [Note](note.md)\n- [X](x.md)\n"}) {
		t.Errorf("the index's versions are %q", got)
	}
	e.settled(wx, x)
	e.settled(wy, y)

	// The later text first: the earlier one of the other machine never replaces it, and is stored too.
	x.put(note, "late again", e.now)
	y.put(note, "early again", e.now.Add(-time.Second))
	y.put(index, "- [Y](y.md)\n", e.now.Add(-time.Second))
	x.put(index, want[index]+"more\n", e.now)
	e.sync(wx)
	e.sync(wy)
	if y.texts()[note] != "late again" || y.texts()[index] != want[index]+"more\n" ||
		!slices.Contains(e.versions(projectA, note), "early again") {
		t.Errorf("y has %q; versions %q", y.texts(), e.versions(projectA, note))
	}
}

// A deletion reaches the other machine and no sync or move brings the file back; its text stays stored.
func TestADeletionDoesNotComeBack(t *testing.T) {
	e := newEnv(t)
	x, y, z := newVolume(), newVolume(), newVolume()
	wx, wy, wz := e.on("a", x), e.on("a", y), e.on("a", z)
	x.put(note, "text", e.now)
	x.put("-workspace/kept.md", "kept", e.now)
	e.sync(wx)
	e.sync(wy)
	x.remove(note)
	e.sync(wx)
	if f := e.held(projectA, note); f.DeletedAt == nil || string(f.Content) != "text" {
		t.Errorf("the deleted file is held as %+v", f)
	}
	for _, w := range []int64{wy, wz, wx, wy} {
		e.sync(w)
	}
	for _, v := range []*volume{x, y, z} {
		same(t, "a volume", v.texts(), map[string]string{"-workspace/kept.md": "kept"})
	}
	e.settled(wy, y)

	// Written anew it is there again, everywhere.
	y.put(note, "text", e.now)
	e.sync(wy)
	e.sync(wx)
	if x.texts()[note] != "text" {
		t.Errorf("the new file did not arrive: %q", x.texts())
	}
}

// A daemon that deleted the file while the sync could not write that down leaves a stale "seen". The same
// content, held again since, is then no deletion.
func TestAStaleSeenIsNoDeletion(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	x.put(note, "text", e.now)
	e.sync(wx)
	e.sync(wy)
	x.remove(note)
	e.sync(wx)
	y.remove(note) // the DELETE arrived, and the sync ended before it forgot the file
	x.put(note, "text", e.now.Add(time.Second))
	e.sync(wx)
	e.sync(wy)
	if y.texts()[note] != "text" || e.held(projectA, note).DeletedAt != nil {
		t.Fatalf("a stale row read as a deletion: %q", y.texts())
	}
}

// An emptied volume has a new id: nothing is deleted, everything comes back.
func TestANewVolumeIDNeverDeletes(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	w := e.on("a", v)
	v.put(note, "text", e.now)
	e.sync(w)
	v.id, v.files = uuid.NewString(), map[string]file{}
	e.sync(w)
	same(t, "the volume", v.texts(), map[string]string{note: "text"})
	if e.held(projectA, note).DeletedAt != nil {
		t.Error("the file was marked deleted")
	}
}

// A skipped path is left alone, and an incomplete list deletes nothing.
func TestSkippedAndIncompleteLists(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	x.put(note, "text", e.now)
	x.put("-workspace/other.md", "other", e.now)
	e.sync(wx)
	e.sync(wy)

	x.skipped = []string{note}
	y.put(note, "edited", e.now)
	e.sync(wy)
	x.took()
	e.sync(wx)
	if calls := x.took(); len(calls) != 1 || x.texts()[note] != "text" || e.held(projectA, note).DeletedAt != nil {
		t.Fatalf("a skipped path was touched: %v", calls)
	}

	y.incomplete = true
	y.remove("-workspace/other.md")
	e.settled(wy, y)
	if e.held(projectA, "-workspace/other.md").DeletedAt != nil {
		t.Fatal("an incomplete list deleted a file")
	}
	y.incomplete = false
	e.sync(wy)
	if e.held(projectA, "-workspace/other.md").DeletedAt == nil {
		t.Fatal("the complete list did not")
	}

	// A file that is there and was not listed is read before it is overwritten.
	z := newVolume()
	wz := e.on("a", z)
	z.put(note, "z's own", e.now.Add(time.Second))
	z.before = func(method, _ string) (*daemonhost.Answer, error) {
		if method == http.MethodGet {
			z.before = nil
			return reply(200, map[string]any{"volumeId": z.id, "complete": false, "files": []any{}, "skipped": []any{}}), nil
		}
		return nil, nil
	}
	e.sync(wz)
	if z.texts()[note] != "z's own" || string(e.held(projectA, note).Content) != "z's own" ||
		!slices.Contains(e.versions(projectA, note), "edited") {
		t.Fatalf("an unlisted file was lost: %q", z.texts())
	}
}

// A file with a NUL byte is no text: neither side of it changes, whatever is held of it, and the others go on.
func TestABinaryFileIsLeftAlone(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	const fresh, binary = "-workspace/a.md", "secret\x00part"
	x.put(note, "text", e.now)
	e.sync(wx)
	e.sync(wy)
	x.put(note, binary, e.now) // one that was held as text
	x.put(fresh, binary, e.now)
	x.put(index, "- [Note](note.md)\n", e.now)
	e.logs.Take()
	e.sync(wx)
	logs := strings.Join(e.logs.Take(), "\n")
	if strings.Count(logs, "NUL byte") != 2 || strings.Contains(logs, "secret") || strings.Contains(logs, "level=WARN") {
		t.Errorf("logged %s", logs)
	}
	if string(e.held(projectA, note).Content) != "text" || e.held(projectA, note).DeletedAt != nil || e.count("project_memory_file") != 2 {
		t.Error("what is held of it changed, or the other file was not stored")
	}
	y.remove(note) // deleted there, and changed there: still not touched on x
	e.sync(wy)
	e.sync(wx)
	y.put(note, "edited", e.now.Add(time.Second))
	e.sync(wy)
	e.sync(wx)
	if got := x.texts(); got[note] != binary || got[fresh] != binary {
		t.Errorf("x has %q", got)
	}
}

// Before a container ends its files are synced once more; what goes wrong is logged and stops nothing.
func TestTheLastSync(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	w := e.on("a", v)
	v.put(note, "text", e.now)
	e.svc.BeforeEnd(context.Background(), w)
	if string(e.held(projectA, note).Content) != "text" {
		t.Error("not stored")
	}
	v.before = func(string, string) (*daemonhost.Answer, error) { return refused(503, "X"), nil }
	e.logs.Take()
	e.svc.BeforeEnd(context.Background(), w)
	if logs := strings.Join(e.logs.Take(), "\n"); !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "answered 503") {
		t.Errorf("logged %s", logs)
	}
}

// Two projects have a folder of the same name and share nothing, not even when a daemon names the other
// project's volume.
func TestTwoProjectsStayApart(t *testing.T) {
	e := newEnv(t)
	a, b := newVolume(), newVolume()
	wa, wb := e.on("a", a), e.on("b", b)
	a.put(index, "a's\n", e.now)
	b.put(note, "b's", e.now)
	e.sync(wa)
	e.sync(wb)
	e.sync(wa)
	same(t, "a", a.texts(), map[string]string{index: "a's\n"})
	same(t, "b", b.texts(), map[string]string{note: "b's"})
	b.id, b.files = a.id, map[string]file{}
	e.sync(wb)
	if e.held(projectA, index).DeletedAt != nil || e.held(projectB, note).DeletedAt != nil {
		t.Error("a daemon that names another volume deleted a file")
	}
}

// A workspace without a project is never asked, and neither is an ad-hoc one, whose repository has a project.
func TestWithoutAProjectNothingIsCalled(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	v.put(note, "somebody else's", e.now)
	adhoc, err := store.New(e.db).InsertAdhocSlot(context.Background(), store.InsertAdhocSlotParams{RepositoryID: "a", Leader: "ada"})
	if err != nil {
		t.Fatal(err)
	}
	e.volumes[adhoc.ID] = v
	for _, w := range []int64{e.on("none", v), e.on("unknown", v), adhoc.ID, 4711} {
		e.sync(w)
	}
	if calls := v.took(); calls != nil || e.count("project_memory_file") != 0 {
		t.Fatalf("called %v", calls)
	}
	// One whose project cannot be told is not synced either, and says so.
	w := e.on("a", v)
	e.repos.ProjectsDown = true
	if err := e.svc.Sync(context.Background(), w); err == nil || v.took() != nil {
		t.Fatalf("a project nobody knows: %v", err)
	}
}

// A daemon from before the doors is skipped without a warning.
func TestAnOldDaemonIsSkipped(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	w := e.on("a", v)
	v.before = func(string, string) (*daemonhost.Answer, error) {
		return reply(404, map[string]string{"message": "No such endpoint"}), nil
	}
	e.sync(w)
	logs := strings.Join(e.logs.Take(), "\n")
	if !strings.Contains(logs, "level=DEBUG") || strings.Contains(logs, "level=WARN") {
		t.Errorf("logged %s", logs)
	}
	v.before = func(string, string) (*daemonhost.Answer, error) { return refused(404, "NO_SUCH_MEMORY_FILE"), nil }
	if err := e.svc.Sync(context.Background(), w); err == nil {
		t.Error("a list that knows no file passed for an old daemon")
	}
}

// An agent writes while its file is synced: the sync reads it again and loses nothing.
func TestAConflictInTheMiddle(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	x.put(note, "base", e.now)
	e.sync(wx)
	e.sync(wy)
	x.put(note, "from x", e.now)
	e.sync(wx)
	wrote := false
	y.before = func(method, _ string) (*daemonhost.Answer, error) {
		if method == http.MethodPut && !wrote {
			wrote = true
			y.put(note, "from y", e.now.Add(-time.Second))
		}
		return nil, nil
	}
	e.sync(wy)
	if y.texts()[note] != "from y" || string(e.held(projectA, note).Content) != "from y" ||
		!slices.Equal(e.versions(projectA, note), []string{"from x"}) {
		t.Fatalf("y has %q, versions %q", y.texts(), e.versions(projectA, note))
	}

	// One that is written each time is left to the next sync, after three more tries.
	x.put(note, "again from x", e.now)
	e.sync(wx)
	n := 0
	y.before = func(method, _ string) (*daemonhost.Answer, error) {
		if method == http.MethodPut {
			n++
			y.put(note, fmt.Sprintf("busy %d", n), e.now.Add(-time.Hour))
		}
		return nil, nil
	}
	e.sync(wy)
	if n != 4 || y.texts()[note] != "busy 4" {
		t.Fatalf("%d writes, y has %q", n, y.texts())
	}

	// A deleted file that is edited meanwhile stays.
	y.before = nil
	e.sync(wy)
	e.sync(wx)
	x.remove(note)
	e.sync(wx)
	y.before = func(method, _ string) (*daemonhost.Answer, error) {
		if method == http.MethodDelete {
			y.put(note, "still needed", e.now.Add(-2*time.Hour))
		}
		return nil, nil
	}
	e.sync(wy)
	if y.texts()[note] != "still needed" || e.held(projectA, note).DeletedAt != nil {
		t.Fatalf("an edit was deleted: %q", y.texts())
	}
}

// A sync that ends between any two calls loses nothing and deletes nothing: the next ones bring both
// machines to the same files.
func TestASyncCutShortAnywhere(t *testing.T) {
	for cut := 1; cut < 12; cut++ {
		for _, after := range []bool{false, true} {
			e := newEnv(t)
			x, y := newVolume(), newVolume()
			wx, wy := e.on("a", x), e.on("a", y)
			for _, p := range []string{"-workspace/a.md", "-workspace/b.md", "-workspace/c.md"} {
				x.put(p, "base", e.now)
			}
			x.put(index, "- [A](a.md)\n", e.now)
			e.sync(wx)
			e.sync(wy)
			x.put("-workspace/a.md", "x", e.now.Add(-2*time.Second))
			x.remove("-workspace/b.md")
			x.put("-workspace/x.md", "x", e.now)
			x.put(index, "- [A](a.md)\n- [X](x.md)\n", e.now.Add(-2*time.Second))
			y.put("-workspace/a.md", "y", e.now.Add(-time.Second))
			y.put("-workspace/c.md", "y", e.now)
			y.put(index, "- [A](a.md)\n- [C](c.md)\n", e.now.Add(-time.Second))
			e.sync(wx)
			n := 0
			y.before = func(method, path string) (*daemonhost.Answer, error) {
				if n++; n != cut {
					return nil, nil
				}
				if after { // it did what was asked, and its answer was lost
					switch method {
					case http.MethodDelete:
						y.remove(path)
					case http.MethodPut:
						f := e.held(projectA, path)
						y.put(path, string(f.Content), f.ModifiedAt)
					}
				}
				return nil, errors.New("connection reset")
			}
			err := e.svc.Sync(context.Background(), wy)
			if (err == nil) != (n < cut) {
				t.Fatalf("cut %d: %v after %d calls", cut, err, n)
			}
			y.before = nil
			for _, w := range []int64{wy, wx, wy} {
				e.sync(w)
			}
			want := map[string]string{"-workspace/a.md": "y", "-workspace/c.md": "y", "-workspace/x.md": "x",
				index: "- [A](a.md)\n- [C](c.md)\n- [X](x.md)\n"}
			same(t, fmt.Sprintf("cut %d %v: x", cut, after), x.texts(), want)
			same(t, fmt.Sprintf("cut %d %v: y", cut, after), y.texts(), want)
			if v := e.versions(projectA, "-workspace/a.md"); !slices.Contains(v, "x") {
				t.Errorf("cut %d: the lost text is not stored: %q", cut, v)
			}
			e.settled(wx, x)
			e.settled(wy, y)
		}
	}
}

// A platform token is stored masked; the original on its machine stays as it is.
func TestATokenIsMasked(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	secret := "key " + redact.Prefix + strings.Repeat("A", redact.BodyLen) + "\n"
	x.put(note, secret, e.now)
	e.sync(wx)
	if got := string(e.held(projectA, note).Content); got != "key "+redact.Mask+"\n" {
		t.Fatalf("stored %q", got)
	}
	e.sync(wy)
	e.settled(wx, x)
	if x.texts()[note] != secret || y.texts()[note] != "key "+redact.Mask+"\n" {
		t.Error("the original was replaced, or the copy is not the masked one")
	}
	if logs := strings.Join(e.logs.Take(), "\n"); strings.Contains(logs, "key ") {
		t.Errorf("content was logged: %s", logs)
	}
}

// Nothing the daemon says is believed unchecked, and one bad file does not stop the others.
func TestABadAnswerIsNotBelieved(t *testing.T) {
	bad := "-workspace/bad.md"
	for name, answer := range map[string]*daemonhost.Answer{
		"a wrong hash":       reply(200, map[string]any{"path": bad, "sha256": sha("other"), "modifiedAt": "2026-01-01T00:00:00Z", "content": "text"}),
		"another path":       reply(200, map[string]any{"path": note, "sha256": sha("text"), "modifiedAt": "2026-01-01T00:00:00Z", "content": "text"}),
		"no time":            reply(200, map[string]any{"path": bad, "sha256": sha("text"), "content": "text"}),
		"no content":         reply(200, map[string]any{"path": bad, "sha256": sha(""), "modifiedAt": "2026-01-01T00:00:00Z"}),
		"too much":           reply(200, map[string]any{"path": bad, "sha256": sha(strings.Repeat("x", 1<<20+1)), "modifiedAt": "2026-01-01T00:00:00Z", "content": strings.Repeat("x", 1<<20+1)}),
		"no UTF-8":           {Status: 200, Body: bytes.ReplaceAll(reply(200, map[string]any{"path": bad, "sha256": sha("\xff"), "modifiedAt": "2026-01-01T00:00:00Z", "content": "?"}).Body, []byte(`"?"`), []byte("\"\xff\""))},
		"no JSON":            {Status: 200, Body: []byte("<html>")},
		"an error":           refused(500, "X"),
		"404 without a code": reply(404, map[string]string{"message": "No such endpoint"}),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			v := newVolume()
			w := e.on("a", v)
			v.put(bad, "text", e.now)
			v.put(note, "good", e.now)
			v.before = func(_, path string) (*daemonhost.Answer, error) {
				if path == bad {
					return answer, nil
				}
				return nil, nil
			}
			err := e.svc.Sync(context.Background(), w)
			if err == nil || !strings.Contains(err.Error(), "1 of 2 memory files were not synced, the first is "+bad) {
				t.Fatalf("answered %v", err)
			}
			if string(e.held(projectA, note).Content) != "good" || e.count("project_memory_file") != 1 {
				t.Error("the good file is not the one that is held")
			}
		})
	}
}

// A list that cannot be believed changes nothing; one with a wrong entry leaves that path alone.
func TestABadListIsNotBelieved(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	w := e.on("a", v)
	v.put(note, "text", e.now)
	e.sync(w)
	many := make([]map[string]any, 1001)
	for i := range many {
		many[i] = map[string]any{"path": fmt.Sprintf("f/%d.md", i), "sha256": sha("x"), "size": 1, "modifiedAt": "2026-01-01T00:00:00Z"}
	}
	for name, a := range map[string]*daemonhost.Answer{
		"no volume":  reply(200, map[string]any{"volumeId": "x", "complete": true, "files": []any{}}),
		"the nil id": reply(200, map[string]any{"volumeId": uuid.Nil, "complete": true, "files": []any{}}),
		"no files":   reply(200, map[string]any{"volumeId": v.id, "complete": true}),
		"too many":   reply(200, map[string]any{"volumeId": v.id, "complete": true, "files": many}),
		"a 503":      refused(503, "X"),
	} {
		v.before = func(string, string) (*daemonhost.Answer, error) { return a, nil }
		if err := e.svc.Sync(context.Background(), w); err == nil {
			t.Errorf("%s: believed", name)
		}
	}
	entry := func(path, sha string, size int, at string) map[string]any {
		return map[string]any{"path": path, "sha256": sha, "size": size, "modifiedAt": at}
	}
	good := "2026-01-01T00:00:00Z"
	for name, f := range map[string]map[string]any{
		"a path that climbs": entry("../note.md", sha("text"), 4, good),
		"no hash":            entry(note, "ABC", 4, good),
		"too large":          entry(note, sha("text"), 1<<20+1, good),
		"no time":            entry(note, sha("text"), 4, "yesterday"),
		"a wrong type":       {"path": note, "sha256": 1},
	} {
		v.before = func(string, string) (*daemonhost.Answer, error) {
			return reply(200, map[string]any{"volumeId": v.id, "complete": true, "files": []any{f}, "skipped": []any{}}), nil
		}
		v.took()
		e.sync(w)
		if calls := v.took(); len(calls) != 1 || e.held(projectA, note).DeletedAt != nil {
			t.Errorf("%s: %v", name, calls)
		}
	}
}

// Five lost texts are kept, the newest.
func TestTheLastFiveVersionsAreKept(t *testing.T) {
	e := newEnv(t)
	x, y := newVolume(), newVolume()
	wx, wy := e.on("a", x), e.on("a", y)
	for i := range 7 {
		x.put(note, fmt.Sprintf("x%d", i), e.now.Add(-time.Second))
		y.put(note, fmt.Sprintf("y%d", i), e.now)
		e.sync(wx)
		e.sync(wy)
		e.sync(wx)
	}
	if got := e.versions(projectA, note); !slices.Equal(got, []string{"x6", "x5", "x4", "x3", "x2"}) {
		t.Errorf("the versions are %q", got)
	}
}

// Two syncs of a project never run at the same time, in one process or in two; the one that waits in the
// process holds no database connection, and no lock is left behind.
func TestOneSyncPerProjectAtATime(t *testing.T) {
	e := newEnv(t)
	other := projectmemory.New(&projectmemory.Service{DB: e.db, Daemon: e, Repositories: e.repos, Now: func() time.Time { return e.now }})
	var mu sync.Mutex
	running, most := 0, 0
	slow := func(method, _ string) (*daemonhost.Answer, error) {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return nil, nil
	}
	var wg sync.WaitGroup
	for i := range 6 {
		v := newVolume()
		v.before = slow
		w := e.on("a", v)
		svc := []*projectmemory.Service{e.svc, other}[i%2]
		wg.Go(func() {
			if err := svc.Sync(context.Background(), w); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if most != 1 {
		t.Errorf("%d syncs ran at a time", most)
	}

	// A sync that hangs is left by the one that waits for it, when its time is up.
	v, release, entered := newVolume(), make(chan struct{}), make(chan struct{})
	v.before = func(string, string) (*daemonhost.Answer, error) {
		close(entered)
		<-release
		return nil, errors.New("gone")
	}
	hung, waits := e.on("a", v), e.on("a", newVolume())
	wg.Go(func() { _ = e.svc.Sync(context.Background(), hung) })
	<-entered
	before := e.db.Stat().AcquiredConns()
	for _, svc := range []*projectmemory.Service{e.svc, other} {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := svc.Sync(ctx, waits)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the one that waits: %v", err)
		}
	}
	if before != 1 {
		t.Errorf("%d connections are in use", before)
	}
	close(release)
	wg.Wait()
	e.sync(waits)
	// The pool closes the connection of the one that gave up in the background.
	for deadline := time.Now().Add(5 * time.Second); e.db.Stat().AcquiredConns() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections are still in use", e.db.Stat().AcquiredConns())
		}
	}
}

// A nudge syncs, any number that wait are one sync, another topic is none, and the socket never waits.
func TestNudges(t *testing.T) {
	e := newEnv(t)
	v := newVolume()
	w := e.on("a", v)
	entered, release := make(chan struct{}, 10), make(chan struct{})
	v.before = func(method, path string) (*daemonhost.Answer, error) {
		if path == "" {
			entered <- struct{}{}
			<-release
		}
		return nil, nil
	}
	n := e.svc.Nudges()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.Run(ctx); close(done) }()
	nudge := func(topic string) {
		n.DaemonFrame(w, daemonproto.WorkspaceChanged{WorkspaceID: daemonproto.S("another"), Topic: daemonproto.S(topic)})
	}
	n.DaemonFrame(w, daemonproto.Ack{})
	nudge("COMMANDS")
	nudge("memory")
	<-entered
	for range 100 {
		nudge("memory") // while the first runs
	}
	release <- struct{}{}
	<-entered
	release <- struct{}{}
	select {
	case <-entered:
		t.Error("a hundred nudges were more than one sync")
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("it did not stop")
	}
}

// Over a real control socket and its tunnel: the daemon's frame has its files stored.
func TestADaemonsFrameSyncs(t *testing.T) {
	run := testkit.Start(t)
	repos := &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{"a": {ID: "a", Name: "a", ProjectID: projectA}}}
	svc := projectmemory.New(&projectmemory.Service{DB: run.Deps.DB, Daemon: run.Deps.Daemons.Client, Repositories: repos})
	n := svc.Nudges()
	run.Deps.Daemons.Registry.Listen(n)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	w, err := store.New(run.Deps.DB).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "a"})
	if err != nil {
		t.Fatal(err)
	}
	v := newVolume()
	v.put(note, "text", time.Now())
	d := &daemontest.Daemon{Base: run.URL, WorkspaceID: fmt.Sprint(w.ID), Bearer: run.Idp.Mint(t, "qits:system"),
		API: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			req := daemonhost.Request{Method: r.Method, Path: strings.TrimPrefix(r.URL.Path, daemonhost.ContainerBase(w.ID)), Query: r.URL.Query()}
			a, _ := v.do(req)
			rw.WriteHeader(a.Status)
			_, _ = rw.Write(a.Body)
		})}
	d.Connect(t)
	d.Next(t)
	d.Send(t, daemonproto.WorkspaceChanged{WorkspaceID: daemonproto.S("ws"), Topic: daemonproto.S("memory")})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		f, err := store.New(run.Deps.DB).GetProjectMemoryFile(ctx,
			store.GetProjectMemoryFileParams{ProjectID: uuid.MustParse(projectA), Path: note})
		if err == nil && string(f.Content) == "text" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the file was never stored: %v", err)
		}
	}
}

// slugged gives the projects a and b their slugs, a being the platform's own.
func (e *env) slugged() {
	for id, slug := range map[string]string{"a": lifecycle.PlatformProject, "b": "nodes"} {
		r := e.repos.Byid[id]
		r.ProjectSlug = slug
		e.repos.Byid[id] = r
	}
}

// fill gives the workspace a directory, as its start does before it requests a container.
func (e *env) fill(id int64) int64 {
	e.t.Helper()
	if err := store.New(e.db).OpenWorkspaceDirectory(context.Background(), store.OpenWorkspaceDirectoryParams{ID: uuid.New(), WorkspaceID: id,
		Node: "lab", Directory: "/srv/ws", CreatedAt: e.now}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

const (
	qitsNote  = "-workspace-base-qits/note.md"
	nodesNote = "-workspace-base-nodes/note.md"
	baseNote  = "-workspace-base/note.md" // from before the filling, when it was every project's folder
)

// Workspaces of two projects on one volume: each project's memory stays in its folder, and what the other one
// held of the former folder does not get there.
func TestTwoProjectsShareAVolume(t *testing.T) {
	e := newEnv(t)
	e.slugged()
	// What nodes has from its own volume.
	own := newVolume()
	own.put(nodesNote, "nodes' new", e.now)
	own.put(baseNote, "nodes' former", e.now)
	own.put(qitsNote, "what nodes noted in a checkout of qits", e.now)
	e.sync(e.on("b", own))

	shared := newVolume()
	shared.put(qitsNote, "qits' new", e.now)
	shared.put(baseNote, "qits' former", e.now)
	qits, nodes := e.fill(e.on("a", shared)), e.fill(e.on("b", shared))
	want := map[string]string{qitsNote: "qits' new", baseNote: "qits' former", nodesNote: "nodes' new"}
	for range 2 {
		e.sync(nodes)
		e.sync(qits)
		same(t, "the shared volume", shared.texts(), want)
	}
	for path, text := range map[string]string{baseNote: "nodes' former", qitsNote: "what nodes noted in a checkout of qits"} {
		if got := string(e.held(projectB, path).Content); got != text {
			t.Errorf("held for nodes at %s: %q", path, got)
		}
	}
	e.settled(nodes, shared)
	e.settled(qits, shared)

	// On another node both arrive, whoever is first; and a deletion there stays one.
	other := newVolume()
	qits2, nodes2 := e.fill(e.on("a", other)), e.fill(e.on("b", other))
	e.sync(nodes2)
	same(t, "the other node, after nodes", other.texts(), map[string]string{nodesNote: "nodes' new"})
	e.sync(qits2)
	same(t, "the other node", other.texts(), want)
	other.remove(nodesNote)
	delete(want, nodesNote)
	e.sync(nodes2)
	for range 2 {
		for _, w := range []int64{qits, nodes, qits2, nodes2} {
			e.sync(w)
		}
	}
	same(t, "the shared volume after the deletion", shared.texts(), want)
	same(t, "the other node after the deletion", other.texts(), want)
}

// Without the sharing every folder is synced, as before.
func TestAWorkspaceWithItsProjectsVolumeSyncsEveryFolder(t *testing.T) {
	e := newEnv(t)
	e.slugged()
	own := e.fill(e.on("b", nil))
	if _, err := e.db.Exec(context.Background(), "update workspace set project_agents = true where id = $1", own); err != nil {
		t.Fatal(err)
	}
	for _, w := range []int64{e.on("b", nil), own} {
		v := newVolume()
		e.volumes[w] = v
		v.put(fmt.Sprintf("-workspace-base/%d.md", w), "x", e.now)
		e.sync(w)
		e.held(projectB, fmt.Sprintf("-workspace-base/%d.md", w))
	}
}
