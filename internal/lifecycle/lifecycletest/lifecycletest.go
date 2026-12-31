// Package lifecycletest holds the fakes the lifecycle's tests run against:
// an httptest nodes-control speaking the container/node/mirror API, and in-memory
// qits-idp tokens, githost/projects repositories, daemon registry and agent machinery.
package lifecycletest

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-workspaces-goservice/docker"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// DownURL is the origin of a service that is not there: connections are refused.
func DownURL(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Tokens is a fake qits-idp token API.
type Tokens struct {
	mu      sync.Mutex
	n       int
	Minted  []lifecycle.Token
	Deleted []string
	Held    []lifecycle.TokenView
	// Fail answers the next mints.
	Fail error
	// OnCommission, when set, runs once, while the next mint is under way.
	OnCommission func()
	// Pulls are the registry logins minted, PullsFor the request each was for, PullsDeleted the ids of
	// those deleted since; PullFail answers the next ones.
	Pulls        []lifecycle.Token
	PullsFor     []string
	PullsDeleted []string
	PullFail     error
	// Projects and Workspaces are what each mint claimed.
	Projects, Workspaces []string
}

func (f *Tokens) Commission(_ context.Context, rowID int64, project, workspace string) (lifecycle.Token, error) {
	f.mu.Lock()
	meanwhile := f.OnCommission
	f.OnCommission = nil
	f.mu.Unlock()
	if meanwhile != nil {
		meanwhile()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Fail != nil {
		return lifecycle.Token{}, f.Fail
	}
	f.n++
	t := lifecycle.Token{ID: uuid.NewString(), Value: "qits_tok_" + strconv.Itoa(f.n), Subject: "workspace-" + strconv.FormatInt(rowID, 10)}
	f.Minted = append(f.Minted, t)
	f.Projects = append(f.Projects, project)
	f.Workspaces = append(f.Workspaces, workspace)
	return t, nil
}

func (f *Tokens) CommissionImagePull(_ context.Context, reference string) (lifecycle.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.PullFail != nil {
		return lifecycle.Token{}, f.PullFail
	}
	t := lifecycle.Token{ID: uuid.NewString(), Value: "qits_tok_pull_" + strconv.Itoa(len(f.Pulls)+1), Subject: "image-pull"}
	f.Pulls, f.PullsFor = append(f.Pulls, t), append(f.PullsFor, reference)
	return t, nil
}

// Snapshot reads fields under the lock.
func (f *Tokens) Snapshot(fn func(f *Tokens)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *Tokens) Delete(_ context.Context, id string) {
	if id == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.ContainsFunc(f.Pulls, func(t lifecycle.Token) bool { return t.ID == id }) {
		f.PullsDeleted = append(f.PullsDeleted, id)
		return
	}
	f.Deleted = append(f.Deleted, id)
}

func (f *Tokens) List(context.Context) ([]lifecycle.TokenView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]lifecycle.TokenView(nil), f.Held...), nil
}

// DeletedIDs are the deleted token ids.
func (f *Tokens) DeletedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Deleted...)
}

// Repos is a fake git host, and the qits-projects that knows the projects' UUIDs.
type Repos struct {
	mu   sync.Mutex
	Byid map[string]lifecycle.RepositoryWithProject
	Down bool
	// ProjectsDown: qits-projects alone does not answer, and nothing it said is held.
	ProjectsDown bool
	// Slug is the project's slug that Find says of a repository without one; "" says SlugOf's.
	Slug string
}

func (f *Repos) Find(ctx context.Context, key string) (lifecycle.Repository, bool, error) {
	r, found, err := f.find(key)
	if err == nil && !found {
		return lifecycle.Repository{Gone: !strings.Contains(key, "/")}, false, nil
	}
	if r.ProjectSlug == "" {
		r.ProjectSlug = cmp.Or(f.Slug, SlugOf(r.ProjectID))
	}
	return r.Repository, found, err
}

