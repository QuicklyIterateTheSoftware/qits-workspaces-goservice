package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/server"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The provider: the whole service, as main wires it, over fakes of its peers (qits-system,
// qits-idp's tokens, qits-projects, the workspace daemons, the git host). Every provider state
// gets a fresh one (a fresh schema, fresh fakes), as the Java recorder resets its database; one
// front server stays at one address and serves whichever is current, so the pact verifier and
// the golden-master replay each talk to one URL.

// adhocAPI is the ad-hoc agents' API, which only a person's own sign-in calls.
const adhocAPI = "/workspaces/api/adhoc/"

// currentCLI is the User-Agent of a CLI that may start ad-hoc agents. The CLI's published pacts state
// none, and the start refuses a call without it as an old CLI's (CLI_TOO_OLD).
const currentCLI = "qits/2026.1226.21308"

// front is the provider's address: the address the consumers' requests go to.
type front struct {
	t       *testing.T
	url     string
	idp     *testkit.Idp
	current atomic.Pointer[backend]
	// rows is the current state's write order (backend.rowIDs).
	rows  []int64
	mu    sync.Mutex
	scope *scope
	// bearers: the consumers' caller (Java ContractBearers.consumerCaller, admin and system at
	// once), an agent's (callerRole qits:agent, Java ProviderStates.CONTRACT_CALLER) and a
	// project agent's (its Authorization param).
	consumer, agent, projectAgent string
	// person is a person's own CLI sign-in, the only caller of the ad-hoc agents' API (qits-4755).
	person string
}

func newFront(t *testing.T) *front {
	t.Helper()
	p := &front{t: t, idp: testkit.NewIdp(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := p.current.Load()
		if b == nil {
			http.Error(w, "no provider state is set up", http.StatusInternalServerError)
			return
		}
		b.handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.scope != nil {
			p.scope.close()
		}
	})
	p.url = srv.URL
	p.consumer = p.idp.MintWith(t, map[string]any{"sub": "dev", "preferred_username": "dev"}, api.Admin, api.System)
	p.agent = p.idp.MintWith(t, map[string]any{"sub": contractCaller, "preferred_username": contractCaller}, api.Agent)
	p.projectAgent = p.idp.MintWith(t, map[string]any{"sub": projectAgentSubject, "preferred_username": projectAgentSubject,
		"context_kind": "project-agent", "project": projectAgentProject}, api.Agent)
	p.person = p.idp.MintWith(t, map[string]any{"sub": contractPerson, "credential_type": "cli"}, api.Admin)
	return p
}

// prepare gives a request the bearer its interaction names: a project agent's waits and getMe
// are its own token's, an agent's waits its credential's (the golden masters' callerRole qits:agent),
// everything else the consumers' caller.
func (p *front) prepare(r *http.Request) {
	bearer := p.consumer
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, "/workspaces/api/project-agent/waits"), path == "/workspaces/api/agents/me", path == "/workspaces/api/agents/me/quota":
		// getMe answers for the caller's own credential: the standing agent's token, as the
		// golden master's Authorization param gives it.
		bearer = p.projectAgent
	case strings.HasPrefix(path, adhocAPI):
		bearer = p.person
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "qits/") { // a pact on the refusal would state its own
			r.Header.Set("User-Agent", currentCLI)
		}
	case strings.HasPrefix(path, "/workspaces/api/agents/") && strings.Contains(path, "/waits"):
		bearer = p.agent
	case r.Method == http.MethodPost && path == "/workspaces/api/workers/memory/requests":
		bearer = p.agent
	}
	r.Header.Set("Authorization", "Bearer "+bearer)
}

// setUp makes a fresh backend in state and serves it; the params are the state's, as the Java
// golden-master index records them.
func (p *front) setUp(t testing.TB, state string) (map[string]any, error) {
	index := goldenIndex(t)
	setup, ok := stateSetups[index.slugs[state]]
	if !ok {
		return nil, errors.New("no provider state " + state)
	}
	// The previous state's backend goes first: its database pool, servers and files.
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.scope != nil {
		p.scope.close()
	}
	p.scope = &scope{TB: t}
	b := newBackend(p.scope, p.idp, setup.systemDown)
	setup.seed(p.scope, b)
	p.current.Store(b)
	p.rows = b.rowIDs
	params := map[string]any{}
	for k, v := range index.params[state] {
		params[k] = v
	}
	return params, nil
}

// scope is a test's TB whose cleanups run when the state it was made for is left, not when the
// test ends: the pact verification sets up a state per interaction, and a backend each.
type scope struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (s *scope) Cleanup(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanups = append(s.cleanups, f)
}

