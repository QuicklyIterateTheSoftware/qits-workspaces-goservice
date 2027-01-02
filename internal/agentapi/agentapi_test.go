package agentapi_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The Java fixtures' ids (ProviderStates).
const (
	projectID      = "00000000-0000-4000-8000-00000000000e"
	otherProjectID = "00000000-0000-4000-8000-0000000000ef"
	wrapperRepo    = "00000000-0000-4000-8000-000000000013"
	dispatchRepo   = "00000000-0000-4000-8000-000000000014"
	waitingRepo    = "00000000-0000-4000-8000-000000000017"
	attentionRepo  = "00000000-0000-4000-8000-000000000018"
	startupRepo    = "00000000-0000-4000-8000-00000000001a"
	otherRepo      = "00000000-0000-4000-8000-0000000000e1"
	releasedRepo   = "00000000-0000-4000-8000-000000000015"
	leaseID        = "00000000-0000-4000-8000-000000000023"
	agentActive    = "00000000-0000-4000-8000-0000000000a1"
	agentObsolete  = "00000000-0000-4000-8000-0000000000a2"
	agentQueued    = "00000000-0000-4000-8000-0000000000a5"
	contractCaller = "contract-caller"
)

type item struct {
	id, qualified string
	epic          bool
	title         string
}

var (
	bugTicket = item{"00000000-0000-4000-8000-000000000001", "contract-00000001-9", false, "Invoice totals are off by one cent"}
	epic      = item{"00000000-0000-4000-8000-000000000005", "contract-00000001-1", true, "Export invoices for the accountants"}
)

type server struct {
	t      *testing.T
	url    string
	idp    *testkit.Idp
	bearer string
	// userAgent is the caller's; "" is a CLI that may start ad-hoc agents.
	userAgent string
	svc       *agents.Service
	db        *db.Pool
	q         *store.Queries
	daemon    *fakeDaemon
	repos     *lt.Repos
	items     *fakeProjects
	life      *lifecycle.Service // keeps the ad-hoc leases
}

