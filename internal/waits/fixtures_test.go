package waits

// Shared fixtures of the waits' database tests: the package's embedded
// Postgres, a fresh schema per test, and fakes of every port (Java
// FakeWaitSubjectResolver, FakeAgentWaitingReporter, FakeRecentEvents,
// RecordingLifecycleAnnouncer, RecordedHints).
//
// The binary's TestMain is in handlers_main_test.go (package waits_test). A
// test of package waits cannot import internal/testkit, which imports waits,
// so the database helper is its own here.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/migrations"
)

// database is a pool on a fresh schema with the service's migrations.
func database(t testing.TB) *db.Pool {
	t.Helper()
	url := pgtest.DSN(t)
	ctx := context.Background()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "t_" + hex.EncodeToString(b)
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "create schema "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "drop schema "+schema+" cascade")
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := db.Migrate(ctx, pool, migrations.FS, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	return pool
}

// --- fakes ----------------------------------------------------------------------------------

// recBus records what is published; Fail makes the next n publishes fail,
// Before runs inside the next publish of a matching event.
type recBus struct {
	mu     sync.Mutex
	events []eventstream.Event
	fail   int
	before func(e eventstream.Event) bool
	hook   func(e eventstream.Event)
}

func (b *recBus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	hook := b.hook
	if hook != nil && b.before(e) {
		b.hook = nil
	} else {
		hook = nil
	}
	if b.fail > 0 {
		b.fail--
		b.mu.Unlock()
		return "", errors.New("the bus is down")
	}
	b.mu.Unlock()
	if hook != nil {
		hook(e)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, e)
	return e.ID, nil
}

func (b *recBus) failNext(n int) { b.mu.Lock(); b.fail = n; b.mu.Unlock() }

func (b *recBus) beforeNext(match func(eventstream.Event) bool, hook func(eventstream.Event)) {
	b.mu.Lock()
	b.before, b.hook = match, hook
	b.mu.Unlock()
}

func (b *recBus) all() []eventstream.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.events)
}

// of are the events of name whose payload's waitId is waitID.
func (b *recBus) of(name string, waitID uuid.UUID) []eventstream.Event {
	var out []eventstream.Event
	for _, e := range b.all() {
		if e.Name == name && payloadWaitID(e.Payload) == waitID.String() {
			out = append(out, e)
		}
	}
	return out
}

func payloadWaitID(p any) string {
	switch v := p.(type) {
	case agentWaitOpened:
		return v.WaitID
	case agentWaitChanged:
		return v.WaitID
	case agentWaitClosed:
		return v.WaitID
	case deskWaitClosed:
		return v.WaitID
	case projectAgentWaitClosed:
		return v.WaitID
	case projectAgentWaitNotice:
		return v.WaitID
	}
	return ""
}

type fakeAgents struct {
	mu         sync.Mutex
	kicks      int
	reevaluate [][]uuid.UUID
	unheard    string // what UnheardLabel answers
}

func (a *fakeAgents) Kick() { a.mu.Lock(); a.kicks++; a.mu.Unlock() }
func (a *fakeAgents) Reevaluate(_ context.Context, ids []uuid.UUID) {
	a.mu.Lock()
	a.reevaluate = append(a.reevaluate, ids)
	a.mu.Unlock()
}
func (a *fakeAgents) UnheardLabel(store.AgentWorktree) string { return a.unheard }
func (a *fakeAgents) kicked() int                             { a.mu.Lock(); defer a.mu.Unlock(); return a.kicks }

type report struct {
	workID string
	Waiting
}

type fakeReporter struct {
	mu      sync.Mutex
	reports []report
}

func (r *fakeReporter) ReportWaiting(_ context.Context, workID string, w Waiting) error {
	r.mu.Lock()
	r.reports = append(r.reports, report{workID, w})
	r.mu.Unlock()
	return nil
}

func (r *fakeReporter) of(workID string) []Waiting {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Waiting
	for _, x := range r.reports {
		if x.workID == workID {
			out = append(out, x.Waiting)
		}
	}
	return out
}