func (s *scope) TempDir() string {
	dir, err := os.MkdirTemp(s.TB.TempDir(), "state")
	if err != nil {
		s.Fatal(err)
	}
	s.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func (s *scope) close() {
	s.mu.Lock()
	fs := s.cleanups
	s.cleanups = nil
	s.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

// stateIndex is golden-masters/index.json's states: each one's slug and params by its name.
type stateIndex struct {
	slugs  map[string]string
	params map[string]map[string]string
}

var (
	indexOnce sync.Once
	index     stateIndex
)

func goldenIndex(t testing.TB) stateIndex {
	indexOnce.Do(func() {
		raw, err := os.ReadFile(contracts.RepositoryRoot(".") + "/golden-masters/index.json")
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			States []struct {
				Name   string            `json:"name"`
				Slug   string            `json:"slug"`
				Params map[string]string `json:"params"`
			} `json:"states"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		index = stateIndex{slugs: map[string]string{}, params: map[string]map[string]string{}}
		for _, s := range file.States {
			index.slugs[s.Name], index.params[s.Name] = s.Slug, s.Params
		}
	})
	return index
}

// backend is one provider state's service.
type backend struct {
	idp     *testkit.Idp
	handler http.Handler
	deps    *app.Deps
	life    *lt.Env
	system  *lt.System
	pool    *db.Pool
	q       *store.Queries
	agents  *agents.Service
	daemon  *fakeDaemon
	items   *fakeProjects
	work    *fakeItems
	lookups *fakeLookups
	bares   *bt.Bares
	store   *transcripthost.Store
	hub     *events.Hub
	// rowIDs are the workspace rows the state wrote, in the order it wrote them: Java
	// ProviderStates.Setup.rowIds, which the golden masters number 1, 2, 3 …
	rowIDs []int64
}

func quiet() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newBackend wires the service as main does (run, agentService, useReads, transcriptHost,
// waitsService), over fakes: the lifecycle of lifecycletest with its qits-system (or one that is
// not there), the agent machinery with a fake daemon and qits-projects, the waits, the reads,
// the branches over local bares, and the transcript store.
func newBackend(t testing.TB, idp *testkit.Idp, systemDown bool) *backend {
	t.Helper()
	b := &backend{idp: idp, daemon: &fakeDaemon{live: map[int64]bool{}}, items: &fakeProjects{byID: map[string]agents.WorkItem{}},
		work: &fakeItems{}, lookups: &fakeLookups{}, bares: &bt.Bares{}}
	var systemURL string
	if systemDown {
		systemURL = lt.DownURL(t)
	} else {
		b.system = lt.NewSystem(t)
		systemURL = b.system.URL
	}
	b.life = lt.New(t, systemURL)
	b.pool = b.life.Service.DB.(*db.Pool)
	b.q = store.New(b.pool)
	log := quiet()
	repos := b.life.Repos
	repos.Slug = "contract-qits"
	// Only those that a call names by project and name have a slug of their own: several here share one name, and a
	// lookup by it would take any of them.
	for id, r := range map[string]lifecycle.Repository{
		dispatchRepo:  {Name: "contract-qits", MainBranch: "main", ProjectSlug: "contract-qits"},
		releasedRepo:  {Name: "contract-qits", MainBranch: "main"},
		waitingRepo:   {Name: "contract-qits", MainBranch: "main"},
		attentionRepo: {Name: "contract-qits", MainBranch: "main"},
		startupRepo:   {Name: "contract-qits", MainBranch: "main"},
		sweptRepo:     {Name: "contract-service", MainBranch: "master", ProjectSlug: "contract-qits"},
		historyRepo:   {Name: "history", MainBranch: "main"},
		otherRepo:     {Name: "ledger", MainBranch: "main", ProjectSlug: "ledger"},
	} {
		r.ID = id
		project := projectID
		if id == otherRepo {
			project = otherProjectID
		}
		repos.Byid[id] = lifecycle.RepositoryWithProject{Repository: r, ProjectID: project}
	}
	invoices := repos.Byid[lt.RepoID]
	invoices.ProjectSlug = "contract-qits"
	repos.Byid[lt.RepoID] = invoices
	b.items.repos, b.items.slug = repos.Byid, "contract-qits"
	b.hub = events.NewHub()
	b.hub.Heartbeat = time.Hour

	b.agents = agents.New(&agents.Service{Settings: config.AgentDefaults(), Domain: lt.Domain, DB: b.pool,
		Lifecycle: b.life.Service, Repositories: repos, Projects: b.items, Daemon: b.daemon, Tokens: fakeTokens{},
		Bus: b.life.Bus, ImageVersion: imageVersion, Log: log})
	t.Cleanup(b.agents.Wait)

	st, err := transcripthost.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.store = st
	d := &app.Deps{
		Config: config.Config{DaemonAPIToken: config.DefaultDaemonAPIToken},
		DB:     b.pool, Auth: idp.Validator(), Bus: b.life.Bus, Log: log,
		Lifecycle: b.life.Service, Agents: b.agents, Hints: b.hub, Transcripts: st,
		Reads: &readapi.Reads{DB: b.pool, Repositories: repos, ImageRepo: "registry.qits." + lt.Domain + "/qits/workspace",
			ImageVersion: imageVersion, Log: log},
		Branches: &branches.Service{DB: b.pool, Mirrors: bt.Mirrors(t, b.bares), Repositories: repos, Bus: b.life.Bus,
			Identity: gitmirror.Identity{Name: "qits", Email: "qits@local"}, Log: log},
	}
	d.Capture = &capture.Ingest{Repositories: repos, Filer: fakeFiler{}, Log: log}
	d.Waits = waits.New(&waits.Service{DB: b.pool, Bus: b.life.Bus, Hints: b.hub, Repositories: repos, Agents: b.agents,
		WorkItems: b.work, Lifecycles: b.work, ProjectSlug: b.items.ProjectSlug, Twins: fakeTwins{b.agents, b.items}, Resolver: b.lookups, Settings: waits.DefaultSettings, Log: log})
	b.agents.Waits = d.Waits
	d.Daemons = daemonhost.New(b.pool, d.Config.DaemonAPIToken, log)
	d.SignIn = &signin.Service{Domain: "example.test", Log: log}
	b.deps = d
	b.handler = server.New(d, &health.Registry{})
	return b
}

// --- fakes ---------------------------------------------------------------------------------------

// fakeDaemon is a workspace daemon as Java's stub answers it: a served slot's cleanup check
// finds leftover work, it takes an interrupt and a start, and knows no other agent verb.
type fakeDaemon struct {
	mu     sync.Mutex
	live   map[int64]bool
	served map[int64]bool
	// empty: it holds nothing of any agent, as a daemon on a new volume.
	empty bool
}

func (d *fakeDaemon) serve(row int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live[row] = true
	if d.served == nil {
		d.served = map[int64]bool{}
	}
	d.served[row] = true
}

func (d *fakeDaemon) connect(row int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.live[row] = true
}

func (d *fakeDaemon) Live(row int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.live[row]
}

func (d *fakeDaemon) Do(_ context.Context, row int64, r daemonhost.Request) (*daemonhost.Answer, error) {
	d.mu.Lock()
	served, empty := d.served[row], d.empty
	d.mu.Unlock()
	if !served {
		return nil, daemonhost.ErrNoTunnel
	}
	switch {
	case empty:
		return &daemonhost.Answer{Status: 404, Body: []byte(`{"code":"NO_SUCH_AGENT","message":"No such agent"}`)}, nil
	case r.Method == http.MethodPost && r.Path == daemonhost.AgentWorktrees:
		// The harness runs already: the start attaches to it.
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"commandId":"contract-command-1","sessionId":"` + sessionID +
			`","resumed":false,"launched":false}`)}, nil
	case r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/interrupt"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{}`)}, nil
	case strings.HasSuffix(r.Path, "/cleanup-check"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper",` +
			`"branch":"ticket/contract-00000001-9","commits":1}],"busy":false}`)}, nil
	}
	return &daemonhost.Answer{Status: 404, Body: []byte(`{"message":"No such agent"}`)}, nil
}