func start(t *testing.T) *server {
	t.Helper()
	pool := testkit.Database(t)
	s := &server{t: t, db: pool, q: store.New(pool), daemon: &fakeDaemon{live: map[int64]bool{}}, items: &fakeProjects{byID: map[string]agents.WorkItem{}},
		repos: &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{}}}
	for _, r := range []string{wrapperRepo, dispatchRepo, waitingRepo, attentionRepo, startupRepo, releasedRepo} {
		s.repos.Byid[r] = lifecycle.RepositoryWithProject{ID: r, Name: "contract-qits", ProjectID: projectID, MainBranch: "main"}
	}
	s.repos.Byid[otherRepo] = lifecycle.RepositoryWithProject{ID: otherRepo, Name: "ledger", ProjectID: otherProjectID, MainBranch: "main"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s.svc = agents.New(&agents.Service{Settings: config.AgentDefaults(), Domain: "example.test", DB: pool, Lifecycle: &fakeLife{q: s.q},
		Repositories: s.repos, Projects: s.items, Daemon: s.daemon, Tokens: fakeTokens{}, Bus: &testkit.Bus{}, Log: log})
	s.idp = testkit.NewIdp(t)
	mux := http.NewServeMux()
	// The operations of a tag that other packages serve.
	type agentOthers struct {
		apigen.AgentControllerEndpoints
	}
	type projectOthers struct {
		apigen.ProjectAgentControllerEndpoints
	}
	type workspaceOthers struct {
		apigen.WorkspaceControllerEndpoints
	}
	s.life = lifecycle.New(&lifecycle.Service{Settings: lt.Settings(), DB: pool, Tokens: &lt.Tokens{}, Repositories: s.repos,
		Registry: &lt.Daemons{}, AgentDaemons: &lt.Daemons{}, Agents: &lt.Agents{}, Bus: &testkit.Bus{}, Log: log})
	t.Cleanup(s.life.Wait)
	served, gate := agentapi.API{Service: s.svc, Lifecycle: s.life}, apitest.Gate(s.idp.Validator())
	apigen.RegisterAgentController(mux, struct {
		agentapi.API
		agentOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterProjectAgentController(mux, struct {
		agentapi.API
		projectOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterWorkspaceController(mux, struct {
		agentapi.API
		workspaceOthers
	}{API: served}, gate, apitest.Failed)
	apigen.RegisterAdhocController(mux, served, gate, apitest.Failed)
	apigen.RegisterAgentDispatchController(mux, served, gate, apitest.Failed)
	apigen.RegisterWorkerController(mux, served, gate, apitest.Failed)
	apigen.RegisterQuotaController(mux, served, gate, apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.bearer = s.idp.MintWith(t, map[string]any{"preferred_username": "alice", "sub": contractCaller}, api.Admin)
	return s
}

func (s *server) do(method, path, bearer string, body []byte) (int, []byte) {
	s.t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, s.url+path, r)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", cmp.Or(s.userAgent, "qits/2026.1226.21308"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

func (s *server) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.db.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
}

// slot is a slot of repository with runtime status runtime; leased puts it
// under the fixture's lease on its target.
func (s *server) slot(repository, label, runtime string, leased bool) int64 {
	s.t.Helper()
	w, err := s.q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: repository})
	if err != nil {
		s.t.Fatal(err)
	}
	s.exec("update workspace set workspace_id = $1, runtime_status = $2 where id = $3", label, runtime, w.ID)
	if leased {
		s.exec(`update workspace set lease_id = $1, commissioned_token_id = '00000000-0000-4000-8000-000000000022',
			commissioned_token_subject = 'contract-workspace-token', commissioned_token = 'qits_tok_contract-workspace' where id = $2`,
			leaseID, w.ID)
	}
	if runtime == apigen.WorkspaceRuntimeStatusQueued.String() && !leased && repository == waitingRepo {
		s.exec("update workspace set lease_id = $1 where id = $2", uuid.New(), w.ID)
	}
	return w.ID
}

// agent is Java ProviderStates.agent: an agent of the item in the slot.
func (s *server) agent(id string, slot *int64, state, run string, it item, repository string, created time.Time) {
	s.t.Helper()
	prefix := "ticket/"
	if it.epic {
		prefix = "epic/"
	}
	branch := prefix + it.qualified
	var ticket, epicID *string
	if it.epic {
		epicID = &it.id
	} else {
		ticket = &it.id
	}
	status := "VERIFIED"
	if state == apigen.AgentStateActive.String() {
		status = "IMPLEMENTING"
	}
	refs := `["refs/heads/` + branch + `","refs/heads/` + branch + `-*"]`
	a, err := s.q.InsertAgent(context.Background(), store.InsertAgentParams{ID: uuid.MustParse(id), RepositoryID: repository,
		WorkID: &it.id, EntityID: &it.qualified, TicketID: ticket, EpicID: epicID, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		EntityTitle: &it.title, EntityStatus: &status, EntityBlocked: ptr(false), GitRefs: &refs, CreatedAt: created})
	if err != nil {
		s.t.Fatal(err)
	}
	now := time.Now()
	a.WorkspaceID, a.State, a.RunState, a.CommissionedTokenSubject, a.LastActivityAt = slot, state, run, ptr(contractCaller), &now
	if state != apigen.AgentStateActive.String() {
		a.ObsoleteAt = &now
	}
	if state == apigen.AgentStateRemoved.String() {
		a.RemovedAt = &now
	}
	if run == apigen.AgentRunStateQueued.String() {
		a.QueuedAt = &created
	}
	s.update(a)
}

func (s *server) update(a store.AgentWorktree) {
	s.t.Helper()
	if _, err := s.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		s.t.Fatal(err)
	}
}

func (s *server) change(id string, fn func(a *store.AgentWorktree)) {
	s.t.Helper()
	a, err := s.q.GetAgent(context.Background(), uuid.MustParse(id))
	if err != nil {
		s.t.Fatal(err)
	}
	fn(&a)
	s.update(a)
}

func (s *server) byState(id string, slot *int64, state, run string) {
	ordinal := map[string]int{apigen.AgentStateActive.String(): 0, apigen.AgentStateObsolete.String(): 1, apigen.AgentStateRemoved.String(): 2}[state]
	s.agent(id, slot, state, run, bugTicket, wrapperRepo, time.Now().Add(-time.Duration(ordinal)*time.Minute))
}

// wait is an OPEN wait of agent; subject fields when kind is set.
type wait struct {
	id, agent, label, event, path, ref string
	kind, targets                      string
	state                              *string
	stateAt                            *time.Time
	created                            time.Time
	expires, expectedBy                *time.Time
	subjectID, qualified               *string
}

func (s *server) wait(w wait) {
	s.t.Helper()
	sel := fmt.Sprintf(`{"event":%q,"when":[[{"path":%q,"op":"exact","value":%q}]]}`, w.event, w.path, w.ref)
	var kind, ref, targets *string
	var resolved *time.Time
	if w.kind != "" {
		kind, ref, targets, resolved = &w.kind, &w.ref, &w.targets, &w.created
	}
	s.exec(`insert into agent_wait (id, agent_id, label, selection, event_name, created_at, expires_at, subject_kind, subject_ref,
		target_states, subject_state, subject_state_at, subject_resolved_at, subject_expected_by, subject_id, subject_qualified_id)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`,
		w.id, w.agent, w.label, sel, w.event, w.created, w.expires, kind, ref, targets, w.state, w.stateAt, resolved, w.expectedBy,
		w.subjectID, w.qualified)
}

func ptr[T any](v T) *T { return &v }

// --- fakes ---------------------------------------------------------------------------------------

type fakeLife struct{ q *store.Queries }

func (f *fakeLife) RenewOnNodes(context.Context, int64, string) (bool, error) { return false, nil }

func (f *fakeLife) CreateSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return f.q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: repositoryID})
}

