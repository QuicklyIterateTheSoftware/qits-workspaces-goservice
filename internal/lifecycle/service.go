package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// OwnerApp is the name qits-system gives this service's leases: its client
// id without the environment prefix. qits-system admits it to WORKSPACE
// slots only once its tenants map names it.
const OwnerApp = "qits-workspaces-goservice"

// endingDeadline is how long a verb waits for a previous lease to end.
const endingDeadline = 60 * time.Second

// endStartTimeout bounds the write that ends a start whose caller may be gone.
const endStartTimeout = 10 * time.Second

// DB is the database the lifecycle writes. *db.Pool is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Publisher publishes events. *eventstream.Bus is one.
type Publisher interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Service is the workspace lifecycle on execution targets.
type Service struct {
	Settings config.Lifecycle
	DB       DB
	// Leases is qits-system's client. The ad-hoc leases are not there but here (leasesOf).
	Leases       Leases
	Tokens       Tokens
	Repositories Repositories
	Registry     Registry
	AgentDaemons AgentDaemons
	Agents       Agents
	Bus          Publisher
	Processes    *Processes
	Log          *slog.Logger
	// OnChange, when set, hears that a row's runtime moved: the hint the
	// workspace event stream (qits-3347) sends.
	OnChange func(repositoryID string, rowID int64)
	// Feed, when set, tells the open pages which agents changed (qits-5603).
	Feed *feed.Feed
	// OnResolved, when set, hears that a row was resolved: what other
	// contexts drop with it (prompt drafts, qits-3344).
	OnResolved func(ctx context.Context, rowID int64)
	// BeforeEnd, when set, runs before a row's container is stopped, deleted or
	// released on purpose, while its daemon is still connected: the last sync of
	// the memory files (qits-5408). It bounds itself, and its failure stops nothing.
	BeforeEnd func(ctx context.Context, rowID int64)
	// AgentActivity, when set, is a row's agents' activity rollup
	// (qits-3344): the workspace's agentActivity.
	AgentActivity func(rowID int64) *string
	// OnWorkerMemoryApplied, when set, notifies the worker that a waiting memory grant is now in force (qits-5869).
	OnWorkerMemoryApplied func(ctx context.Context, req store.WorkerMemoryRequest, effectiveMb int)
	// TrustAnchors, when set, is today's platform CA bundle (PEM), or "" while none is held: a new
	// lease's QITS_TRUST_ANCHORS (Java RunnerWorkspaceSpecs, qits-2634).
	TrustAnchors func() string
	// AgentConfigurations, when set, fetches GET /projects/api/agent-configuration/document
	// to inject into new workspace containers (qits-4213).
	AgentConfigurations AgentConfigurations
	// Containers is nodes-control (qits-5341), the second home of a workspace's container; nil keeps
	// every workspace on leases.
	Containers Containers
	// Subject is the subject of this service's own token, by which nodes-control names its percentages (allotments.go).
	Subject string
	// Issues, when set, files the issue of a desk that does not run (deskwaits.go); nil leaves it at the WARN.
	Issues Issues
	// CredentialVolumes, when set, tells the credential volume of each node (qits-system's targets).
	CredentialVolumes CredentialVolumes
	// TargetReserves tells what each qits-system target keeps of its node for releases (qits-5341); nil
	// leaves no room on a node, as qits-system's answer would when it fails.
	TargetReserves TargetReserves
	// FillProjects, when set, lists every project's wrapper: what a new workspace is filled with on its
	// node (qits-5400, directories.go).
	FillProjects func(ctx context.Context) ([]workspacefill.Project, error)
	// ProjectID is the UUID of the project with the slug, for the name of the session volume (sessions.go).
	// With nil each project has its own.
	ProjectID func(ctx context.Context, slug string) (id string, found bool, err error)
	// FillFromMirror, when set, tells whether a new placement of the row gets a directory filled from the
	// node's git mirror (filltoggle.go), instead of a volume its daemon clones into.
	FillFromMirror func(ctx context.Context, rowID int64) bool
	// AgyTermsAccepted, when set, tells whether the owner has accepted Antigravity's terms (agytermstoggle.go).
	AgyTermsAccepted func(ctx context.Context) bool
	// SlotCapacity, when set, reads qits-system's WORKSPACE capacity: the lease targets' part of the
	// desk's capacity (Capacity).
	SlotCapacity SlotCapacity
	// Egress, when set, supplies shared Claude and Antigravity login status from qits-egress (qits-5829).
	Egress EgressLogins
	// LoginIssues, when set, opens/resolves qits-projects ISSUEs for qits-egress login outages (qits-5829).
	LoginIssues LoginIssueSweeper
	// KeepContainer, when set, reports containers owned by active sign-ins so ReconcileContainers leaves them alone.
	KeepContainer func(containerID string) bool
	// CleanupSignIns, when set, reaps orphaned sign-in containers during startup and container reconcile.
	CleanupSignIns func(ctx context.Context)

	// pause is the wait between two reads of an ending lease; 500ms when zero.
	pause time.Duration
	clock atomic.Pointer[func() time.Time]
	// began is when this process began; outcomeAfter is the constant, or a test's.
	began        time.Time
	outcomeAfter time.Duration

	q    *store.Queries
	base context.Context
	wg   sync.WaitGroup

	mu             sync.Mutex
	starts         map[int64]*Process
	asked          map[string]bool // the leases this process asked qits-system for (livefeed.go)
	awaiting       map[int64]home  // the home whose daemon this process waits for, by row
	provisions     map[int64]*provisionSlot
	late           map[int64]lateRow // the rows FAILED for the connect limit (latedaemon.go)
	leaselessSince map[int64]time.Time
	tokenSince     map[int64]heldToken // the lease reconcile's alone
	reportable     time.Time           // since when the CLIs can report; the lease reconcile's alone
	refreshedTo    map[string]refreshed
	names          map[string]heldName
	logins         *Logins
	// waiting are the processes that narrate a start that waits (waitingstarts.go), by row; retryWaiting is
	// when such a start is tried again, saidWaiting when its row says anew why it waits. wake runs the pass.
	waiting                   map[int64]*Process
	retryWaiting, saidWaiting map[int64]time.Time
	// placing are the starts on nodes-control that this process is making, by row; answerWithin is how long
	// the caller of one waits for its outcome (nodes.go).
	placing      map[int64]*placing
	answerWithin time.Duration
	// placeLock lets one start at a time into placeOn.
	placeLock sync.Mutex
	// unfilled are the nodes that could not fill a workspace lately (directories.go), by name.
	unfilled map[string]unfilledNode
	// doubleNames are the names that two nodes have, as the log said them last.
	doubleNames string
	// pulls are the pulls of images onto nodes, by both; pullWithin is how long one may take. recreates are the recreates that wait
	// for one, by row, and without is since when a row has had no container (imagefirst.go).
	pulls      map[string]*imagePull
	pullWithin time.Duration
	recreates  map[int64]*recreating
	without    map[int64]time.Time
	// notRenewedFor is why a row was last told not to be renewed, by row.
	notRenewedFor map[int64]string
	// turns are the starts that a node refused whose percentages apply, by row; refusedJobs the ids of the containers that
	// prepare, fill or clean and were refused (allotments.go).
	turns       map[int64]*turn
	refusedJobs map[string]refusedJob
	// unfiled are the reasons why no issue could be filed that this process has said, by trouble (deskwaits.go).
	unfiled map[int64]map[string]bool
	wake    chan struct{}
}