// fakeTokens is qits-idp's token API as the agents ask it.
type fakeTokens struct{}

func (fakeTokens) CommissionAgent(_ context.Context, agentID, _ string, _ []string, _ bool, _ string) (lifecycle.Token, error) {
	return lifecycle.Token{ID: "tok-" + agentID, Value: "secret", Subject: "tok-agent-" + agentID}, nil
}
func (fakeTokens) CommissionStandingAgent(_ context.Context, _, slug, _, name string, _ []string) (lifecycle.Token, error) {
	return lifecycle.Token{ID: "tok-sa-" + slug + "-" + name, Value: "secret", Subject: "tok-project-agent-" + slug + "-" + name}, nil
}
func (fakeTokens) CommissionProjectAgent(_ context.Context, _, kind, contextID, _, _ string) (lifecycle.Token, error) {
	return lifecycle.Token{ID: "tok-pa-" + kind + "-" + contextID, Value: "secret", Subject: "tok-" + kind + "-" + contextID}, nil
}
func (fakeTokens) SyncTokenGitRefs(context.Context, string, []string) error { return nil }
func (fakeTokens) Delete(context.Context, string)                           {}
func (fakeTokens) Revoke(context.Context, string) error                     { return nil }

// fakeFiler files a capture's ticket.
type fakeFiler struct{}