func (r *fakeReporter) last(t *testing.T, workID string) Waiting {
	t.Helper()
	all := r.of(workID)
	if len(all) == 0 {
		t.Fatalf("nothing was relayed for %s", workID)
	}
	return all[len(all)-1]
}

// fakeResolver is Java FakeWaitSubjectResolver: scripted per ref; every
// other ref resolves to nothing.
type fakeResolver struct {
	mu       sync.Mutex
	answers  map[string]Resolved
	failures map[string]string
	missing  map[string]string
	asked    []string
	hooks    map[string]func()
}

func newResolver() *fakeResolver {
	return &fakeResolver{answers: map[string]Resolved{}, failures: map[string]string{}, missing: map[string]string{},
		hooks: map[string]func(){}}
}

func (f *fakeResolver) Resolve(_ context.Context, kind, ref string) (*Resolved, error) {
	f.mu.Lock()
	f.asked = append(f.asked, kind+" "+ref)
	hook := f.hooks[ref]
	delete(f.hooks, ref)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.missing[ref]; ok {
		return nil, NotFound(m)
	}
	if m, ok := f.failures[ref]; ok {
		return nil, errors.New(m)
	}
	if a, ok := f.answers[ref]; ok {
		return &a, nil
	}
	return nil, nil
}

// ResolveBranch is answered by what was scripted for <branch>@<project>.
func (f *fakeResolver) ResolveBranch(ctx context.Context, branch, project string) (*Resolved, error) {
	return f.Resolve(ctx, apigen.WaitSubjectKindBranch.String(), branch+"@"+project)
}

func (f *fakeResolver) answer(ref string, r Resolved) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.failures, ref)
	delete(f.missing, ref)
	f.answers[ref] = r
}

func (f *fakeResolver) fail(ref, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.answers, ref)
	delete(f.missing, ref)
	f.failures[ref] = msg
}

func (f *fakeResolver) notFound(ref, msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.answers, ref)
	delete(f.failures, ref)
	f.missing[ref] = msg
}

func (f *fakeResolver) onceOnResolve(ref string, hook func()) {
	f.mu.Lock()
	f.hooks[ref] = hook
	f.mu.Unlock()
}

func (f *fakeResolver) lookupsOf(ref string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.asked {
		if strings.Split(a, " ")[1] == ref {
			out = append(out, a)
		}
	}
	return out
}

func (f *fakeResolver) askedOfKind(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, a := range f.asked {
		if strings.Split(a, " ")[0] == kind {
			n++
		}
	}
	return n
}

// fakeRecent is Java FakeRecentEvents.
type fakeRecent struct {
	mu      sync.Mutex
	frames  []Frame
	askedAt []time.Time
	failure error
}

func (f *fakeRecent) Since(_ context.Context, name string, since time.Time) ([]Frame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.askedAt = append(f.askedAt, since)
	if f.failure != nil {
		return nil, f.failure
	}
	var out []Frame
	for _, fr := range f.frames {
		if fr.Name == name && !fr.OccurredAt.Before(since) {
			out = append(out, fr)
		}
	}
	slices.SortStableFunc(out, func(a, b Frame) int { return a.OccurredAt.Compare(*b.OccurredAt) })
	return out, nil
}

func (f *fakeRecent) add(id, name string, at time.Time, payload string) {
	f.mu.Lock()
	f.frames = append(f.frames, Frame{ID: id, Name: name, OccurredAt: &at, Payload: payload})
	f.mu.Unlock()
}

type hint struct {
	repo string
	row  int64
}

type fakeHints struct {
	mu   sync.Mutex
	seen []hint
}

func (h *fakeHints) AgentsChanged(repo string, row int64) {
	h.mu.Lock()
	h.seen = append(h.seen, hint{repo, row})
	h.mu.Unlock()
}

func (h *fakeHints) all() []hint { h.mu.Lock(); defer h.mu.Unlock(); return slices.Clone(h.seen) }

type fakeRepos struct {
	byID map[string]lifecycle.RepositoryWithProject
	down bool
}

func (f *fakeRepos) Find(_ context.Context, id string) (lifecycle.Repository, bool, error) {
	if f.down {
		return lifecycle.Repository{}, false, errors.New("connection refused")
	}
	r, ok := f.byID[id]
	return r.Repository, ok, nil
}

