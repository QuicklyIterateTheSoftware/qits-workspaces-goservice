package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// env is the agent machinery over a fresh database and fakes of its peers:
// Java AgentServiceTest's FakeAgentDaemon, FakeTargetPlacement,
// FakeRepositoryLookup, FakeCredentialCommissioner, FakeAgentWaitingReporter
// and FakeWorkItemBlocker.
type env struct {
	t        *testing.T
	svc      *agents.Service
	db       *db.Pool
	q        *store.Queries
	life     *fakeLife
	daemon   *fakeDaemon
	tokens   *fakeTokens
	projects *fakeProjects
	repos    *lt.Repos
	bus      *testkit.Bus
	logs     *testkit.LogRecords
	cancel   context.CancelFunc
}

const (
	repoID    = lt.RepoID
	projectID = lt.ProjectID
)

func newEnv(t *testing.T, change ...func(*config.Agents)) *env {
	t.Helper()
	return newEnvReading(t, nil, change...)
}

// newEnvReading is newEnv whose service looks repositories up in repos
// instead of the fake (nil: the fake).
func newEnvReading(t *testing.T, repos lifecycle.Repositories, change ...func(*config.Agents)) *env {
	t.Helper()
	return newEnvWith(t, func(s *agents.Service) {
		if repos != nil {
			s.Repositories = repos
		}
	}, change...)
}

// newEnvWith is newEnv whose service prepare changes before it runs. A peer
// is replaced here and not on the running service, whose passes read it.
func newEnvWith(t *testing.T, prepare func(s *agents.Service), change ...func(*config.Agents)) *env {
	t.Helper()
	settings := config.AgentDefaults()
	// Passes run when a test asks for one (Reconcile) or a dispatch kicks.
	settings.SweepInterval = time.Hour
	settings.ActivitySweepInterval = time.Hour
	settings.StandingReconcileInterval = time.Hour
	// A turn goes out in the pass that finds it (settle_test.go has the wait).
	settings.SettleBeforeTurn = 0
	for _, c := range change {
		c(&settings)
	}
	pool := testkit.Database(t)
	e := &env{t: t, db: pool, q: store.New(pool), bus: &testkit.Bus{}, logs: &testkit.LogRecords{}, daemon: newDaemon(), tokens: &fakeTokens{},
		projects: newProjects(),
		repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
			repoID:  {ID: repoID, Name: "invoices", ProjectID: projectID, ProjectSlug: "qits", MainBranch: "main"},
			"other": {ID: "other", Name: "ledger", ProjectID: "00000000-0000-4000-8000-0000000000ff", ProjectSlug: "ledger", MainBranch: "main"},
		}}}
	e.life = &fakeLife{q: e.q, room: 100}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	e.svc = agents.New(&agents.Service{Settings: settings, Domain: "example.test", DB: pool, Lifecycle: e.life,
		Repositories: e.repos, Projects: e.projects, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus, Log: e.logs.Logger(log.Handler())})
	prepare(e.svc)
	var startup *watchedProjects
	if e.svc.Projects != nil {
		startup = &watchedProjects{Projects: e.svc.Projects, listed: make(chan struct{})}
		e.svc.Projects = startup
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	e.svc.Run(ctx)
	t.Cleanup(func() {
		cancel()
		e.svc.Wait()
	})
	if startup != nil {
		// The startup standing pass is over before the test begins: it retires a standing agent
		// that a test inserts and no project declares (qits-5050). It holds the lock as it lists.
		await(t, startup.listed, "the startup standing pass never read the project list")
		e.svc.AwaitStandingPass()
	}
	e.idle()
	return e
}

// watchedProjects closes listed at the first ListProjects.
type watchedProjects struct {
	agents.Projects
	once   sync.Once
	listed chan struct{}
}

func (p *watchedProjects) ListProjects(ctx context.Context) ([]agents.ProjectDecl, error) {
	p.once.Do(func() { close(p.listed) })
	return p.Projects.ListProjects(ctx)
}