func (f *Repos) FindWithProject(_ context.Context, key string) (lifecycle.RepositoryWithProject, bool, error) {
	r, found, err := f.find(key)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && found && f.ProjectsDown {
		return lifecycle.RepositoryWithProject{}, false, errors.New("the project of the repository " + r.Name + " is not known: connection refused")
	}
	return r, found, err
}

func (f *Repos) find(key string) (none lifecycle.RepositoryWithProject, _ bool, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Down {
		return none, false, errors.New("qits-githost could not be asked: connection refused")
	}
	if project, name, named := strings.Cut(key, "/"); named {
		for _, r := range f.Byid {
			if r.Name == name && r.ProjectSlug == project {
				return r, true, nil
			}
		}
		return none, false, nil
	}
	r, ok := f.Byid[key]
	return r, ok, nil
}

// SlugOf is the slug of the project with this UUID, for a repository that Find reads without one, and
// for a caller's token (apitest.Gate).
func SlugOf(projectID string) string {
	switch projectID {
	case "":
		return ""
	case ProjectID:
		return "billing"
	case PlatformProjectID:
		return "qits"
	}
	return "p-" + projectID[max(0, len(projectID)-12):]
}

// Daemons is a fake daemon registry and agent daemon.
type Daemons struct {
	mu           sync.Mutex
	Live         map[int64]lifecycle.DaemonInfo
	Answers      map[string]lifecycle.CleanupAnswer
	WholeAnswers map[string]lifecycle.CleanupAnswer // to a check of the whole workspace; without one that is Answers's
	Dropped      []int64
	OnDrop       func(rowID int64) // when not nil, told of each Drop
}

// Answer sets the answers while the service runs.
func (d *Daemons) Answer(answers map[string]lifecycle.CleanupAnswer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Answers = answers
}

func (d *Daemons) Drop(rowID int64) {
	d.mu.Lock()
	d.Dropped = append(d.Dropped, rowID)
	delete(d.Live, rowID)
	told := d.OnDrop
	d.mu.Unlock()
	if told != nil {
		told(rowID)
	}
}

// DropsOf is how often the row's daemon was dropped.
func (d *Daemons) DropsOf(rowID int64) (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range d.Dropped {
		if id == rowID {
			n++
		}
	}
	return n
}

func (d *Daemons) Connect(info lifecycle.DaemonInfo) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.Live == nil {
		d.Live = map[int64]lifecycle.DaemonInfo{}
	}
	d.Live[info.RowID] = info
}

func (d *Daemons) Disconnect(rowID int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.Live, rowID)
}

func (d *Daemons) Connected(rowID int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.Live[rowID]
	return ok
}

func (d *Daemons) Info(rowID int64) (lifecycle.DaemonInfo, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, ok := d.Live[rowID]
	return i, ok
}

func (d *Daemons) All() []lifecycle.DaemonInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []lifecycle.DaemonInfo
	for _, i := range d.Live {
		out = append(out, i)
	}
	return out
}

func (d *Daemons) CleanupCheck(_ context.Context, _ int64, agentID string, whole bool) lifecycle.CleanupAnswer {
	d.mu.Lock()
	defer d.mu.Unlock()
	if a, ok := d.WholeAnswers[agentID]; ok && whole {
		return a
	}
	if a, ok := d.Answers[agentID]; ok {
		return a
	}
	return lifecycle.CleanupAnswer{Found: true, Check: lifecycle.CleanupCheck{Clean: true}}
}

// Agents records what the lifecycle tells the agent machinery.
type Agents struct {
	mu        sync.Mutex
	Kicks     int
	Stopped   []string
	StopAsks  []string
	Delivered map[string][]string
	Logins    int
	Unqueues  []string
	Works     map[uuid.UUID]lifecycle.Work // what Working answers, by agent
}