// New is a Service over its parts. A nil Registry, AgentDaemons or Agents
// stands for the parts not wired yet (NoDaemons, NoAgents).
func New(s *Service) *Service {
	if s.Registry == nil {
		s.Registry = NoDaemons{}
	}
	if s.AgentDaemons == nil {
		s.AgentDaemons = NoDaemons{}
	}
	if s.Agents == nil {
		s.Agents = NoAgents{}
	}
	if s.Processes == nil {
		s.Processes = NewProcesses()
	}
	if s.clock.Load() == nil {
		s.setClock(time.Now)
	}
	if s.pause == 0 {
		s.pause = 500 * time.Millisecond
	}
	s.q = store.New(s.DB)
	s.reportable = s.now()
	s.base = context.Background()
	s.starts = map[int64]*Process{}
	s.asked = map[string]bool{}
	s.began, s.outcomeAfter = s.now(), outcomeAfter
	s.awaiting = map[int64]home{}
	s.provisions = map[int64]*provisionSlot{}
	s.late = map[int64]lateRow{}
	s.leaselessSince = map[int64]time.Time{}
	s.tokenSince = map[int64]heldToken{}
	s.refreshedTo = map[string]refreshed{}
	s.names = map[string]heldName{}
	s.logins = &Logins{}
	s.waiting = map[int64]*Process{}
	s.retryWaiting, s.saidWaiting = map[int64]time.Time{}, map[int64]time.Time{}
	s.unfilled = map[string]unfilledNode{}
	s.turns, s.refusedJobs = map[int64]*turn{}, map[string]refusedJob{}
	s.placing, s.answerWithin = map[int64]*placing{}, answerWithin
	s.unfiled = map[int64]map[string]bool{}
	s.pulls, s.pullWithin = map[string]*imagePull{}, pullLimit
	s.recreates, s.without = map[int64]*recreating{}, map[int64]time.Time{}
	s.notRenewedFor = map[int64]string{}
	s.wake = make(chan struct{}, 1)
	return s
}

// now is the service's clock: time.Now, or a test's.
func (s *Service) now() time.Time { return (*s.clock.Load())() }

func (s *Service) setClock(now func() time.Time) { s.clock.Store(&now) }

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// background is the context work outliving a request runs under: the one Run
// was given, so a stop ends it.
func (s *Service) background() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.base
}

func (s *Service) tx(ctx context.Context, fn func(q *store.Queries) error) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := fn(s.q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) changedHint(repositoryID string, rowID int64) {
	if s.OnChange != nil {
		s.OnChange(repositoryID, rowID)
	}
}

// --- reads -----------------------------------------------------------------------------------

// Workspace is the Java WorkspaceDto, its fields in its order. The fields of
// columns this service does not keep answer as the store's header says:
// parent, branch null, admin false, placement TARGET.
type Workspace = apigen.WorkspaceDto

// requireRepository is Java's RepositoryLookup.require: 404 for an unknown
// repository, an error when the githost did not answer.
func (s *Service) requireRepository(ctx context.Context, id string) (Repository, error) {
	repo, found, err := s.Repositories.Find(ctx, id)
	if err != nil {
		return Repository{}, err
	}
	if !found {
		return Repository{}, notFound("Repository not found: %s", id)
	}
	return repo, nil
}

// requireRepositoryWithProject is requireRepository with the project's UUID:
// an error too when that cannot be told now.
func (s *Service) requireRepositoryWithProject(ctx context.Context, id string) (RepositoryWithProject, error) {
	repo, found, err := s.Repositories.FindWithProject(ctx, id)
	if err != nil {
		return RepositoryWithProject{}, err
	}
	if !found {
		return RepositoryWithProject{}, notFound("Repository not found: %s", id)
	}
	return repo, nil
}

func (s *Service) requireActive(ctx context.Context, id int64) (store.Workspace, error) {
	row, err := s.q.FindActiveWorkspace(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, notFound("Workspace not found: %d", id)
	}
	return row, err
}

// List is a repository's ACTIVE workspaces (listWorkspaces).
func (s *Service) List(ctx context.Context, repositoryID string) ([]Workspace, error) {
	repo, err := s.requireRepository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListActiveWorkspacesByRepository(ctx, store.ListActiveWorkspacesByRepositoryParams(refOf(repo, repositoryID)))
	if err != nil {
		return nil, err
	}
	latest, err := s.latestDaemon(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Workspace, 0, len(rows))
	for _, row := range rows {
		out = append(out, s.dto(row, repo, latest))
	}
	return out, nil
}

// ListAll is the ACTIVE workspaces of every repository, or of those of the project with this slug
// (qits-5418). The repositories are named as the rows name them, and none is asked for at the git host,
// so their main branches are left out.
func (s *Service) ListAll(ctx context.Context, project string) ([]Workspace, error) {
	rows, err := s.q.ListActiveWorkspacesOfProject(ctx, project)
	if err != nil {
		return nil, err
	}
	latest, err := s.latestDaemon(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Workspace, 0, len(rows))
	for _, row := range rows {
		named := row.Repository()
		out = append(out, s.dto(row, Repository{ID: named.RepositoryID, Name: named.RepositoryName, ProjectSlug: named.RepositoryProject}, latest))
	}
	return out, nil
}

// Get is one ACTIVE workspace (getWorkspace).
func (s *Service) Get(ctx context.Context, id int64) (Workspace, error) {
	row, err := s.requireActive(ctx, id)
	if err != nil {
		return Workspace{}, err
	}
	list, err := s.List(ctx, row.Repository().Key())
	if err != nil {
		return Workspace{}, err
	}
	for _, w := range list {
		if w.ID == id {
			return w, nil
		}
	}
	return Workspace{}, notFound("Workspace not found: %d", id)
}

func (s *Service) dto(row store.Workspace, repo Repository, latest *DaemonInfo) Workspace {
	w := Workspace{
		ID: row.ID, WorkspaceID: row.WorkspaceID, Repository: nullable(repo.Name), ProjectSlug: nullable(repo.ProjectSlug),
		RepositoryMainBranch: nullable(repo.MainBranch),
		Status:               enum.Of(apigen.ParseWorkspaceStatus, row.Status), RuntimeStatus: enum.Of(apigen.ParseWorkspaceRuntimeStatus, row.RuntimeStatus), RuntimeError: row.RuntimeError,
		Preamble: row.Preamble, Result: row.Result, CreatedAt: row.CreatedAt.UTC(), ResolvedAt: row.ResolvedAt,
		Placement: apigen.WorkspacePlacementTarget, LeaseID: idText(row.LeaseID),
		TargetName: s.logins.targetName(row.TargetID), AgentConfigurationError: enum.Or(row.AgentConfigurationError),
		OomKills: row.OomKills, OomScope: row.OomScope, QueuedAt: row.QueuedAt, RecreateRequestedAt: row.RecreateRequestedAt,
		Node: enum.Or(row.Node), Home: enum.Of(apigen.ParseWorkspaceHome, deref(row.Home)),
		Adhoc: enum.Set(row.Adhoc), Leader: enum.Or(row.Leader), Host: enum.Or(row.Host), Admin: row.AdminAgents,
		Parent: nil, Branch: nil, Ahead: 0, Behind: 0, ConflictsWithParent: false, Clean: nil, AgentActivity: nil, DaemonConnectedAt: nil, DaemonVersion: nil, DaemonBuildTime: nil, DaemonOutdated: nil, AffectedAgentIds: nil,
	}
	if row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() {
		if info, ok := s.Registry.Info(row.ID); ok {
			at := info.ConnectedAt
			w.DaemonConnectedAt = &at
			w.DaemonVersion = nullable(info.Version)
			w.DaemonBuildTime = info.BuildTime
			w.AgentActivity = enum.Ptr(apigen.ParseAgentActivityState, info.Activity)
			if info.BuildTime != nil && latest != nil && latest.BuildTime != nil && info.BuildTime.Before(*latest.BuildTime) {
				yes := true
				w.DaemonOutdated = &yes
			}
		}
	}
	return w
}

// idText is an id as the answers name it, nil for none.
func idText(id *uuid.UUID) *string {
	if id == nil {
		return nil
	}
	s := id.String()
	return &s
}

// latestDaemon is the newest build among the daemons on nodes. An ad-hoc one
// says what its leader's machine likes, so it never makes another outdated.
func (s *Service) latestDaemon(ctx context.Context) (*DaemonInfo, error) {
	adhoc, err := s.q.ListActiveAdhocWorkspaceIDs(ctx)
	if err != nil {
		return nil, err
	}
	return latestDaemon(slices.DeleteFunc(s.Registry.All(), func(d DaemonInfo) bool {
		return slices.Contains(adhoc, d.RowID)
	})), nil
}