// idle waits for the scheduler, the frame sink and the slot starts.
func (e *env) idle() {
	e.t.Helper()
	if !e.svc.AwaitIdle(10 * time.Second) {
		e.t.Fatal("the scheduler never went idle")
	}
}

// pass is one scheduler pass, then idle.
func (e *env) pass() {
	e.t.Helper()
	e.idle()
	e.svc.Reconcile(context.Background())
	e.idle()
}

func (e *env) dispatch(workID, instruction string) agents.Dispatch {
	e.t.Helper()
	d, err := e.dispatchErr(workID, instruction)
	if err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	return d
}

func (e *env) dispatchErr(workID, instruction string) (agents.Dispatch, error) {
	r := agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/" + workID, WorkID: workID, EntityID: &workID,
		TicketID: &workID, Facts: &agents.Facts{Title: ptr("A title"), Status: ptr("REFINED")}}
	if instruction != "" {
		r.Instruction = &instruction
	}
	return e.svc.Dispatch(context.Background(), r)
}

func (e *env) row(id string) store.AgentWorktree {
	e.t.Helper()
	a, err := e.q.GetAgent(context.Background(), uuid.MustParse(id))
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) setAgent(id string, change func(a *store.AgentWorktree)) {
	e.t.Helper()
	a := e.row(id)
	change(&a)
	if _, err := e.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) workspace(id int64) store.Workspace {
	e.t.Helper()
	w, err := e.q.GetWorkspace(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func (e *env) setWorkspace(id int64, change func(w *store.Workspace)) {
	e.t.Helper()
	w := e.workspace(id)
	change(&w)
	if _, err := e.q.UpdateWorkspace(context.Background(), updateOf(w)); err != nil {
		e.t.Fatal(err)
	}
}

// slot is a new ACTIVE slot of the repository with runtime status runtime.
func (e *env) slot(runtime string) int64 { return e.slotOf(repoID, runtime) }

func (e *env) slotOf(repository, runtime string) int64 {
	e.t.Helper()
	w, err := e.q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: repository})
	if err != nil {
		e.t.Fatal(err)
	}
	e.setWorkspace(w.ID, func(w *store.Workspace) {
		w.RuntimeStatus = runtime
		if runtime == apigen.WorkspaceRuntimeStatusQueued.String() {
			l := uuid.New()
			w.LeaseID = &l
		}
	})
	return w.ID
}

// leaseWaits keeps CreateSlot from opening a new workspace, so a regular agent stays QUEUED
// when no reusable slot exists for its repository.
func (e *env) leaseWaits() int64 {
	e.life.mu.Lock()
	e.life.createErr = errors.New("no slot available")
	e.life.mu.Unlock()
	return e.slotOf("other", apigen.WorkspaceRuntimeStatusQueued.String())
}

// up makes the slot RUNNING with a live daemon.
func (e *env) up(slot int64) {
	e.t.Helper()
	e.setWorkspace(slot, func(w *store.Workspace) {
		w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
		if w.ContainerID == nil && !w.Adhoc {
			c := uuid.New()
			home := apigen.WorkspaceHomeNodes.String()
			w.ContainerID, w.Home = &c, &home
			if w.Node == nil {
				node := "node-1"
				w.Node = &node
			}
		}
	})
	e.daemon.setLive(slot, true)
}

// placed dispatches an agent onto a fresh slot whose daemon is up, and
// starts it: the agent is RUNNING and started.
func (e *env) placed(workID, instruction string) (string, int64) {
	e.t.Helper()
	d := e.dispatch(workID, instruction)
	if d.Agent.WorkspaceRowID == nil {
		e.t.Fatalf("the agent was not placed: %+v", d.Agent)
	}
	slot := *d.Agent.WorkspaceRowID
	e.up(slot)
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(d.Agent.AgentID)) {
		e.t.Fatalf("the agent was not started: %+v", e.row(d.Agent.AgentID))
	}
	return d.Agent.AgentID, slot
}

// events are the names published so far.
func (e *env) events() []string {
	var out []string
	for _, ev := range e.bus.Snapshot() {
		out = append(out, ev.Name)
	}
	return out
}