func (a *Agents) Kick() { a.mu.Lock(); a.Kicks++; a.mu.Unlock() }
func (a *Agents) ContainerStopped(_ context.Context, rowID int64, _, by, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Stopped = append(a.Stopped, strconv.FormatInt(rowID, 10)+" "+by+": "+reason)
}
func (a *Agents) StopAsked(_ context.Context, rowID int64, by string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.StopAsks = append(a.StopAsks, strconv.FormatInt(rowID, 10)+" "+by)
}
func (a *Agents) Deliver(_ context.Context, agentID, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Delivered == nil {
		a.Delivered = map[string][]string{}
	}
	a.Delivered[agentID] = append(a.Delivered[agentID], text)
}
func (a *Agents) LoginsChanged() { a.mu.Lock(); a.Logins++; a.mu.Unlock() }
func (a *Agents) Unqueued(rowID int64, message string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Unqueues = append(a.Unqueues, strconv.FormatInt(rowID, 10)+": "+message)
}

func (a *Agents) Working(agent store.AgentWorktree) lifecycle.Work {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Works[agent.ID]
}

// Read reads fields under the lock.
func (a *Agents) Read(fn func(a *Agents)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fn(a)
}

// RepoID, ProjectID and Domain are the fixture's repository, project and domain.
const (
	RepoID    = "00000000-0000-4000-8000-000000000013"
	ProjectID = "00000000-0000-4000-8000-00000000000e"
	// PlatformProjectID is the platform's own project, qits, whose desk is the platform's.
	PlatformProjectID = "00000000-0000-4000-8000-0000000000a1"
	Domain            = "example.test"
)

// Env is a lifecycle over the fakes and a fresh database.
type Env struct {
	Service *lifecycle.Service
	Tokens  *Tokens
	Repos   *Repos
	Daemons *Daemons
	Agents  *Agents
	Bus     *testkit.Bus
	Logs    *testkit.LogRecords
	// Nodes is the fake nodes-control wired by New (nil when New was given an explicit URL such as DownURL).
	Nodes *NodesControl
}

// WithNodes returns the fake nodes-control, creating and wiring one if New was given an explicit URL.
func (e *Env) WithNodes(t testing.TB) *NodesControl {
	t.Helper()
	if e.Nodes == nil {
		e.Nodes = NewNodesControl(t)
		e.Service.Containers = &nodescontrol.Client{BaseURL: e.Nodes.URL, HTTP: &http.Client{Timeout: 10 * time.Second}}
		e.Service.Subject = Subject
	}
	return e.Nodes
}

// FillFromMirror turns the filling of new workspaces on, with a git mirror on each of the nodes given:
// the fixture's repository counts as its project's wrapper.
func (e *Env) FillFromMirror(nodes ...string) {
	e.Service.FillFromMirror = func(context.Context, int64) bool { return true }
	e.Service.FillProjects = func(context.Context) ([]workspacefill.Project, error) {
		return []workspacefill.Project{{ID: PlatformProjectID, Slug: "qits", Wrapper: "qits-qits"}, {ID: ProjectID, Slug: "billing", Wrapper: "invoices"}}, nil
	}
	e.Service.ProjectID = func(_ context.Context, slug string) (string, bool, error) {
		return PlatformProjectID, slug == lifecycle.PlatformProject, nil
	}
	e.Nodes.Snapshot(func(nc *NodesControl) {
		nc.Mirrors = nil
		for _, name := range nodes {
			id := ""
			for _, nd := range nc.Nodes {
				if nd.Target == name {
					id = nd.ID
				}
			}
			nc.Mirrors = append(nc.Mirrors, nodescontrol.Mirror{
				Node:     nodescontrol.NodeRef{ID: id, Target: name},
				Serves:   true,
				Reported: &nodescontrol.MirrorReported{Serves: nodescontrol.MirrorServes{Git: true}},
			})
		}
	})
}

// PlaceOn sets the placement nodes.
func (e *Env) PlaceOn(t testing.TB, nodes ...string) {
	t.Helper()
	if _, err := e.Service.SetPlacementNodes(context.Background(), nodes, "test"); err != nil {
		t.Fatal(err)
	}
}