func (fakeFiler) File(context.Context, string, string, string) (capture.Filed, error) {
	return capture.Filed{QualifiedID: "contract-00000001-12"}, nil
}
func (fakeFiler) Attach(context.Context, string, capture.Attachment) error { return nil }

// fakeProjects is qits-projects as the agents ask it.
type fakeProjects struct {
	mu   sync.Mutex
	byID map[string]agents.WorkItem
	slug string // of the project projectID
	// repos are the githost's rows by their id.
	repos map[string]lifecycle.RepositoryWithProject
}

func (f *fakeProjects) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w, ok := f.byID[ref]; ok {
		return w, true, nil
	}
	for _, w := range f.byID {
		if w.QualifiedID == ref {
			return w, true, nil
		}
	}
	return agents.WorkItem{}, false, nil
}
func (f *fakeProjects) ReportWaiting(context.Context, string, agents.Waiting) error { return nil }
func (f *fakeProjects) Block(context.Context, string, string) (string, error) {
	return agents.Blocked, nil
}
func (f *fakeProjects) Repositories(_ context.Context, project string) ([]lifecycle.Repository, error) {
	var out []lifecycle.Repository
	for _, r := range f.repos {
		if r.ProjectID == project || r.ProjectSlug == project {
			out = append(out, r.Repository)
		}
	}
	return out, nil
}
func (f *fakeProjects) ProjectSlug(_ context.Context, id string) (string, error) {
	return map[string]string{projectID: f.slug, projectAgentProject: "qits"}[id], nil
}
func (f *fakeProjects) ProjectID(_ context.Context, slug string) (string, bool, error) {
	return projectID, slug == f.slug, nil
}
func (f *fakeProjects) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	return []agents.ProjectDecl{{Slug: f.slug, Name: "Contract"}}, nil
}
func (f *fakeProjects) ListAssignedWork(context.Context, string, uuid.UUID, string) ([]agents.WorkItem, error) {
	return nil, nil
}
func (f *fakeProjects) ListHeldWork(context.Context, uuid.UUID) ([]agents.WorkItem, error) {
	return nil, nil
}
func (f *fakeProjects) ReassignWork(context.Context, string, uuid.UUID, string, bool, uuid.UUID) error {
	return nil
}

// fakeTwins are the names beside the ids in the waits' events, as main has them: the project's
// slug from the agents, the item's qualified id from qits-projects.
type fakeTwins struct {
	agents *agents.Service
	items  *fakeProjects
}

func (f fakeTwins) ProjectSlug(ctx context.Context, id string) string {
	return f.agents.ProjectSlugOrID(ctx, id)
}
func (f fakeTwins) WorkQualifiedID(ctx context.Context, id string) string {
	w, _, _ := f.items.WorkItem(ctx, id)
	return w.QualifiedID
}

func (f *fakeItems) Lifecycles(context.Context) (map[string][]string, error) {
	return map[string][]string{"TICKET": {"REPORTED", "IMPLEMENTED", "VERIFIED", "DONE", "DROPPED"}}, nil
}

// fakeItems is qits-projects' work items as the waits read them (Java FakeWorkItemLookup).
type fakeItems struct {
	mu    sync.Mutex
	items []waits.WorkItem
}

func (f *fakeItems) add(i waits.WorkItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, i)
}

func (f *fakeItems) FindWorkItem(_ context.Context, ref string) (waits.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.items {
		if i.ID == ref || i.QualifiedID == ref {
			return i, true, nil
		}
	}
	return waits.WorkItem{}, false, nil
}

// fakeLookups is the waits' subject lookup (Java WaitSubjectResolver: qits-projects' release
// requests and branch deliveries) as a state seeds it: a subject no state seeded is not looked
// up (nil, nil), as no resolver at all would leave it.
type fakeLookups struct {
	mu       sync.Mutex
	subjects map[string]waits.Resolved
}

func (f *fakeLookups) add(kind, ref string, r waits.Resolved) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.subjects == nil {
		f.subjects = map[string]waits.Resolved{}
	}
	f.subjects[kind+" "+ref] = r
}

func (f *fakeLookups) ResolveBranch(ctx context.Context, branch, _ string) (*waits.Resolved, error) {
	return f.Resolve(ctx, apigen.WaitSubjectKindBranch.String(), branch)
}

func (f *fakeLookups) Resolve(_ context.Context, kind, ref string) (*waits.Resolved, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.subjects[kind+" "+ref]
	if !ok {
		return nil, nil
	}
	return &r, nil
}