// deferrals are what the clean-up left for now, with the agent and the reason.
func (e *env) deferrals() []map[string]any {
	return append(e.logs.With("cleanup leaves an agent for now: "), e.logs.With("retired standing workspace cleanup deferred: ")...)
}

// stoppedAgents are the agents that were stopped, with who did it in the message.
func (e *env) stoppedAgents() []map[string]any { return e.logs.With(" stopped by ") }

// payloads are the payloads of the events named name, as maps.
func (e *env) payloads(name string) []map[string]any {
	var out []map[string]any
	for _, ev := range e.bus.Snapshot() {
		if ev.Name != name {
			continue
		}
		raw, _ := json.Marshal(ev.Payload)
		m := map[string]any{}
		_ = json.Unmarshal(raw, &m)
		out = append(out, m)
	}
	return out
}

func updateOf(w store.Workspace) store.UpdateWorkspaceParams { return w.UpdateParams() }

func ptr[T any](v T) *T { return &v }

func refusal(t *testing.T, err error, status int) *lifecycle.Refusal {
	t.Helper()
	r, ok := lifecycle.AsRefusal(err)
	if !ok || r.Status != status {
		t.Fatalf("want a %d refusal, got %v", status, err)
	}
	return r
}

// --- fakes ---------------------------------------------------------------------------------------

// fakeLife is the workspace lifecycle: slots are real rows, starts and
// stops are recorded.
type fakeLife struct {
	q         *store.Queries
	mu        sync.Mutex
	created   []int64
	starts    []int64
	stops     []int64
	discards  []int64
	removed   []string
	createErr error
	// The ad-hoc verbs' calls; startErr is what StartAdhoc answers, stopErr StopAdhoc and Stop.
	adhocStarts, adhocStops, adhocDiscards []int64
	startErr, stopErr                      error
	room                                   int // what WorkerRoom answers, with roomErr
	roomErr, discardErr                    error
	renews                                 []int64
	renewErr                               error
	late                                   bool // what AwaitsLateDaemon answers of a FAILED row
	applyGrant                             func(context.Context, int64) (lifecycle.WorkerMemoryApplyResult, error)
	claimStandby                           func(context.Context, string, string) (store.Workspace, bool, error)
}

// columnsOf are the columns of a repository's store.Repository.Key, as the lifecycle writes them.
func columnsOf(key string) (id string, project, name *string) {
	if p, n, named := strings.Cut(key, "/"); named {
		return "", &p, &n
	}
	return key, nil, nil
}

func (f *fakeLife) CreateSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	f.mu.Lock()
	err := f.createErr
	f.mu.Unlock()
	if err != nil {
		return store.Workspace{}, err
	}
	id, project, name := columnsOf(repositoryID)
	w, err := f.q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: id, RepositoryProject: project, RepositoryName: name})
	if err == nil {
		f.mu.Lock()
		f.created = append(f.created, w.ID)
		f.mu.Unlock()
	}
	return w, err
}

func (f *fakeLife) CreateStandingSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	f.mu.Lock()
	err := f.createErr
	f.mu.Unlock()
	if err != nil {
		return store.Workspace{}, err
	}
	id, project, name := columnsOf(repositoryID)
	w, err := f.q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: id, RepositoryProject: project, RepositoryName: name})
	if err == nil {
		f.mu.Lock()
		f.created = append(f.created, w.ID)
		f.mu.Unlock()
	}
	return w, err
}

func (f *fakeLife) CreateProjectSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	f.mu.Lock()
	err := f.createErr
	f.mu.Unlock()
	if err != nil {
		return store.Workspace{}, err
	}
	id, project, name := columnsOf(repositoryID)
	w, err := f.q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: id, RepositoryProject: project, RepositoryName: name})
	if err == nil {
		f.mu.Lock()
		f.created = append(f.created, w.ID)
		f.mu.Unlock()
	}
	return w, err
}