func (f *fakeRepos) FindWithProject(_ context.Context, id string) (lifecycle.RepositoryWithProject, bool, error) {
	r, ok := f.byID[id]
	return r, ok, nil
}

// --- the environment -------------------------------------------------------------------------

const (
	testRepo    = "00000000-0000-4000-8000-000000000013"
	testProject = "00000000-0000-4000-8000-00000000000e"
)

type env struct {
	t        *testing.T
	db       *db.Pool
	q        *store.Queries
	s        *Service
	bus      *recBus
	agents   *fakeAgents
	reporter *fakeReporter
	resolver *fakeResolver
	recent   *fakeRecent
	hints    *fakeHints
	repos    *fakeRepos
	logs     *logRecorder
}

// of is the project with the UUID, with a slug of its own.
func of(id uuid.UUID) project { return project{slug: "p-" + id.String()[:8], id: id} }

// inQits is the project qits, by whichever UUID.
func inQits(id uuid.UUID) project { return project{slug: "qits", id: id} }

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := database(t)
	e := &env{t: t, db: pool, q: store.New(pool), bus: &recBus{}, agents: &fakeAgents{}, reporter: &fakeReporter{},
		resolver: newResolver(), recent: &fakeRecent{}, hints: &fakeHints{}, logs: &logRecorder{},
		repos: &fakeRepos{byID: map[string]lifecycle.RepositoryWithProject{
			testRepo:     {ID: testRepo, Name: "invoices", ProjectID: testProject, MainBranch: "main"},
			memberRepoID: {ID: memberRepoID, Name: joinRepo, ProjectSlug: "qits", MainBranch: "main"}}}}
	e.s = e.service()
	return e
}

// service is a fresh Service over the env's database and fakes: a restart.
func (e *env) service() *Service {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	log = slog.New(teeHandler{log.Handler(), e.logs})
	return New(&Service{DB: e.db, Bus: e.bus, Hints: e.hints, Repositories: e.repos, Agents: e.agents,
		Reporter: e.reporter, WorkItems: &memberItems{}, Resolver: e.resolver, Recent: e.recent, Log: log,
		ProjectSlug: func(_ context.Context, id string) (string, error) { return of(uuid.MustParse(id)).slug, nil },
		// As the Java test profile: subject-retry-every PT0S, the look-back of 15 minutes.
		Settings: Settings{Lookback: 15 * time.Minute, SubjectRetryEvery: 0, SweepInterval: time.Hour}})
}

func (e *env) ctx() context.Context { return e.t.Context() }