// latestDaemon is the newest daemon build connected anywhere: build time
// first, then version; nil when none reports a build time.
func latestDaemon(all []DaemonInfo) *DaemonInfo {
	var best *DaemonInfo
	for i := range all {
		d := all[i]
		if d.BuildTime == nil {
			continue
		}
		if best == nil || d.BuildTime.After(*best.BuildTime) ||
			(d.BuildTime.Equal(*best.BuildTime) && d.Version > best.Version) {
			best = &d
		}
	}
	return best
}

// ActiveProcess is the id of the row's running technical process, "" when
// none runs.
func (s *Service) ActiveProcess(ctx context.Context, id int64) (string, error) {
	if _, err := s.requireActive(ctx, id); err != nil {
		return "", err
	}
	return s.Processes.ActiveFor(id), nil
}

// LiveAgentIDs are the ids of the live agents placed in the row, oldest
// first: the agents a container verb affects.
func (s *Service) LiveAgentIDs(ctx context.Context, rowID int64) ([]string, error) {
	agents, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(agents))
	for i, a := range agents {
		ids[i] = a.ID.String()
	}
	return ids, nil
}

// ProjectOf is the slug of the project of a workspace row of any status, for the desk
// binding: found = false when no such row exists, "" when the project
// cannot be resolved.
func (s *Service) ProjectOf(ctx context.Context, rowID int64) (string, bool, error) {
	row, err := s.q.GetWorkspace(ctx, rowID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	repo, found, err := s.Repositories.Find(ctx, row.Repository().Key())
	if err != nil || !found {
		return "", true, nil
	}
	return repo.ProjectSlug, true, nil
}

// --- the verbs ------------------------------------------------------------------------------

// reason is Java's TargetPlacement.reason: the verb, and who.
func reason(verb, by string) string {
	if strings.TrimSpace(by) == "" {
		return verb
	}
	return leases.CutReason(verb + " by " + by)
}

// refOf is how a row names repo, which was found by key.
func refOf(repo Repository, key string) store.Repository {
	r := repo.Ref()
	r.RepositoryID = cmp.Or(r.RepositoryID, store.RepositoryID(key))
	return r
}

// CreateSlot opens a new slot for a repository and starts it, unnarrated
// (Java WorkspaceService.createSlot): the agent scheduler's call (qits-3344).
func (s *Service) CreateSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return s.createSlot(ctx, repositoryID, "work", func(q *store.Queries, r store.Repository) (store.Workspace, error) {
		project, name := r.Names()
		return q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, CausationID: causation(ctx)})
	})
}

// CreateStandingSlot opens a new dedicated slot for a standing project agent
// and starts it, unnarrated (qits-4213).
func (s *Service) CreateStandingSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return s.createSlot(ctx, repositoryID, "standing", func(q *store.Queries, r store.Repository) (store.Workspace, error) {
		project, name := r.Names()
		return q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, CausationID: causation(ctx)})
	})
}

// CreateProjectSlot opens the workspace a project's agents share and starts
// it, unnarrated (qits-4851). A repository has one: a second is refused by
// the database.
func (s *Service) CreateProjectSlot(ctx context.Context, repositoryID string) (store.Workspace, error) {
	return s.createSlot(ctx, repositoryID, "project", func(q *store.Queries, r store.Repository) (store.Workspace, error) {
		project, name := r.Names()
		return q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: r.RepositoryID, RepositoryProject: project, RepositoryName: name, CausationID: causation(ctx)})
	})
}

func (s *Service) createSlot(ctx context.Context, repositoryID, kind string, insert func(*store.Queries, store.Repository) (store.Workspace, error)) (store.Workspace, error) {
	repo, err := s.requireRepository(ctx, repositoryID)
	if err != nil {
		return store.Workspace{}, err
	}
	var row store.Workspace
	err = s.tx(ctx, func(q *store.Queries) error {
		var err error
		if row, err = insert(q, refOf(repo, repositoryID)); err != nil {
			return err
		}
		return s.recordEvent(ctx, q, row.ID, apigen.WorkspaceEventTypeCreated.String())
	})
	if err != nil {
		return row, err
	}
	if _, err := s.beginStart(ctx, row, false); err != nil {
		s.log().Debug("a new slot could not start yet", "workspace", row.ID, "kind", kind, "error", err)
	}
	return row, nil
}

// Start starts the row's container (ensure-container) and answers the id of
// the technical process narrating it, or of the start it joined. While the
// row's old container is still ending on its node the start waits (qits-5432).
func (s *Service) Start(ctx context.Context, id int64) (string, error) {
	row, err := s.requireOnNode(ctx, id)
	if err != nil {
		return "", err
	}
	if p, waits, err := s.waitForOld(ctx, row); waits || err != nil {
		return p, err
	}
	if why := s.pausedStart(row); why != "" {
		return "", &Refusal{Status: http.StatusConflict, Code: CodeNoSpace, Message: why}
	}
	return s.beginStart(ctx, row, true)
}