func (f *fakeLife) CreateWorkerSlot(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, error) {
	w, err := f.CreateStandingSlot(ctx, repositoryID)
	if err != nil {
		return w, err
	}
	moving, err := f.q.LockWorkersMovingWith(ctx, worker)
	for _, m := range moving {
		if err == nil {
			_, err = f.q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &w.ID, AgentID: m.AgentID})
		}
	}
	return w, err
}

func (f *fakeLife) WorkerRoom(context.Context, string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.room, f.roomErr
}

func (f *fakeLife) ReconcileWorkerMemory(context.Context, int64) {}

func (f *fakeLife) WorkerMemorySnapshot(context.Context, uuid.UUID) (lifecycle.WorkerMemorySnapshot, error) {
	return lifecycle.WorkerMemorySnapshot{}, nil
}

func (f *fakeLife) ApplyWorkerMemoryGrant(ctx context.Context, workspaceID int64) (lifecycle.WorkerMemoryApplyResult, error) {
	f.mu.Lock()
	fn := f.applyGrant
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, workspaceID)
	}
	return lifecycle.WorkerMemoryApplyResult{Applied: true}, nil
}

func (f *fakeLife) Start(_ context.Context, id int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, id)
	return "", nil
}

func (f *fakeLife) AwaitsLateDaemon(w store.Workspace) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.late && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String()
}

func (f *fakeLife) RenewOnNodes(ctx context.Context, id int64, _ string) (bool, error) {
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return false, err
	}
	if w.LeaseID != nil || w.ContainerID == nil || w.Node == nil {
		return false, nil
	}
	f.mu.Lock()
	f.renews = append(f.renews, id)
	renewErr := f.renewErr
	f.mu.Unlock()
	return true, renewErr
}

func (f *fakeLife) Stop(ctx context.Context, id int64, _ string) error {
	f.mu.Lock()
	f.stops = append(f.stops, id)
	stopErr := f.stopErr
	f.mu.Unlock()
	if stopErr != nil {
		return stopErr
	}
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return err
	}
	w.RuntimeStatus, w.LeaseID, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil, nil
	w.RecreateRequestedAt, w.RecreateRequestedBy = nil, nil // as the lifecycle's stop does
	_, err = f.q.UpdateWorkspace(ctx, updateOf(w))
	return err
}

func (f *fakeLife) Discard(ctx context.Context, id int64, result string) error {
	f.mu.Lock()
	discardErr := f.discardErr
	if discardErr == nil {
		f.discards = append(f.discards, id)
	}
	f.mu.Unlock()
	if discardErr != nil {
		return discardErr
	}
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return err
	}
	now := time.Now()
	w.Status, w.RuntimeStatus, w.ResolvedAt, w.Result = apigen.WorkspaceStatusAbandoned.String(), apigen.WorkspaceRuntimeStatusStopped.String(), &now, &result
	_, err = f.q.UpdateWorkspace(ctx, updateOf(w))
	return err
}

func (f *fakeLife) AnnounceRemoved(_ context.Context, rowID int64, _, why string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, fmt.Sprintf("%d:%s", rowID, why))
}

func (f *fakeLife) CreateAdhocSlot(ctx context.Context, repositoryID, leader string, admin bool) (store.Workspace, error) {
	return f.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: repositoryID, Leader: leader, AdminAgents: admin})
}

func (f *fakeLife) CreateAdhocSlotOnNodes(ctx context.Context, repositoryID, leader string) (store.Workspace, error) {
	return f.q.InsertNodeAdhocSlot(ctx, store.InsertNodeAdhocSlotParams{RepositoryID: repositoryID, Leader: leader})
}

func (f *fakeLife) ClaimStandbyForAdhoc(ctx context.Context, repositoryID, leader string) (store.Workspace, bool, error) {
	if f.claimStandby != nil {
		return f.claimStandby(ctx, repositoryID, leader)
	}
	return store.Workspace{}, false, nil
}