// Settings are the defaults, with short waits for tests.
func Settings() config.Lifecycle {
	return config.Lifecycle{
		Domain: Domain, DaemonHost: "workspaces", ImageVersion: pinned(),
		Timezone: "UTC", DaemonAPIToken: "qits-workspace-daemon", AutoPush: true,
		MemoryLimit: "6g", MemorySwapLimit: "8g", OOMScoreAdj: 600,
		LeaseReconcile: 30 * time.Second, LeaselessGrace: 5 * time.Minute, LoginReconcile: 5 * time.Minute,
		CommissionReconcile: time.Hour, ProvisionConnectTimeout: 2 * time.Second, LateDaemonGrace: 5 * time.Minute, AdhocConnectTimeout: 3 * time.Second, AdhocReportGrace: 10 * time.Minute, ProvisionTimeout: 5 * time.Second,
		ContainerMemoryMb: 6144, ProjectContainerMemoryMb: 3072, WorkerContainerMemoryMb: 6144, ContainerReconcile: 10 * time.Second, PrepareTimeout: 5 * time.Second,
		FillMemoryMb: 1024, FillTimeout: 5 * time.Second, DirectorySweep: 10 * time.Minute,
	}
}

// pinned is the workspace image version docker/Dockerfile pins, which
// config.Load hands the lifecycle when no override is set.
func pinned() string {
	v, err := docker.WorkspaceVersion()
	if err != nil {
		panic(err)
	}
	return v
}