func (s *Service) beginStart(ctx context.Context, row store.Workspace, narrate bool) (string, error) {
	if (row.LeaseID != nil || placedOnNodes(row)) && live(row.RuntimeStatus) {
		s.mu.Lock()
		open := s.starts[row.ID]
		s.mu.Unlock()
		if open != nil {
			if narrate {
				return open.ID, nil
			}
			return "", nil
		}
		if !narrate {
			return "", nil
		}
		p := s.Processes.Begin(row.ID)
		note := "Already " + strings.ToLower(row.RuntimeStatus) + " — nothing to do."
		if row.RuntimeStatus == apigen.WorkspaceRuntimeStatusQueued.String() && strings.TrimSpace(deref(row.RuntimeError)) != "" {
			note = "Waiting for a workspace slot: " + *row.RuntimeError
		} else if isStoppedByMaintenance(row) {
			note = "Its container is " + *row.RuntimeError + "."
		}
		p.CompleteNoOp(segQueued, note)
		return p.ID, nil
	}
	if p := s.placingNow(row); p != nil {
		return s.joinPlacing(row, p, narrate), nil
	}
	pl, err := newPlane(s.Settings.Domain)
	if err != nil {
		if err := s.decommission(ctx, row.ID); err != nil {
			return "", err
		}
		return s.failUnplaceable(ctx, row, "", err.Error(), nil, narrate)
	}
	nodes, err := s.onNodes(ctx, row)
	if err != nil {
		return "", err
	}
	if err := s.retirePreviousLease(ctx, row.ID, "start", "retired by a new start"); err != nil {
		return "", err
	}
	// A token still there with no lease is a dead start's, or one of a start this one overtakes.
	// A waiting start overtakes none: of two that try it at once, the first to store its token goes on.
	if !waitsToStart(row) {
		if err := s.decommission(ctx, row.ID); err != nil {
			return "", err
		}
	}
	tokenID, found, err := s.mintLeaseToken(ctx, row)
	if err != nil {
		return s.failUnplaceable(ctx, row, "", err.Error(), nil, narrate)
	}
	if found != startOurs {
		return s.leaveAlone(row, found, "its token is another start's", nil, narrate)
	}
	current, err := s.requireActive(ctx, row.ID)
	if err != nil {
		if _, closed := AsRefusal(err); !closed {
			s.noteNoStart(ctx, row, tokenID, workspaceUnread+err.Error())
		}
		return "", err
	}
	if deref(current.CommissionedTokenID) != tokenID {
		return s.leaveAlone(row, startOvertaken, "its token was taken off", nil, narrate)
	}
	repo, err := s.requireRepositoryWithProject(ctx, current.Repository().Key())
	if err != nil {
		return s.failUnplaceable(ctx, row, tokenID, specUncomposed+err.Error(), nil, narrate)
	}
	// The daemon clones by the project's UUID and compares projects by it, and the session volume is named by one.
	if !row.Adhoc && parseUUID(repo.ProjectID) == nil {
		return s.failUnplaceable(ctx, row, tokenID, codeProjectUnknown+": the githost names no project that qits-projects lists for the repository "+
			current.Repository().Key()+", and a workspace needs one for its checkout and its session files", nil, narrate)
	}
	var agentConfigJSON, unconfigured string // unconfigured: why the container starts without the document
	if s.AgentConfigurations != nil {
		res, err := s.AgentConfigurations.Fetch(ctx)
		switch {
		case err == nil:
			agentConfigJSON = res.Raw
		case row.ProjectAgents:
			// Without their prompts these are other agents with the same rights (qits-5154).
			return s.failUnplaceable(ctx, row, tokenID, codeNoAgentConfig+": "+err.Error(), nil, narrate)
		default:
			unconfigured = err.Error()
		}
	}
	spec := composeSpec(s.Settings, pl, workspaceRow{ID: current.ID, WorkspaceID: current.WorkspaceID,
		RepositoryID: cmp.Or(deref(current.RepositoryID), repo.ID), Token: deref(current.CommissionedToken),
		TokenSubject: deref(current.CommissionedTokenSubject), ProjectAgents: current.ProjectAgents}, repo, s.trustAnchors(), agentConfigJSON)
	if nodes {
		if unconfigured != "" {
			s.log().Warn("a workspace starts without its agent configuration", "workspace", row.ID, "reason", unconfigured)
		}
		return s.place(ctx, row, current, repo, spec, tokenID, unconfigured, narrate)
	}
	if row.Adhoc {
		token, err := s.newDaemonAPIToken(ctx, row.ID)
		if err != nil {
			s.noteNoStart(ctx, row, tokenID, codeTargetUnavailable+": "+err.Error())
			return "", unavailable(row.ID, "start", err.Error())
		}
		var readable bool
		if spec, readable = forPerson(spec, token); !readable {
			unconfigured = errUnreadableConfiguration.Error()
		}
	}
	if unconfigured != "" {
		s.log().Warn("a workspace starts without its agent configuration", "workspace", row.ID, "reason", unconfigured)
	}
	var process *Process
	if narrate {
		process = s.beginProcess(row.ID)
		process.OpenSegment(segQueued)
		process.AppendLine(segQueued, "Asking for a workspace slot.")
		if unconfigured != "" {
			process.AppendLine(segQueued, "Starting without the agent configuration, so without its prompts and MCP servers: "+unconfigured)
		}
		s.mu.Lock()
		s.starts[row.ID] = process
		s.mu.Unlock()
	}
	slot := s.expectProvision(row.ID)
	var l leases.Lease
	if row.Adhoc {
		l, err = s.keepLease(ctx, row, spec)
	} else {
		l, err = s.Leases.CreateLease(ctx, leases.CreateLease{SlotType: leases.SlotWorkspace, OwnerRef: strconv.FormatInt(row.ID, 10),
			WorkKey: workKey(row.ID), Spec: spec,
			// The project's own agents get a slot no other workspace may take (qits-4851).
			Reserved: row.ProjectAgents})
	}
	if err != nil {
		s.forgetStart(row.ID, process)
		s.forgetProvisionSlot(row.ID, slot)
		msg := refusalText(err)
		if r, ok := leases.AsRefused(err); ok && r.Permanent() {
			return s.failUnplaceable(ctx, row, tokenID, codeTargetRefused+": "+msg, process, narrate)
		}
		s.noteNoStart(ctx, row, tokenID, codeTargetUnavailable+": "+msg)
		if process != nil {
			process.CompleteNoOp(segQueued, msg)
		}
		return "", unavailable(row.ID, "start", msg)
	}
	leaseID := parseUUID(l.ID)
	if leaseID == nil {
		s.forgetStart(row.ID, process)
		s.forgetProvisionSlot(row.ID, slot)
		s.noteNoStart(ctx, row, tokenID, codeTargetUnavailable+": qits-system named no lease")
		return "", unavailable(row.ID, "start", "qits-system named no lease")
	}
	if !row.Adhoc {
		s.mu.Lock()
		s.asked[l.ID] = true
		s.mu.Unlock()
	}
	now := s.now().UTC()
	n, err := s.q.RecordLease(ctx, store.RecordLeaseParams{ID: row.ID, LeaseID: *leaseID, TargetID: parseUUID(l.TargetID),
		Detail: truncated(strings.TrimSpace(l.Detail)), QueuedAt: &now, TokenID: tokenID,
		AgentConfigurationError: truncated(unconfigured)})
	if err != nil || n == 0 {
		s.log().Info("a workspace moved while its lease was asked for; the lease is ended", "workspace", row.ID, "lease", l.ID, "error", err)
		s.forgetStart(row.ID, process)
		s.forgetProvisionSlot(row.ID, slot)
		if _, _, err := s.leasesOf(row).EndLease(ctx, l.ID, "start lost the lease race"); err != nil {
			s.log().Warn("could not end a lease nobody holds; the reconcile will", "lease", l.ID, "error", err)
		}
		if err != nil {
			s.noteNoStart(ctx, row, tokenID, leaseUnwritten+err.Error())
		}
		if process != nil {
			process.CompleteNoOp(segQueued, "The workspace is not stopped any more — nothing to start.")
			return process.ID, nil
		}
		return "", nil
	}
	if process != nil && strings.TrimSpace(l.Detail) != "" {
		process.AppendLine(segQueued, "Waiting: "+l.Detail)
	}
	s.log().Info("a workspace asked for a lease", "workspace", row.ID, "lease", l.ID, "state", l.State)
	s.changedHint(row.Repository().Key(), row.ID)
	s.observe(ctx, l, true)
	if again, found, err := s.leasesOf(row).GetLease(ctx, l.ID); err == nil && found {
		s.observe(ctx, again, true)
	}
	if process != nil {
		return process.ID, nil
	}
	return "", nil
}

// startFound is what a start finds when it ends without a lease.
type startFound int

const (
	// startOurs: no other start has the row, so this one says why it ended.
	startOurs startFound = iota
	// startOvertaken: another start, or a stop, has the row now.
	startOvertaken
	// startClosed: the workspace is not ACTIVE any more.
	startClosed
)

// startHolds tells whether a start has the row: its token is there and no
// lease yet, or its lease lives.
func startHolds(w store.Workspace) bool {
	if w.LeaseID != nil {
		return live(w.RuntimeStatus)
	}
	return w.CommissionedTokenID != nil
}

// leaveAlone ends a start that has nothing to do any more (qits-5219): the
// row, its events and its agents belong to whoever overtook it.
func (s *Service) leaveAlone(row store.Workspace, found startFound, why string, process *Process, narrate bool) (string, error) {
	if found == startClosed {
		s.log().Info("a workspace was closed while it was starting; this start ends", "workspace", row.ID, "reason", why)
		if process != nil {
			process.CompleteNoOp(segQueued, "The workspace was closed meanwhile — nothing to start.")
		}
		return "", notFound("Workspace not found: %d", row.ID)
	}
	s.log().Info("another start or a stop has the workspace; this start ends", "workspace", row.ID, "reason", why)
	if process == nil {
		if !narrate {
			return "", nil
		}
		s.mu.Lock()
		theirs := s.starts[row.ID]
		s.mu.Unlock()
		if theirs != nil {
			return theirs.ID, nil
		}
		process = s.beginProcess(row.ID)
	}
	process.CompleteNoOp(segQueued, "The workspace was started or stopped meanwhile — nothing to start.")
	return process.ID, nil
}

// failUnplaceable writes the row FAILED with reason, a start refused before
// a lease, and fails its process with one container segment saying so. tokenID
// is this start's token, "" before it has one. A row that is not this start's
// any more is left alone.
func (s *Service) failUnplaceable(ctx context.Context, row store.Workspace, tokenID, why string, process *Process, narrate bool) (string, error) {
	found, err := s.endStart(ctx, row, tokenID, why, true)
	if err == nil && found != startOurs {
		return s.leaveAlone(row, found, why, process, narrate)
	}
	s.log().Info("a workspace cannot be placed on a target", "workspace", row.ID, "reason", why)
	if err != nil {
		return "", err
	}
	if process == nil {
		if !narrate {
			return "", nil
		}
		process = s.beginProcess(row.ID)
	}
	process.OpenSegment(segContainer)
	process.AppendLine(segContainer, why)
	process.SettleSegment(segContainer, false)
	process.FailProvision(why)
	return process.ID, nil
}