// StartAdhoc leaves a live lease or node placement alone, else gives the row a new one.
func (f *fakeLife) StartAdhoc(ctx context.Context, id int64) (store.Workspace, error) {
	f.mu.Lock()
	f.adhocStarts = append(f.adhocStarts, id)
	err := f.startErr
	f.mu.Unlock()
	if err != nil {
		return store.Workspace{}, err
	}
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return w, err
	}
	if w.Home != nil && *w.Home == apigen.WorkspaceHomeNodes.String() {
		if w.ContainerID != nil && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
			return w, nil
		}
		if w.ContainerID == nil {
			w.ContainerID = ptr(uuid.New())
		}
		w.Node = ptr("ws-proof")
		w.RuntimeStatus = apigen.WorkspaceRuntimeStatusProvisioning.String()
		if _, err := f.q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
			return w, err
		}
		return f.q.GetWorkspace(ctx, id)
	}
	if w.LeaseID != nil && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
		return w, nil
	}
	w.LeaseID, w.RuntimeStatus, w.QueuedAt = ptr(uuid.New()), apigen.WorkspaceRuntimeStatusQueued.String(), ptr(time.Now())
	if _, err := f.q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
		return w, err
	}
	return f.q.GetWorkspace(ctx, id)
}

func (f *fakeLife) StopAdhoc(ctx context.Context, id int64, _ string) error {
	f.mu.Lock()
	f.adhocStops = append(f.adhocStops, id)
	stopErr := f.stopErr
	f.mu.Unlock()
	if stopErr != nil {
		return stopErr
	}
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return err
	}
	w.RuntimeStatus, w.LeaseID, w.CommissionedTokenID, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil, nil
	_, err = f.q.UpdateWorkspace(ctx, updateOf(w))
	return err
}

func (f *fakeLife) DiscardAdhoc(ctx context.Context, id int64, result string, byLeader bool) error {
	f.mu.Lock()
	f.adhocDiscards = append(f.adhocDiscards, id)
	f.mu.Unlock()
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return err
	}
	w.Status, w.RuntimeStatus, w.LeaseID, w.ResolvedAt, w.Result = apigen.WorkspaceStatusAbandoned.String(), apigen.WorkspaceRuntimeStatusStopped.String(), nil, ptr(time.Now()), &result
	if byLeader {
		w.RemovedByLeaderAt = w.ResolvedAt
	}
	_, err = f.q.UpdateWorkspace(ctx, updateOf(w))
	return err
}

func (f *fakeLife) Logins() *lifecycle.Logins { return nil }

func (f *fakeLife) read(fn func(f *fakeLife)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// call is one call into a daemon.
type call struct {
	row    int64
	method string
	path   string
	query  string
	body   map[string]any
	within time.Duration // the time the caller gave it, 0 without a limit
}

// fakeDaemon is the workspace daemons: which are connected, and what they
// answer. A start answers a command id and session; any other call 200.
type fakeDaemon struct {
	mu     sync.Mutex
	live   map[int64]bool
	calls  []call
	answer func(c call) (*daemonhost.Answer, error)
	n      int
}

func newDaemon() *fakeDaemon { return &fakeDaemon{live: map[int64]bool{}} }

func (d *fakeDaemon) setLive(row int64, live bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live[row] = live
}

func (d *fakeDaemon) Live(row int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.live[row]
}

func (d *fakeDaemon) Do(ctx context.Context, row int64, r daemonhost.Request) (*daemonhost.Answer, error) {
	c := call{row: row, method: r.Method, path: r.Path, query: r.Query.Encode()}
	if at, ok := ctx.Deadline(); ok {
		c.within = time.Until(at)
	}
	if r.Body != nil {
		raw, _ := json.Marshal(r.Body)
		_ = json.Unmarshal(raw, &c.body)
	}
	d.mu.Lock()
	live := d.live[row]
	d.calls = append(d.calls, c)
	d.n++
	n := d.n
	answer := d.answer
	d.mu.Unlock()
	if !live {
		return nil, daemonhost.ErrNoTunnel
	}
	if answer != nil {
		if a, err := answer(c); a != nil || err != nil {
			return a, err
		}
	}
	if r.Method == http.MethodPost && r.Path == daemonhost.AgentWorktrees {
		state := ""
		if c.body["instructionId"] != nil {
			state = `,"instructionState":"TAKEN"`
		}
		return &daemonhost.Answer{Status: 200, Body: fmt.Appendf(nil, `{"commandId":"cmd-%d","sessionId":"session-1","launched":true%s}`, n, state)}, nil
	}
	if c.body["messageId"] != nil {
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"delivered":true,"state":"TAKEN"}`)}, nil
	}
	if strings.HasSuffix(r.Path, "/"+daemonhost.VerbCleanupCheck) {
		if c.query == "whole=true" {
			return &daemonhost.Answer{Status: 200, Body: []byte(`{"clean":true,"dirty":[],"unpushed":[],"inRelease":[],"whole":true}`)}, nil
		}
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"clean":true,"dirty":[],"unpushed":[],"inRelease":[]}`)}, nil
	}
	return &daemonhost.Answer{Status: 200, Body: []byte(`{}`)}, nil
}