// agent inserts an ACTIVE agent of testRepo with its own credential's
// subject, tok-workspace-agent-<id>.
func (e *env) agent(work string) uuid.UUID {
	e.t.Helper()
	id := uuid.New()
	workID, branch := work+"-"+id.String()[:8], "ticket/"+work
	a, err := e.q.InsertAgent(e.ctx(), store.InsertAgentParams{ID: id, RepositoryID: testRepo,
		WorkID: &workID, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		CreatedAt: time.Now()})
	if err != nil {
		e.t.Fatal(err)
	}
	a.CommissionedTokenSubject = ptr("tok-workspace-agent-" + id.String())
	if _, err := e.q.UpdateAgent(e.ctx(), agentUpdate(a)); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) row(id uuid.UUID) store.AgentWorktree {
	e.t.Helper()
	a, err := e.q.GetAgent(e.ctx(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) setAgent(id uuid.UUID, change func(a *store.AgentWorktree)) {
	e.t.Helper()
	a := e.row(id)
	change(&a)
	if _, err := e.q.UpdateAgent(e.ctx(), agentUpdate(a)); err != nil {
		e.t.Fatal(err)
	}
}

// slot inserts a workspace row of the agent's repository and puts the agent on it.
func (e *env) slot(id uuid.UUID) int64 {
	e.t.Helper()
	w, err := e.q.InsertSlot(e.ctx(), store.InsertSlotParams{RepositoryID: testRepo})
	if err != nil {
		e.t.Fatal(err)
	}
	e.setAgent(id, func(a *store.AgentWorktree) { a.WorkspaceID = &w.ID })
	return w.ID
}

func (e *env) wait(id uuid.UUID) store.AgentWait {
	e.t.Helper()
	w, err := e.q.GetWait(e.ctx(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

// projectIDs are the UUIDs the wait's row keeps: of its desk's and of its project agent's project.
func (e *env) projectIDs(id uuid.UUID) (ids [2]string) {
	e.t.Helper()
	if err := e.db.QueryRow(e.ctx(), `select coalesce(desk_project_id::text, ''), coalesce(project_agent_project_id::text, '')
		from agent_wait where id = $1`, id).Scan(&ids[0], &ids[1]); err != nil {
		e.t.Fatal(err)
	}
	return ids
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(e.ctx(), sql, args...); err != nil {
		e.t.Fatal(err)
	}
}

// expire backdates the wait's declaration by `by` and puts its expiry just past.
func (e *env) expire(id uuid.UUID, by time.Duration) {
	e.exec("update agent_wait set created_at = $2, expires_at = $3 where id = $1", id,
		time.Now().Add(-by).Add(-time.Second), time.Now().Add(-time.Second))
}

func (e *env) pending(id uuid.UUID) string { return deref(e.row(id).PendingText) }

// --- errors and selections ----------------------------------------------------------------

func status(err error) int {
	var w *Error
	if errors.As(err, &w) {
		return w.Status
	}
	return 0
}

// must(f())(t) is f's value; an error fails the test.
func must[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func sel(t *testing.T, event string, groups ...[]selection.Condition) *selection.Selection {
	t.Helper()
	s, err := selection.New(event, groups)
	if err != nil {
		t.Fatal(err)
	}
	return &s
}

func exact(path, value string) selection.Condition {
	return selection.Condition{Path: path, Op: selection.Exact, Value: value}
}

func group(cs ...selection.Condition) []selection.Condition { return cs }

func hours(n int) *jduration             { j := fromDuration(time.Duration(n) * time.Hour); return &j }
func minutes(n int) *jduration           { j := fromDuration(time.Duration(n) * time.Minute); return &j }
func timeout(d time.Duration) *jduration { j := fromDuration(d); return &j }

func decl(label string, s *selection.Selection, to *jduration) Declaration {
	d := Declaration{Selection: s, Timeout: to}
	if label != "" {
		d.Label = &label
	}
	return d
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t
}

func tp(t time.Time) *time.Time { return &t }

func contains(t *testing.T, s, part string) {
	t.Helper()
	if !strings.Contains(s, part) {
		t.Fatalf("%q does not contain %q", s, part)
	}
}

func eq[T comparable](t *testing.T, got, want T, what ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", fmt.Sprint(what...), got, want)
	}
}

// --- the log ---------------------------------------------------------------------------------

// logRecorder keeps every log line: its message and its attributes, as
// "message key=value …".
type logRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (l *logRecorder) all() []string { l.mu.Lock(); defer l.mu.Unlock(); return slices.Clone(l.lines) }

// with are the lines whose message is msg.
func (l *logRecorder) with(msg string) []string {
	var out []string
	for _, line := range l.all() {
		if line == msg || strings.HasPrefix(line, msg+" ") {
			out = append(out, line)
		}
	}
	return out
}

type teeHandler struct {
	slog.Handler
	rec *logRecorder
}

func (h teeHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h teeHandler) Handle(ctx context.Context, r slog.Record) error {
	line := r.Message
	r.Attrs(func(a slog.Attr) bool {
		line += " " + a.Key + "=" + a.Value.String()
		return true
	})
	h.rec.mu.Lock()
	h.rec.lines = append(h.rec.lines, line)
	h.rec.mu.Unlock()
	if h.Handler.Enabled(ctx, r.Level) {
		return h.Handler.Handle(ctx, r)
	}
	return nil
}

func (h teeHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return teeHandler{h.Handler.WithAttrs(as), h.rec}
}

func (h teeHandler) WithGroup(n string) slog.Handler {
	return teeHandler{h.Handler.WithGroup(n), h.rec}
}