// noteNoStart ends a start that may work when it is asked for again: the
// caller is told, and the row says why too, since another start may have ended
// trusting in this one.
func (s *Service) noteNoStart(ctx context.Context, row store.Workspace, tokenID, why string) {
	if _, err := s.endStart(ctx, row, tokenID, why, false); err != nil {
		s.log().Warn("could not write why a workspace did not start; the sweep will", "workspace", row.ID, "reason", why, "error", err)
	}
}

// endStart takes the token of a start that got no lease off its row and writes
// why, FAILED when fail says so, in one transaction and only while the row is
// that start's: read is the row as the start read it. A caller that went away
// does not stop it; a start cut short that way is no failure of the workspace,
// so it is not written FAILED.
func (s *Service) endStart(ctx context.Context, read store.Workspace, tokenID, why string, fail bool) (startFound, error) {
	to := ""
	if fail {
		to = apigen.WorkspaceRuntimeStatusFailed.String()
	}
	return s.endStartTo(ctx, read, tokenID, why, to)
}

// endStartTo is endStart that writes the row's runtime status to, FAILED or STOPPED, or keeps it
// with "". A row written STOPPED takes why as its runtime error whatever it read before, and a start
// that waited goes on waiting (qits-5432). A start on nodes-control that the end of this process cut
// short waits from now on, so the next process goes on with it.
func (s *Service) endStartTo(ctx context.Context, read store.Workspace, tokenID, why, to string) (startFound, error) {
	return s.endStartWaiting(ctx, read, tokenID, why, to, false)
}

// endStartWaiting is endStartTo after which the start waits, with wait, whether it did before or not (allotments.go).
func (s *Service) endStartWaiting(ctx context.Context, read store.Workspace, tokenID, why, to string, wait bool) (startFound, error) {
	cut := ctx.Err() != nil
	if cut {
		to = ""
	}
	fail := to == apigen.WorkspaceRuntimeStatusFailed.String()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
	defer cancel()
	found := startClosed
	var row store.Workspace
	var was string
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, read.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() {
			return nil
		}
		if tokenID == "" && (startHolds(w) || stoppedMeanwhile(read, w)) || tokenID != "" && (w.LeaseID != nil || deref(w.CommissionedTokenID) != tokenID ||
			placedOnNodes(w) && live(w.RuntimeStatus)) { // its daemon connected late, and it was taken over (qits-5438)
			found = startOvertaken
			return nil
		}
		found, was = startOurs, w.RuntimeStatus
		before := w
		goesOn := cut && tokenID != "" && s.background().Err() != nil && s.placingNow(w) != nil
		if tokenID != "" {
			clearToken(&w)
		}
		if goesOn {
			s.setWaiting(&w, w.QueuedAt, waitingFor("")+": "+serviceStopped+triedByItself)
			row = w
			_, err = q.UpdateWorkspace(ctx, updateOf(w))
			return err
		}
		if to != "" {
			switch {
			case fail || !waitsToStart(w) && !wait:
				w.QueuedAt = nil
			case w.QueuedAt == nil:
				now := s.now().UTC()
				w.QueuedAt = &now
			}
			w.RuntimeStatus = to
		}
		// A row FAILED before keeps its own reason: the agents read it.
		if to != "" || was != apigen.WorkspaceRuntimeStatusFailed.String() {
			w.RuntimeError = truncated(why)
		}
		if fail {
			if err := s.noteDeskFailure(ctx, q, before, deref(w.RuntimeError)); err != nil {
				return err
			}
		}
		row = w
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil || found != startOurs {
		return found, err
	}
	s.Tokens.Delete(ctx, tokenID)
	s.changedHint(row.Repository().Key(), row.ID)
	if fail && was != apigen.WorkspaceRuntimeStatusFailed.String() {
		s.announceFailed(ctx, row)
	}
	return found, nil
}

// mintLeaseToken mints the token the row's next lease carries and stores it on
// the row, which it answers startOurs for. A row that got another start's
// token or lease meanwhile, or was closed, keeps what it has. An error is the
// runtime error saying why there is no token.
func (s *Service) mintLeaseToken(ctx context.Context, row store.Workspace) (string, startFound, error) {
	repo, err := s.requireRepository(ctx, row.Repository().Key())
	if err != nil {
		return "", startOurs, errors.New(codeTokenUnavailable + ": " + err.Error())
	}
	tok, err := s.Tokens.Commission(ctx, row.ID, "", workspaceClaim(repo, row.ID))
	if err != nil {
		return "", startOurs, errors.New(codeTokenUnavailable + ": " + err.Error())
	}
	found := startClosed
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() {
			return nil
		}
		if w.LeaseID != nil || w.CommissionedTokenID != nil || stoppedMeanwhile(row, w) {
			found = startOvertaken
			return nil
		}
		w.CommissionedTokenID, w.CommissionedTokenSubject, w.CommissionedToken = &tok.ID, nullable(tok.Subject), &tok.Value
		if w.ContainerID != nil {
			// A daemon of the old container is not this start's, whose container has the same id (qits-5438).
			s.mu.Lock()
			s.late[w.ID] = lateRow{}
			s.mu.Unlock()
		}
		found = startOurs
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil || found != startOurs {
		s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
	}
	if err != nil {
		return "", startOurs, errors.New(codeTokenUnavailable + ": it could not be stored: " + err.Error())
	}
	return tok.ID, found, nil
}

// decommission takes the token of a row with no lease off it and deletes it at
// qits-idp. A lease's token goes with its lease.
func (s *Service) decommission(ctx context.Context, rowID int64) error {
	var token string
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, rowID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.LeaseID != nil || placedOnNodes(w) && live(w.RuntimeStatus) {
			return nil // in the second case its daemon connected late, and it was taken over (qits-5438)
		}
		if token = clearToken(&w); token == "" {
			return nil
		}
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		s.log().Warn("could not take a token off a workspace", "workspace", rowID, "error", err)
		return err
	}
	s.Tokens.Delete(ctx, token)
	return nil
}

// retirePreviousLease ends the lease the row still names and waits until it
// is ENDED: 504 when it is still ending after endingDeadline, 409 when
// qits-system cannot be asked. The caller writes the row.
func (s *Service) retirePreviousLease(ctx context.Context, rowID int64, verb, why string) error {
	row, err := s.q.GetWorkspace(ctx, rowID)
	if err != nil || row.LeaseID == nil {
		return nil
	}
	id := row.LeaseID.String()
	deadline := s.now().Add(endingDeadline)
	if row.Adhoc {
		deadline = s.now().Add(adhocEndingDeadline)
	}
	l, found, err := s.leasesOf(row).EndLease(ctx, id, why)
	for err == nil && found && l.State.Live() {
		if s.now().After(deadline) {
			return timeout(rowID, verb)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pause):
		}
		l, found, err = s.leasesOf(row).GetLease(ctx, id)
	}
	if err == nil && !found {
		err = s.confirmGone(ctx, row, id)
	}
	if err != nil {
		return unavailable(rowID, verb, refusalText(err))
	}
	s.observe(ctx, ended(id), false)
	return nil
}

// confirmGone checks that a lease one call answered 404 for is not among the
// live leases qits-system lists: the lease client reads every 404 as "no such
// lease", a wrong path's too (qits-4382). An error says the lease is not known
// to be gone. An ad-hoc lease that is not kept here is gone, with nobody to ask.
func (s *Service) confirmGone(ctx context.Context, row store.Workspace, id string) error {
	if row.Adhoc {
		return nil
	}
	listed, err := s.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		return err
	}
	for _, l := range listed {
		if l.ID == id && l.State.Live() {
			return fmt.Errorf("qits-system answered 404 for the lease %s, which it still lists as %s", id, l.State)
		}
	}
	return nil
}