func (d *fakeDaemon) on(answer func(c call) (*daemonhost.Answer, error)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answer = answer
}

// callsTo are the calls whose path ends in suffix ("" for every call).
func (d *fakeDaemon) callsTo(method, suffix string) []call {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []call
	for _, c := range d.calls {
		if c.method == method && strings.HasSuffix(c.path, suffix) {
			out = append(out, c)
		}
	}
	return out
}

func (d *fakeDaemon) starts() []call { return d.callsTo(http.MethodPost, daemonhost.AgentWorktrees) }

func (d *fakeDaemon) turns() []string {
	var out []string
	for _, c := range d.callsTo(http.MethodPost, "/"+daemonhost.VerbTurn) {
		out = append(out, fmt.Sprint(c.body["text"]))
	}
	return out
}

func (d *fakeDaemon) forget() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = nil
}

func answer(status int, body string) *daemonhost.Answer {
	return &daemonhost.Answer{Status: status, Body: []byte(body)}
}

// fakeTokens is qits-idp's agent tokens. As qits-idp does, a second
// commission of an agent's token is a new token with a new id, and one of a
// standing agent's rotates its token in place: the same id, a new value.
type fakeTokens struct {
	mu         sync.Mutex
	minted     map[string][]string
	admin      map[string]bool // of the last commission
	commission map[string]int
	deleted    []string
	revoked    []string
	fail       bool
	revokeFail bool
	projects   []string // of the workspace agents' commissions
	people     []string // the user ids of the same commissions
	gone       string   // the user id of a person who was deleted
	// projectAsks are the project agents' commissions: kind, context, project, entity.
	projectAsks [][]string
	// named are the agent ids of the standing and project agents' commissions.
	named    []string
	onMint   func(agentID string)
	onRevoke func(tokenID string)
}

// nth counts the commissions of key: "" for the first, "-2" for the second.
func (f *fakeTokens) nth(key string) string {
	if f.commission == nil {
		f.commission = map[string]int{}
	}
	f.commission[key]++
	if n := f.commission[key]; n > 1 {
		return fmt.Sprintf("-%d", n)
	}
	return ""
}