// New is a lifecycle over the fakes. nodesURL "" starts a fake nodes-control.
func New(t testing.TB, nodesURL string) *Env {
	t.Helper()
	e := &Env{Tokens: &Tokens{}, Daemons: &Daemons{}, Agents: &Agents{}, Bus: &testkit.Bus{}, Logs: &testkit.LogRecords{},
		Repos: &Repos{Byid: map[string]lifecycle.RepositoryWithProject{
			RepoID: {Repository: lifecycle.Repository{ID: RepoID, Name: "invoices", MainBranch: "master"}, ProjectID: ProjectID}}}}
	if nodesURL == "" {
		e.Nodes = NewNodesControl(t)
		nodesURL = e.Nodes.URL
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	e.Service = lifecycle.New(&lifecycle.Service{
		Settings: Settings(), DB: testkit.Database(t),
		Containers: &nodescontrol.Client{BaseURL: nodesURL, HTTP: &http.Client{Timeout: 10 * time.Second}},
		Subject:    Subject,
		Tokens:     e.Tokens, Repositories: e.Repos,
		Registry: e.Daemons, AgentDaemons: e.Daemons, Agents: e.Agents, Bus: e.Bus, Log: e.Logs.Logger(log.Handler()),
	})
	ctx, cancel := context.WithCancel(context.Background())
	e.Service.SetBackground(ctx)
	t.Cleanup(func() {
		cancel()
		e.Service.Wait()
	})
	return e
}

// Stops are the workspaces told stopped so far: workspace, by, reason and agents (no event says it).
func (e *Env) Stops() []map[string]any { return e.Logs.With("a workspace was stopped") }

// Names are the names of the events published so far.
func (e *Env) Names() []string {
	var out []string
	for _, ev := range e.Bus.Snapshot() {
		out = append(out, ev.Name)
	}
	return out
}

// Agent puts a live, RUNNING agent of work item entity on row rowID; with a
// command it may hold worktrees there.
func (e *Env) Agent(t testing.TB, id uuid.UUID, rowID int64, entity string, withCommand bool) uuid.UUID {
	t.Helper()
	q := store.New(e.Service.DB)
	workID, branch := uuid.NewString(), "ticket/"+entity
	a, err := q.InsertAgent(context.Background(), store.InsertAgentParams{ID: id, RepositoryID: RepoID,
		WorkID: &workID, EntityID: &entity, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	a.WorkspaceID, a.RunState = &rowID, apigen.AgentRunStateRunning.String()
	if withCommand {
		cmd := "cmd-1"
		a.CommandID = &cmd
	}
	if _, err := q.UpdateAgent(context.Background(), agentUpdate(a)); err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// ProjectAgent puts a live, RUNNING agent of the project on row rowID, which it may hold worktrees
// in, and answers it with its token's subject.
func (e *Env) ProjectAgent(t testing.TB, rowID int64, name string) (uuid.UUID, string) {
	t.Helper()
	q := store.New(e.Service.DB)
	project, slug, surface, kind := ProjectID, "billing", "project."+name, "named-agent"
	a, err := q.InsertProjectAgent(context.Background(), store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: RepoID,
		ProjectSlug: &slug, AgentName: &name, Surface: &surface, TokenKind: &kind, TokenContext: &project,
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateQueued.String(), CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	subject, cmd := "tok-"+a.ID.String(), "cmd-"+name
	if _, err := e.Service.DB.Exec(context.Background(), "update agent_worktree set run_state = 'RUNNING', workspace_id = $1, "+
		"command_id = $2, commissioned_token_subject = $3 where id = $4", rowID, cmd, subject, a.ID); err != nil {
		t.Fatal(err)
	}
	return a.ID, subject
}

// Row sets the slot's columns as a fixture needs them: its workspace id and
// every column UpdateWorkspace writes.
func (e *Env) Row(t testing.TB, w store.Workspace) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.Service.DB.Exec(ctx, "update workspace set workspace_id = $1 where id = $2", w.WorkspaceID, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.New(e.Service.DB).UpdateWorkspace(ctx, w.UpdateParams()); err != nil {
		t.Fatal(err)
	}
}

func agentUpdate(a store.AgentWorktree) store.UpdateAgentParams {
	return store.UpdateAgentParams{
		ID: a.ID, WorkspaceID: a.WorkspaceID, WorkID: a.WorkID,
		EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: a.WrapperBranch,
		Harness: a.Harness, State: a.State, RunState: a.RunState, SessionID: a.SessionID,
		CommandID: a.CommandID, EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus,
		EntityBlocked: a.EntityBlocked, BlockSource: a.BlockSource, BlockAuthor: a.BlockAuthor,
		PendingText: a.PendingText, PendingCompact: a.PendingCompact, SaidID: a.SaidID, SaidText: a.SaidText,
		SaidAt: a.SaidAt, SaidFirstAt: a.SaidFirstAt, SaidTries: a.SaidTries,
		CommissionedTokenID: a.CommissionedTokenID, CommissionedTokenSubject: a.CommissionedTokenSubject,
		CommissionedToken: a.CommissionedToken, GitRefs: a.GitRefs, WaitingSince: a.WaitingSince,
		LastActivityAt: a.LastActivityAt, CleanupPromptedAt: a.CleanupPromptedAt,
		ObsoleteAt: a.ObsoleteAt, BranchConsumedAt: a.BranchConsumedAt,
		ConsumedVersion: a.ConsumedVersion, ConsumedCommit: a.ConsumedCommit,
		StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt,
		StartedWorkspaceID: a.StartedWorkspaceID, NudgedAt: a.NudgedAt, NudgeCount: a.NudgeCount,
		BlockedAt: a.BlockedAt, DeskAskedAt: a.DeskAskedAt, AttentionCode: a.AttentionCode,
		AttentionReason: a.AttentionReason, AttentionSince: a.AttentionSince,
		AttentionWaitID: a.AttentionWaitID, PlacedAt: a.PlacedAt, StartedAt: a.StartedAt,
		QueuedAt: a.QueuedAt, ProvisionFailures: a.ProvisionFailures,
		ProvisionFailureCause: a.ProvisionFailureCause, ProvisionFailureSlots: a.ProvisionFailureSlots,
		RemovedAt: a.RemovedAt,
	}
}