// Stop stops the row's container (stop-container): its lease is ended and
// the row is STOPPED. The work volume stays.
func (s *Service) Stop(ctx context.Context, id int64, by string) error {
	row, err := s.requireOnNode(ctx, id)
	if err != nil {
		return err
	}
	return s.stop(ctx, row, by)
}

// beforeEnd runs BeforeEnd for a row whose daemon is connected.
func (s *Service) beforeEnd(ctx context.Context, row store.Workspace) {
	if s.BeforeEnd != nil && s.Registry.Connected(row.ID) {
		s.BeforeEnd(ctx, row.ID)
	}
}

func (s *Service) stop(ctx context.Context, row store.Workspace, by string) error {
	s.beforeEnd(ctx, row)
	if row.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() {
		// Before its waiting start is taken off the row: from then on the agents' scheduler may start it.
		s.Agents.StopAsked(ctx, row.ID, by)
	}
	if row.LeaseID == nil && placedOnNodes(row) && s.Containers != nil {
		return s.stopOnNodes(ctx, row, by)
	}
	why := reason("stop-container", by)
	var was string
	if row.LeaseID != nil {
		leaseID := *row.LeaseID
		l, found, err := s.leasesOf(row).EndLease(ctx, leaseID.String(), why)
		if err == nil && !found {
			err = s.confirmGone(ctx, row, leaseID.String())
		}
		if err != nil {
			return unavailable(row.ID, "stop", refusalText(err))
		}
		err = s.tx(ctx, func(q *store.Queries) error {
			w, err := q.LockWorkspace(ctx, row.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if w.Status != apigen.WorkspaceStatusActive.String() || w.LeaseID == nil || *w.LeaseID != leaseID {
				return nil
			}
			was = w.RuntimeStatus
			w.RuntimeStatus, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
			clearRecreate(&w)
			_, err = q.UpdateWorkspace(ctx, updateOf(w))
			return err
		})
		if err != nil {
			return err
		}
		if !found || !l.State.Live() {
			s.observe(ctx, ended(leaseID.String()), true)
		}
	} else {
		var token string
		err := s.tx(ctx, func(q *store.Queries) error {
			w, err := q.LockWorkspace(ctx, row.ID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if w.Status != apigen.WorkspaceStatusActive.String() || w.LeaseID != nil {
				return nil
			}
			was = w.RuntimeStatus
			// No reason stays, or the agents' scheduler would start it again (DownByFailure). Its token goes in the same write: with
			// it a start under way, or the end of a dead one, would write a new reason.
			w.RuntimeStatus, w.RuntimeError, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil
			token = clearToken(&w)
			clearRecreate(&w)
			_, err = q.UpdateWorkspace(ctx, updateOf(w))
			return err
		})
		if err != nil {
			return err
		}
		s.Tokens.Delete(ctx, token)
	}
	s.abandonStart(row.ID, "Stopped.", true)
	s.changedHint(row.Repository().Key(), row.ID)
	s.stoppedBy(ctx, row, was, by, why)
	return nil
}

// stoppedBy tells the agents that by stopped the row, which was was before ("": the row had moved, and nothing
// was written).
func (s *Service) stoppedBy(ctx context.Context, row store.Workspace, was, by, why string) {
	switch was {
	case "":
	case apigen.WorkspaceRuntimeStatusStopped.String():
		s.Agents.StopAsked(ctx, row.ID, by) // it may have stopped since row was read
	default:
		s.containerStopped(ctx, row.ID, row.Repository().Key(), by, why)
	}
}

// Delete deletes the row's container (delete-container): its lease is ended
// and waited for, its work volume purged, and the row STOPPED with no lease
// and no target. The row stays ACTIVE.
func (s *Service) Delete(ctx context.Context, id int64, by string) error {
	row, err := s.requireOnNode(ctx, id)
	if err != nil {
		return err
	}
	return s.deleteOnTarget(ctx, row, reason("delete-container", by), false)
}

// deleteOnTarget is Delete of the row. With restart, a next start on a node waits from the same write on
// (qits-5432), so that a restart of this service between the two does not lose it.
func (s *Service) deleteOnTarget(ctx context.Context, row store.Workspace, why string, restart bool) error {
	const verb = "delete its container"
	placed := row.LeaseID == nil && row.ContainerID != nil
	if restart && !placed {
		// Before anything ends: whether the volume is kept or purged hangs on it.
		var err error
		if restart, err = s.placesOnNodes(ctx); err != nil {
			return unavailable(row.ID, verb, "the placement nodes could not be read: "+err.Error())
		}
	}
	s.beforeEnd(ctx, row)
	if placed {
		// On nodes, deleting the container is giving its placement up (qits-5341).
		return s.giveUp(ctx, row, why, restart)
	}
	if err := s.retirePreviousLease(ctx, row.ID, verb, why); err != nil {
		return err
	}
	keep := restart && !row.Adhoc && onLease(row) // left behind (keptvolumes.go)
	var err error
	if !keep {
		err = s.purgeWorkVolume(ctx, row)
	}
	if err != nil {
		if r, ok := leases.AsRefused(err); ok && r.Status == http.StatusConflict {
			return timeout(row.ID, verb)
		}
		return unavailable(row.ID, verb, refusalText(err))
	}
	var token string
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() {
			return nil
		}
		w.RuntimeStatus, w.RuntimeError, w.LeaseID, w.TargetID, w.QueuedAt = apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil, nil, nil
		if keep {
			if err := q.KeepWorkVolume(ctx, store.KeepWorkVolumeParams{WorkspaceID: w.ID, EndedAt: s.now().UTC()}); err != nil {
				return err
			}
		}
		// Its volume is gone or left behind, so nothing holds it on leases: its next start chooses its home (qits-5341).
		w.Home = nil
		clearRecreate(&w)
		if err := s.endDirectories(ctx, q, w.ID); err != nil {
			return err
		}
		// Here, since a waiting start may store its own token right after, and one under way would write a reason (DownByFailure).
		token = clearToken(&w)
		if restart {
			s.setWaiting(&w, nil, waitingFor(""))
		}
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		return err
	}
	s.abandonStart(row.ID, "The container was deleted.", true)
	s.Tokens.Delete(ctx, token)
	s.changedHint(row.Repository().Key(), row.ID)
	return nil
}

// Recreation is what a Recreate did.
type Recreation struct {
	// ProcessID is the technical process that narrates the start, "" when none began.
	ProcessID string
	// RequestedAt is set when the container is replaced later: when that was asked for first.
	RequestedAt *time.Time
}

// Recreate recreates the row's container (recreate-container): refused with
// 400 while an agent on it could lose work, then deleted and started afresh
// with a new lease on any target. On nodes-control the start waits until the
// old container has ended (qits-5432): the answer does not, and the row is
// STOPPED and says so. While a start waits there is no container to replace, so
// another recreate joins it.
//
// Where the next container goes to a node, that node gets the image first, and the old container runs
// on meanwhile (qits-5834, imagefirst.go). When that takes longer than the answer waits, the row is
// still RUNNING in the answer, and the process tells the rest.
//
// A project agent that asks for its own workspace is always in a turn, so for
// it the request is only recorded (qits-5215), and the agent scheduler
// replaces the container once every agent there rests. That is so also when
// the agent reads as idle: the answer has to arrive before the container ends.
// subject is the subject of the caller's token, and by its name, for people to read.
func (s *Service) Recreate(ctx context.Context, id int64, subject, by string) (Recreation, error) {
	row, err := s.requireOnNode(ctx, id)
	if err != nil {
		return Recreation{}, err
	}
	if waitsToStart(row) {
		return Recreation{ProcessID: s.joinWaiting(row)}, nil
	}
	later, err := s.isProjectAgentOf(ctx, subject, id)
	if err != nil {
		return Recreation{}, err
	}
	if !later { // first, since a daemon that a maintenance has stopped cannot be asked
		if err := s.staysFor(ctx, row); err != nil {
			return Recreation{}, err
		}
	}
	if r := s.refusal(ctx, row.ID, "'"+row.WorkspaceID+"'", "recreate", later); r != nil {
		return Recreation{}, r
	}
	if later {
		at, err := s.requestRecreate(ctx, id, by)
		return Recreation{RequestedAt: at}, err
	}
	node, why, err := s.nextNode(ctx, row)
	if err != nil {
		return Recreation{}, err
	}
	if node != "" {
		return s.recreateAfterPull(ctx, row, node, by)
	}
	if why != "" {
		s.log().Info("a workspace's old container is stopped before anybody pulls the image of the next one", "workspace", row.ID, "node", deref(row.Node), "why", why)
	}
	if err := s.deleteOnTarget(ctx, row, reason("recreate", by), true); err != nil {
		return Recreation{}, err
	}
	return s.startRecreated(ctx, id)
}

// startRecreated starts the row whose container was deleted for a new one, or joins its start.
func (s *Service) startRecreated(ctx context.Context, id int64) (Recreation, error) {
	fresh, err := s.requireActive(ctx, id)
	if err != nil {
		return Recreation{}, err
	}
	if waitsToStart(fresh) {
		return Recreation{ProcessID: s.joinWaiting(fresh)}, nil
	}
	p, err := s.beginStart(ctx, fresh, true)
	return Recreation{ProcessID: p}, err
}

// isProjectAgentOf: the token subject is that of an ACTIVE project agent
// placed in the row. Agents of other kinds are not: the scheduler replaces
// only a project workspace's container and keeps its agents running, so a
// request of theirs would stay open for ever. They are served as a person is.
func (s *Service) isProjectAgentOf(ctx context.Context, subject string, rowID int64) (bool, error) {
	if subject = strings.TrimSpace(subject); subject == "" {
		return false, nil
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && a.Kind == apigen.AgentKindProject.String() && a.WorkspaceID != nil && *a.WorkspaceID == rowID, err
}

// requestRecreate records on the row that its container is to be replaced, and
// answers since when that is asked for: an open request stays as it is.
func (s *Service) requestRecreate(ctx context.Context, rowID int64, by string) (*time.Time, error) {
	var w store.Workspace
	recorded := false
	err := s.tx(ctx, func(q *store.Queries) error {
		var err error
		if w, err = q.LockWorkspace(ctx, rowID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err != nil || w.Status != apigen.WorkspaceStatusActive.String() {
			return notFound("Workspace not found: %d", rowID)
		}
		if w.RecreateRequestedAt != nil {
			return nil
		}
		at := s.now().UTC().Truncate(time.Microsecond) // as the column keeps it
		w.RecreateRequestedAt, w.RecreateRequestedBy = &at, nullable(by)
		recorded = true
		_, err = q.UpdateWorkspace(ctx, updateOf(w))
		return err
	})
	if err != nil {
		return nil, err
	}
	if recorded {
		s.log().Info("an agent asked for a new container of its own workspace; it is replaced once all agents there rest",
			"workspace", rowID, "by", by)
		s.changedHint(w.Repository().Key(), rowID)
	}
	at := w.RecreateRequestedAt.UTC()
	return &at, nil
}

// Discard abandons the row (discard): ABANDONED, its token deleted, and its
// lease ended once that is written. A TARGET row has no working tree here to
// guard, so ignore-changes changes nothing.
func (s *Service) Discard(ctx context.Context, id int64, result string) error {
	row, err := s.requireOnNode(ctx, id)
	if err != nil {
		return err
	}
	return s.discard(ctx, row, result, false)
}

func (s *Service) discard(ctx context.Context, row store.Workspace, result string, byLeader bool) error {
	if _, err := s.requireRepository(ctx, row.Repository().Key()); err != nil {
		return err
	}
	s.beforeEnd(ctx, row)
	var token string
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, row.ID)
		if err != nil {
			return err
		}
		if w.Status != apigen.WorkspaceStatusActive.String() {
			return notFound("Workspace not found: %d", row.ID)
		}
		token = clearToken(&w)
		clearRecreate(&w)
		now := s.now().UTC()
		w.Status, w.ResolvedAt, w.RuntimeStatus, w.QueuedAt = apigen.WorkspaceStatusAbandoned.String(), &now, apigen.WorkspaceRuntimeStatusStopped.String(), nil
		if strings.TrimSpace(result) != "" {
			w.Result = &result
		}
		if byLeader {
			w.RemovedByLeaderAt = &now
		}
		if _, err := q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
			return err
		}
		row = w
		return s.recordEvent(ctx, q, w.ID, apigen.WorkspaceEventTypeAbandoned.String())
	})
	if err != nil {
		return err
	}
	s.Tokens.Delete(ctx, token)
	s.releaseFromTarget(ctx, row)
	if row.Adhoc {
		s.Registry.Drop(row.ID)
	}
	if s.OnResolved != nil {
		s.OnResolved(ctx, row.ID)
	}
	s.changedHint(row.Repository().Key(), row.ID)
	return nil
}