// Start asks for a lease, as the lifecycle does: the slot is QUEUED.
func (f *fakeLife) Start(ctx context.Context, id int64) (string, error) {
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return "", err
	}
	l := uuid.New()
	_, err = f.q.UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: w.Status, RuntimeStatus: apigen.WorkspaceRuntimeStatusQueued.String(),
		Preamble: w.Preamble, LeaseID: &l, OomKills: w.OomKills, QueuedAt: ptr(time.Now())})
	return "", err
}

func (f *fakeLife) CreateStandingSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return f.q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: repositoryID})
}

func (f *fakeLife) CreateProjectSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return f.q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: repositoryID})
}

func (f *fakeLife) CreateWorkerSlot(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, error) {
	w, err := f.CreateStandingSlot(ctx, repositoryID)
	if err == nil {
		_, err = f.q.SetWorkerWorkspace(ctx, store.SetWorkerWorkspaceParams{WorkspaceID: &w.ID, AgentID: worker})
	}
	return w, err
}

func (f *fakeLife) WorkerRoom(context.Context, string) (int, error) {
	return 10, nil
}

func (f *fakeLife) ReconcileWorkerMemory(context.Context, int64) {}

func (f *fakeLife) WorkerMemorySnapshot(context.Context, uuid.UUID) (lifecycle.WorkerMemorySnapshot, error) {
	return lifecycle.WorkerMemorySnapshot{}, nil
}

func (f *fakeLife) ApplyWorkerMemoryGrant(context.Context, int64) (lifecycle.WorkerMemoryApplyResult, error) {
	return lifecycle.WorkerMemoryApplyResult{Applied: true}, nil
}