func (f *fakeTokens) CommissionAgent(_ context.Context, agentID, project string, gitRefs []string, admin bool, userID string) (lifecycle.Token, error) {
	f.mu.Lock()
	hook := f.onMint
	f.mu.Unlock()
	if hook != nil {
		hook(agentID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.projects = append(f.projects, project)
	f.people = append(f.people, userID)
	if f.fail {
		return lifecycle.Token{}, errors.New("qits-idp answered 503")
	}
	if userID != "" && f.gone == userID {
		return lifecycle.Token{}, fmt.Errorf("%w: qits-idp answered 409", lifecycle.ErrPersonGone)
	}
	if f.minted == nil {
		f.minted = map[string][]string{}
	}
	if f.admin == nil {
		f.admin = map[string]bool{}
	}
	f.minted[agentID], f.admin[agentID] = gitRefs, admin
	n := f.nth(agentID)
	return lifecycle.Token{ID: "tok-" + agentID + n, Value: "secret-" + agentID + n, Subject: "agent-" + agentID}, nil
}

func (f *fakeTokens) CommissionStandingAgent(_ context.Context, agentID, slug, project, name string, gitRefs []string) (lifecycle.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return lifecycle.Token{}, errors.New("qits-idp answered 503")
	}
	if f.minted == nil {
		f.minted = map[string][]string{}
	}
	key := slug + "-" + name
	f.named = append(f.named, agentID)
	f.minted[key] = append([]string(nil), gitRefs...)
	f.projects = append(f.projects, project)
	return lifecycle.Token{ID: "tok-sa-" + key, Value: "secret-sa-" + key + f.nth(key), Subject: "tok-project-agent-" + key}, nil
}

func (f *fakeTokens) CommissionProjectAgent(_ context.Context, agentID, kind, contextID, projectID, entityID string) (lifecycle.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return lifecycle.Token{}, errors.New("qits-idp answered 503")
	}
	key := kind + "-" + contextID
	f.named = append(f.named, agentID)
	f.projectAsks = append(f.projectAsks, []string{kind, contextID, projectID, entityID})
	n := f.nth(key)
	return lifecycle.Token{ID: "tok-pa-" + key + n, Value: "secret-pa-" + key + n, Subject: "tok-" + key + n}, nil
}

func (f *fakeTokens) SyncTokenGitRefs(_ context.Context, tokenID string, gitRefs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("qits-idp answered 503")
	}
	if f.minted == nil {
		f.minted = map[string][]string{}
	}
	f.minted[tokenID] = append([]string(nil), gitRefs...)
	return nil
}

func (f *fakeTokens) Delete(_ context.Context, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, id)
}

func (f *fakeTokens) Revoke(_ context.Context, id string) error {
	f.mu.Lock()
	hook := f.onRevoke
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revokeFail {
		return errors.New("qits-idp answered 503")
	}
	f.revoked = append(f.revoked, id)
	return nil
}

func (f *fakeTokens) revokedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

func (f *fakeTokens) set(change func(f *fakeTokens)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeTokens) deletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// fakeProjects is qits-projects.
type fakeProjects struct {
	mu      sync.Mutex
	items   map[string]agents.WorkItem
	waiting []waitingReport
	blocks  []string
	down    bool
	// byEither: an item is found by its UUID too, and noUUIDs: it is answered without that and its project's (qits-4935).
	byEither, noUUIDs bool
	// What ListProjects, Repositories and ListAssignedWork answer.
	decls       []agents.ProjectDecl
	repos       []lifecycle.Repository
	assigned    map[string][]agents.WorkItem
	workErr     error                        // what ListAssignedWork and ListHeldWork fail with
	held        map[string][]agents.WorkItem // what ListHeldWork answers, by the agent's id
	reassigned  []reassignCall
	reassignErr error
	onReassign  func(reassignCall) error
	// slugs are the projects' slugs by their UUIDs; slugsDown: they cannot be told, either way.
	slugs      map[string]string
	slugsDown  bool
	slugsAsked int
}

type waitingReport struct {
	workID string
	agents.Waiting
}

type reassignCall struct {
	ref         string
	fromAgentID uuid.UUID
	fromName    string
	fromHasID   bool
	toAgentID   uuid.UUID
}

func newProjects() *fakeProjects {
	return &fakeProjects{items: map[string]agents.WorkItem{roomItem: {ID: roomItem, QualifiedID: "qits-9", ProjectID: projectID}},
		slugs: map[string]string{projectID: "qits", "00000000-0000-4000-8000-0000000000ff": "ledger"}}
}

func (f *fakeProjects) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return agents.WorkItem{}, false, errors.New("qits-projects did not answer")
	}
	w, ok := f.items[ref]
	for _, item := range f.items {
		if f.byEither && !ok && strings.EqualFold(item.ID, ref) {
			w, ok = item, true
		}
	}
	if f.noUUIDs && ok {
		w = f.readable(w)
	}
	return w, ok, nil
}

// readable is the item without the UUIDs.
func (f *fakeProjects) readable(w agents.WorkItem) agents.WorkItem {
	if slug := f.slugs[w.ProjectID]; w.ProjectSlug == "" {
		w.ProjectSlug = slug
	}
	w.ID, w.ProjectID = "", ""
	return w
}