// releaseFromTarget lets a resolved row's lease go without waiting: its end
// is observed, and the ENDED purges the volume; a row with no lease has its
// volume purged at once. It never stands in the way of the resolution.
func (s *Service) releaseFromTarget(ctx context.Context, row store.Workspace) {
	s.abandonStart(row.ID, "The workspace was resolved.", true)
	if row.LeaseID == nil && row.ContainerID != nil {
		// nodes-control's orphan timer removes its volume: there is nothing to purge (qits-5341).
		s.releaseContainer(ctx, row)
		return
	}
	if row.LeaseID != nil {
		l, found, err := s.leasesOf(row).EndLease(ctx, row.LeaseID.String(), releasedReason)
		if err == nil && !found {
			err = s.confirmGone(ctx, row, row.LeaseID.String())
		}
		switch {
		case err != nil:
			s.log().Warn("could not release a resolved workspace's lease; the reconcile will", "workspace", row.ID, "error", err)
		case !found:
			s.observe(ctx, ended(row.LeaseID.String()), true)
		case !l.State.Live():
			s.observe(ctx, l, true)
		}
		return
	}
	if !row.Adhoc {
		s.purgeQuietly(ctx, row)
	}
}

func (s *Service) recordEvent(ctx context.Context, q *store.Queries, rowID int64, typ string) error {
	_, err := q.InsertWorkspaceEvent(ctx, store.InsertWorkspaceEventParams{
		WorkspaceID: rowID, Type: typ, At: s.now().UTC(), CausationID: causation(ctx)})
	return err
}

func causation(ctx context.Context) *uuid.UUID {
	return parseUUID(httpx.From(ctx).CausationID)
}

// --- starts in flight -----------------------------------------------------------------------

func (s *Service) forgetStart(rowID int64, p *Process) {
	if p == nil {
		return
	}
	s.mu.Lock()
	if s.starts[rowID] == p {
		delete(s.starts, rowID)
	}
	s.mu.Unlock()
}

// abandonStart ends the row's narrated start with message.
func (s *Service) abandonStart(rowID int64, message string, forgetProvision bool) {
	if forgetProvision {
		s.forgetProvision(rowID)
	}
	s.mu.Lock()
	p := s.starts[rowID]
	delete(s.starts, rowID)
	waiting := s.waiting[rowID]
	delete(s.waiting, rowID)
	s.mu.Unlock()
	for _, p := range []*Process{p, waiting} {
		if p != nil {
			p.FailProvision(message)
		}
	}
	s.Agents.Unqueued(rowID, message)
}

// containerStopped is Java's WorkspaceContainerStopped: the agents stay
// RUNNING until a turn restarts the slot. No event says it: the log says who stopped it and why (qits-5603).
// repositoryID is the repository's store.Repository.Key.
func (s *Service) containerStopped(ctx context.Context, rowID int64, repositoryID, by, why string) {
	s.Agents.ContainerStopped(ctx, rowID, repositoryID, by, why)
	agents, err := s.LiveAgentIDs(ctx, rowID)
	if err != nil {
		s.log().Warn("could not read the agents of a stopped workspace", "workspace", rowID, "error", err)
	}
	s.Feed.AgentsChanged(agents...)
	s.log().Info("a workspace was stopped", "workspace", rowID, "by", by, "reason", why, "agents", agents)
}