// StartAdhoc is Start's; a slot whose lease or node placement lives keeps it.
func (f *fakeLife) StartAdhoc(ctx context.Context, id int64) (store.Workspace, error) {
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return w, err
	}
	if w.Home != nil && *w.Home == apigen.WorkspaceHomeNodes.String() {
		if w.ContainerID != nil && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() && w.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() {
			return w, nil
		}
		cid := w.ContainerID
		if cid == nil {
			cid = ptr(uuid.New())
		}
		_, err = f.q.UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: w.Status, RuntimeStatus: apigen.WorkspaceRuntimeStatusProvisioning.String(),
			Preamble: w.Preamble, OomKills: w.OomKills, Home: w.Home, ContainerID: cid, Node: ptr("ws-proof")})
		if err != nil {
			return w, err
		}
		return f.q.GetWorkspace(ctx, id)
	}
	if w.LeaseID != nil {
		return w, nil
	}
	if _, err := f.Start(ctx, id); err != nil {
		return w, err
	}
	return f.q.GetWorkspace(ctx, id)
}
func (f *fakeLife) CreateAdhocSlot(ctx context.Context, repositoryID, leader string, admin bool) (store.Workspace, error) {
	return f.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: repositoryID, Leader: leader, AdminAgents: admin})
}
func (f *fakeLife) CreateAdhocSlotOnNodes(ctx context.Context, repositoryID, leader string) (store.Workspace, error) {
	return f.q.InsertNodeAdhocSlot(ctx, store.InsertNodeAdhocSlotParams{RepositoryID: repositoryID, Leader: leader})
}
func (f *fakeLife) ClaimStandbyForAdhoc(context.Context, string, string) (store.Workspace, bool, error) {
	return store.Workspace{}, false, nil
}
func (f *fakeLife) StopAdhoc(ctx context.Context, id int64, _ string) error {
	return f.end(ctx, id, apigen.WorkspaceStatusActive.String())
}
func (f *fakeLife) DiscardAdhoc(ctx context.Context, id int64, _ string, _ bool) error {
	return f.end(ctx, id, apigen.WorkspaceStatusAbandoned.String())
}
func (f *fakeLife) end(ctx context.Context, id int64, status string) error {
	w, err := f.q.GetWorkspace(ctx, id)
	if err != nil {
		return err
	}
	_, err = f.q.UpdateWorkspace(ctx, store.UpdateWorkspaceParams{ID: w.ID, Status: status, RuntimeStatus: apigen.WorkspaceRuntimeStatusStopped.String(),
		Preamble: w.Preamble, OomKills: w.OomKills, Home: w.Home, ContainerID: w.ContainerID, Node: w.Node})
	return err
}
func (f *fakeLife) AwaitsLateDaemon(store.Workspace) bool                  { return false }
func (f *fakeLife) Stop(context.Context, int64, string) error              { return nil }
func (f *fakeLife) Discard(context.Context, int64, string) error           { return nil }
func (f *fakeLife) AnnounceRemoved(context.Context, int64, string, string) {}
func (f *fakeLife) Logins() *lifecycle.Logins                              { return nil }

// fakeDaemon: a served slot's daemon is Java's stub: its cleanup check finds
// leftover work, it takes an interrupt, and knows no other agent verb.
type fakeDaemon struct {
	mu     sync.Mutex
	live   map[int64]bool
	served map[int64]bool
}

func (d *fakeDaemon) Live(row int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.live[row]
}

func (d *fakeDaemon) Do(_ context.Context, row int64, r daemonhost.Request) (*daemonhost.Answer, error) {
	d.mu.Lock()
	served := d.served[row]
	d.mu.Unlock()
	if !served {
		return nil, daemonhost.ErrNoTunnel
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/interrupt"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{}`)}, nil
	case strings.HasSuffix(r.Path, "/cleanup-check"):
		return &daemonhost.Answer{Status: 200, Body: []byte(`{"clean":false,"dirty":["qits-ci-service"],"unpushed":[{"repository":"wrapper",` +
			`"branch":"ticket/contract-00000001-9","commits":1}],"busy":false}`)}, nil
	}
	return &daemonhost.Answer{Status: 404, Body: []byte(`{"message":"No such agent"}`)}, nil
}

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

type fakeProjects struct {
	mu   sync.Mutex
	byID map[string]agents.WorkItem
	down bool
	// decls and repos are what ListProjects and Repositories answer.
	decls []agents.ProjectDecl
	repos []lifecycle.Repository
}

func (f *fakeProjects) WorkItem(_ context.Context, ref string) (agents.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return agents.WorkItem{}, false, errors.New("qits-projects did not answer")
	}
	w, ok := f.byID[ref]
	return w, ok, nil
}
func (f *fakeProjects) ReportWaiting(context.Context, string, agents.Waiting) error { return nil }
func (f *fakeProjects) Block(context.Context, string, string) (string, error) {
	return agents.Blocked, nil
}
func (f *fakeProjects) Repositories(context.Context, string) ([]lifecycle.Repository, error) {
	return f.repos, nil
}
func (f *fakeProjects) ProjectSlug(_ context.Context, id string) (string, error) {
	return map[string]string{projectID: "qits"}[id], nil
}
func (f *fakeProjects) ProjectID(_ context.Context, slug string) (string, bool, error) {
	return projectID, slug == "qits", nil
}
func (f *fakeProjects) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	return f.decls, nil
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

func mustUUID(s string) uuid.UUID { return uuid.MustParse(s) }