func (f *fakeProjects) set(change func(f *fakeProjects)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeProjects) ReportWaiting(_ context.Context, workID string, w agents.Waiting) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errors.New("qits-projects did not answer")
	}
	f.waiting = append(f.waiting, waitingReport{workID, w})
	return nil
}

func (f *fakeProjects) Block(_ context.Context, workID, reason string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks = append(f.blocks, workID+": "+reason)
	return agents.Blocked, nil
}

func (f *fakeProjects) Repositories(_ context.Context, project string) ([]lifecycle.Repository, error) {
	if project == "" {
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.repos), nil
}

func (f *fakeProjects) ProjectSlug(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.slugsAsked++
	if f.slugsDown {
		return "", errors.New("qits-projects did not answer")
	}
	return f.slugs[strings.ToLower(id)], nil
}

func (f *fakeProjects) ProjectID(_ context.Context, slug string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.slugsDown {
		return "", false, errors.New("qits-projects did not answer")
	}
	for id, s := range f.slugs {
		if s == slug {
			return id, true, nil
		}
	}
	return "", false, nil
}

func (f *fakeProjects) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.decls), nil // a test changes its own while the service reads
}

func (f *fakeProjects) ListAssignedWork(_ context.Context, _ string, _ uuid.UUID, name string) ([]agents.WorkItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.assigned[name]), f.workErr
}

func (f *fakeProjects) ListHeldWork(_ context.Context, agent uuid.UUID) ([]agents.WorkItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.held[agent.String()]), f.workErr
}

func (f *fakeProjects) ReassignWork(_ context.Context, ref string, fromAgentID uuid.UUID, fromName string, fromHasID bool, toAgentID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := reassignCall{ref: ref, fromAgentID: fromAgentID, fromName: fromName, fromHasID: fromHasID, toAgentID: toAgentID}
	if f.onReassign != nil {
		if err := f.onReassign(call); err != nil {
			return err
		}
	}
	if f.reassignErr != nil {
		return f.reassignErr
	}
	f.reassigned = append(f.reassigned, call)
	// Move matching item off old agent in assigned/held maps so retries see the updated state.
	matches := func(w agents.WorkItem) bool {
		return w.QualifiedID == ref || w.ID == ref
	}
	if list, ok := f.assigned[fromName]; ok {
		kept := make([]agents.WorkItem, 0, len(list))
		for _, w := range list {
			if !matches(w) {
				kept = append(kept, w)
			}
		}
		f.assigned[fromName] = kept
	}
	if list, ok := f.held[fromAgentID.String()]; ok {
		kept := make([]agents.WorkItem, 0, len(list))
		for _, w := range list {
			if matches(w) {
				w.AssigneeID = ptr(toAgentID.String())
				if f.held == nil {
					f.held = map[string][]agents.WorkItem{}
				}
				f.held[toAgentID.String()] = append(f.held[toAgentID.String()], w)
			} else {
				kept = append(kept, w)
			}
		}
		f.held[fromAgentID.String()] = kept
	}
	return nil
}

func (f *fakeProjects) reassignments() []reassignCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reassigned)
}

func (f *fakeProjects) reports() []waitingReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]waitingReport(nil), f.waiting...)
}

func (f *fakeProjects) blocked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.blocks...)
}

type (
	configAgents     = config.Agents
	daemonhostAnswer = daemonhost.Answer
)

// startRequest is the last start the daemon was asked of the agent.
func (e *env) startRequest(agentID string) agents.StartRequest {
	e.t.Helper()
	all := e.daemon.starts()
	for i := len(all) - 1; i >= 0; i-- {
		var req agents.StartRequest
		raw, _ := json.Marshal(all[i].body)
		if json.Unmarshal(raw, &req) == nil && req.AgentID == agentID {
			return req
		}
	}
	e.t.Fatalf("the daemon was never asked to start %s", agentID)
	return agents.StartRequest{}
}