// --- the refusal of a lease call ------------------------------------------------------------

// refusalText says why qits-system did not take a lease call, as Java's
// LeaseRefused says it.
func refusalText(err error) string {
	r, ok := leases.AsRefused(err)
	if !ok {
		return err.Error()
	}
	if r.Unreachable() {
		why := "no answer"
		switch {
		case errors.Is(r.Err, syscall.ECONNREFUSED):
			why = "Connection refused"
		case r.Err != nil:
			why = r.Err.Error()
		}
		return "qits-system could not be asked: " + why
	}
	if r.Message != "" {
		return r.Message
	}
	if r.Code != "" {
		return fmt.Sprintf("qits-system answered %d %s", r.Status, r.Code)
	}
	return fmt.Sprintf("qits-system answered %d", r.Status)
}

// --- the agent worktree guard ---------------------------------------------------------------

// refusal is Java's AgentWorktreeGuard.refusal: what an operation on the
// slot would lose, as a 400 naming the agents; nil when nothing. With later
// the operation waits for the agents to rest, so a busy one refuses nothing,
// and it keeps the files, so work in the base clones is not lost (qits-5215).
// Otherwise all of the workspace goes: the first agent's check is for all of
// it, and names what is left of agents that this service forgot (qits-5499).
func (s *Service) refusal(ctx context.Context, rowID int64, label, operation string, later bool) *Refusal {
	agents, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil || len(agents) == 0 {
		return nil
	}
	var leftover, busy, unchecked []string
	wholeAsked := later
	var asked []string
	var rest CleanupCheck
	for _, a := range agents {
		if !mayHoldWorktree(a, rowID) {
			continue
		}
		answer := s.check(ctx, rowID, a.ID.String(), !wholeAsked)
		if answer.Found {
			asked = append(asked, "(agent "+a.ID.String()+")")
			if !wholeAsked && !answer.Check.Whole && !answer.Check.Busy {
				s.log().Info("the workspace's daemon is from before qits-5499: work in its base clones that never reached the git host is not looked for",
					"workspace", rowID, "operation", operation)
			}
			wholeAsked = true
		}
		if answer.Check.Whole {
			answer.Check, rest = split(answer.Check)
		}
		switch {
		case answer.UnknownAgent:
		case !answer.Found:
			unchecked = append(unchecked, agentName(a)+" ("+answer.Detail+")")
		case answer.Check.Busy && !later:
			busy = append(busy, agentName(a)+" "+s.Agents.Working(a).String())
		case !answer.Check.Clean:
			leftover = append(leftover, agentName(a)+": "+describe(answer.Check))
		}
	}
	// What the agents said themselves is not said twice.
	rest = without(rest, asked)
	if len(rest.Dirty)+len(rest.Unpushed) > 0 {
		leftover = append(leftover, "outside of them: "+describe(rest))
	}
	subject := "Cannot " + operation + " workspace " + label
	switch {
	case len(leftover) > 0:
		return &Refusal{Status: 400, Code: codeAgentLeftoverWork, Message: subject +
			": its agents' worktrees hold work that never reached the git host — " + strings.Join(leftover, "; ") +
			". Release or discard that work, or discard the agent, first."}
	case len(busy) > 0:
		return &Refusal{Status: 400, Code: codeAgentBusy, Message: subject + ": " + strings.Join(busy, "; ") +
			". Wait for it to finish first."}
	case len(unchecked) > 0:
		which := "the agent"
		if len(unchecked) > 1 {
			which = "those agents"
		}
		return &Refusal{Status: 400, Code: codeDaemonUnreachable, Message: subject +
			": its daemon cannot be asked whether the worktrees of " + strings.Join(unchecked, ", ") +
			" hold unpushed work. Wait for the daemon to connect, or discard " + which + ", first."}
	}
	return nil
}

// notIdle is Java's AgentWorktreeGuard.notIdle: why the slot is not idle,
// "" when it is.
func (s *Service) notIdle(ctx context.Context, rowID int64) string {
	agents, err := s.q.ListLiveAgentsByWorkspace(ctx, rowID)
	if err != nil {
		return "its agents cannot be read"
	}
	var reasons []string
	for _, a := range agents {
		if !mayHoldWorktree(a, rowID) {
			continue
		}
		answer := s.check(ctx, rowID, a.ID.String(), false) // only whether it is busy
		switch {
		case answer.UnknownAgent:
		case !answer.Found:
			reasons = append(reasons, agentName(a)+" cannot be checked ("+answer.Detail+")")
		case answer.Check.Busy:
			reasons = append(reasons, agentName(a)+" is busy")
		}
	}
	return strings.Join(reasons, "; ")
}

func (s *Service) check(ctx context.Context, rowID int64, agentID string, whole bool) CleanupAnswer {
	if !s.Registry.Connected(rowID) {
		return CleanupAnswer{Detail: "the daemon is not connected"}
	}
	return s.AgentDaemons.CleanupCheck(ctx, rowID, agentID, whole)
}

// ofAnother is how an entry ends that a check of the whole workspace has of another agent than the one asked about.
var ofAnother = regexp.MustCompile(`\(agent [^() ]+\)$`)

// split parts a check of the whole workspace: what is in the worktrees of the agent asked about, and the rest, which is in
// the base clones, by path, or another agent's.
func split(c CleanupCheck) (own, rest CleanupCheck) {
	own = CleanupCheck{Busy: c.Busy, Whole: c.Whole}
	isRest := func(entry string) bool { return strings.HasPrefix(entry, "/") || ofAnother.MatchString(entry) }
	for _, d := range c.Dirty {
		if isRest(d) {
			rest.Dirty = append(rest.Dirty, d)
		} else {
			own.Dirty = append(own.Dirty, d)
		}
	}
	for _, u := range c.Unpushed {
		if isRest(u.Repository) {
			rest.Unpushed = append(rest.Unpushed, u)
		} else {
			own.Unpushed = append(own.Unpushed, u)
		}
	}
	own.Clean = c.Clean || len(own.Dirty)+len(own.Unpushed) == 0 && len(rest.Dirty)+len(rest.Unpushed) > 0
	return own, rest
}

// without is c without the entries that end in one of the marks.
func without(c CleanupCheck, marks []string) CleanupCheck {
	marked := func(entry string) bool {
		return slices.ContainsFunc(marks, func(mark string) bool { return strings.HasSuffix(entry, mark) })
	}
	c.Dirty = slices.DeleteFunc(c.Dirty, marked)
	c.Unpushed = slices.DeleteFunc(c.Unpushed, func(u Unpushed) bool { return marked(u.Repository) })
	return c
}

func mayHoldWorktree(a store.AgentWorktree, rowID int64) bool {
	if a.StartedWorkspaceID == nil {
		return a.CommandID != nil
	}
	return *a.StartedWorkspaceID == rowID
}

func agentName(a store.AgentWorktree) string {
	item := deref(a.EntityID)
	if strings.TrimSpace(item) == "" {
		item = a.Item()
	}
	if item == "" && a.AgentName != nil {
		return "standing agent " + *a.AgentName
	}
	if item == "" {
		return "agent " + a.ID.String()
	}
	return "agent " + a.ID.String() + " (work item " + item + ")"
}

func describe(c CleanupCheck) string {
	var parts []string
	if len(c.Dirty) > 0 {
		parts = append(parts, "uncommitted changes in "+strings.Join(c.Dirty, ", "))
	}
	for _, u := range c.Unpushed {
		on := " on a detached HEAD"
		if u.Branch != "" {
			on = " on " + u.Branch
		}
		parts = append(parts, fmt.Sprintf("%d unpushed commit(s) in %s%s", u.Commits, u.Repository, on))
	}
	if len(parts) == 0 {
		return "nothing it could name"
	}
	return strings.Join(parts, "; ")
}

// sortedIDs is a stable order for logs.
func sortedIDs(ids []int64) []int64 {
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// trustAnchors is today's bundle, read once for a new lease; "" when there is none.
func (s *Service) trustAnchors() string {
	if s.TrustAnchors == nil {
		return ""
	}
	return s.TrustAnchors()
}
