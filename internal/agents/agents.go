// Package agents is the agent machinery (qits-3344): the agents that work on
// work items in workspace slots. It is the Java service's AgentService,
// AgentSlots, AgentPhases, AgentAttention(s), AgentKills, the agent half of
// the daemon registry and DaemonAgentClient, without their class layout:
//
//   - dispatch.go: dispatch, deliver and the person's controls (stop,
//     restart, interrupt, discard, the entity marks);
//   - scheduler.go, placement.go, drive.go, cleanup.go: the scheduler pass
//     and its steps;
//   - message.go: what an agent has to hear, until its session took it;
//   - frames.go, activity.go: what the daemons report;
//   - adhoc.go: the agents a person leads on their own machine;
//   - workers.go: the agents bound to no project and no item;
//   - attention.go: why an agent needs a person;
//   - events.go: the Agent* events; views.go: the API's AgentDto;
//   - daemon.go, projects.go, tokens.go: the calls to the daemon,
//     qits-projects and qits-idp.
//
// The DIRECT placement and Java's admin agents, which held the host's Docker
// socket, are not ported (owner ruling 2026-12-07). Only an ad-hoc agent can be
// an admin agent, which is a role and no Docker (qits-5065).
package agents

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// DB is the database the agents use. *db.Pool and pgxpool.Pool are one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Lifecycle is what the agents ask of the workspace lifecycle.
// *lifecycle.Service is one.
type Lifecycle interface {
	CreateSlot(ctx context.Context, repositoryID string) (store.Workspace, error)
	CreateStandingSlot(ctx context.Context, repositoryID string) (store.Workspace, error)
	CreateProjectSlot(ctx context.Context, repositoryID string) (store.Workspace, error)
	// CreateWorkerSlot opens the worker's workspace and names it in its row (qits-5421).
	CreateWorkerSlot(ctx context.Context, repositoryID string, worker uuid.UUID) (store.Workspace, error)
	// WorkerRoom is how many more workers can start now, a refusal when none could be filled.
	WorkerRoom(ctx context.Context, repositoryID string) (int, error)
	// ReconcileWorkerMemory adjusts a running worker container's memory limit to its current target (qits-5866).
	ReconcileWorkerMemory(ctx context.Context, workspaceID int64)
	// WorkerMemorySnapshot reads a worker's live container memory state and target breakdown (qits-5869).
	WorkerMemorySnapshot(ctx context.Context, agentID uuid.UUID) (lifecycle.WorkerMemorySnapshot, error)
	// ApplyWorkerMemoryGrant attempts live container memory growth for a worker grant without restarting (qits-5869).
	ApplyWorkerMemoryGrant(ctx context.Context, workspaceID int64) (lifecycle.WorkerMemoryApplyResult, error)
	Start(ctx context.Context, id int64) (string, error)
	// AwaitsLateDaemon: the workspace is FAILED since its daemon did not connect in time, and may still
	// come up. Until it does, or the time for it is over, no agent starts it or leaves it (qits-5438).
	AwaitsLateDaemon(w store.Workspace) bool
	// The ad-hoc workspaces' own verbs (qits-4755, qits-6151): the ones beside refuse them.
	CreateAdhocSlot(ctx context.Context, repositoryID, leader string, admin bool) (store.Workspace, error)
	CreateAdhocSlotOnNodes(ctx context.Context, repositoryID, leader string) (store.Workspace, error)
	ClaimStandbyForAdhoc(ctx context.Context, repositoryID, leader string) (store.Workspace, bool, error)
	StartAdhoc(ctx context.Context, id int64) (store.Workspace, error)
	StopAdhoc(ctx context.Context, id int64, by string) error
	DiscardAdhoc(ctx context.Context, id int64, result string, byLeader bool) error
	Stop(ctx context.Context, id int64, by string) error
	// RenewOnNodes renews a RUNNING project workspace placed on nodes-control in place using
	// keepOnPullFailure: true (qits-5983). Returns handled=false for lease-based workspaces.
	RenewOnNodes(ctx context.Context, id int64, by string) (bool, error)
	Discard(ctx context.Context, id int64, result string) error
	AnnounceRemoved(ctx context.Context, rowID int64, repositoryID, why string)
	Logins() *lifecycle.Logins
}

// Daemon is the workspace daemons as the agents reach them: whether a
// row's daemon is connected, and a call into it. DaemonHost is one over
// daemonhost.
type Daemon interface {
	Live(rowID int64) bool
	Do(ctx context.Context, rowID int64, req daemonhost.Request) (*daemonhost.Answer, error)
}

// DaemonHost is Daemon over the daemon wire.
type DaemonHost struct{ Host *daemonhost.Host }

func (d DaemonHost) Live(rowID int64) bool { return d.Host.Registry.Live(rowID) }

func (d DaemonHost) Do(ctx context.Context, rowID int64, req daemonhost.Request) (*daemonhost.Answer, error) {
	return d.Host.Client.Do(ctx, rowID, req)
}

// Tokens mints and deletes agents' tokens at qits-idp. *lifecycle.TokenClient
// is one.
type Tokens interface {
	CommissionAgent(ctx context.Context, agentID, projectID string, gitRefs []string, admin bool, userID string) (lifecycle.Token, error)
	CommissionStandingAgent(ctx context.Context, agentID, projectSlug, projectID, agentName string, gitRefs []string) (lifecycle.Token, error)
	CommissionProjectAgent(ctx context.Context, agentID, kind, contextID, projectID, entityID string) (lifecycle.Token, error)
	SyncTokenGitRefs(ctx context.Context, tokenID string, gitRefs []string) error
	Delete(ctx context.Context, tokenID string)
	// Revoke deletes a token and answers whether it could: nil when qits-idp
	// deleted it or knows no such token.
	Revoke(ctx context.Context, tokenID string) error
}

// Waits is the declared waits' part of a scheduler pass (qits-3346). Until it
// is wired, nothing happens there.
type Waits interface {
	// Sweep closes the waits that timed out or whose agent went.
	Sweep(ctx context.Context)
	// ResolveUnresolved looks up the subjects of waits not looked up yet.
	ResolveUnresolved(ctx context.Context)
}

// Sessions restores a session a daemon lost from the transcript store
// (qits-3345). Until it is wired, a lost session starts anew.
type Sessions interface {
	// Holds tells whether the store holds the agent's session.
	Holds(ctx context.Context, agentID uuid.UUID, sessionID string) bool
	// Restore uploads the session to row rowID's daemon (its session-files
	// API) and says whether it did, and how.
	Restore(ctx context.Context, rowID int64, agentID uuid.UUID, sessionID string) (bool, string)
}

// Handovers reads an agent's final assistant message from the transcript store
// for ad-hoc harness transitions and handover-only decommissions (qits-5989).
type Handovers interface {
	// LastAnswer returns the last assistant text of the agent's session (or its
	// newest session when sessionID is ""). Empty string when none is stored.
	LastAnswer(ctx context.Context, agentID uuid.UUID, sessionID string) (string, error)
}

// Memory syncs the project's memory files with the volume of row rowID's
// workspace (qits-5408, internal/projectmemory). Until it is wired, an agent
// finds the files its machine has.
type Memory interface {
	Sync(ctx context.Context, rowID int64) error
}

// memoryWait bounds the sync before an agent's start.
const memoryWait = 30 * time.Second

// Branches answers whether a branch holds anything its repository's main
// branch lacks, from the Git mirror. ok = false when it cannot be told.
type Branches interface {
	HoldsNothingBeyond(ctx context.Context, repositoryID, branch, main string) (nothing, ok bool)
}

// EgressQuotas reads Claude usage limits captured or refreshed by qits-egress (qits-6027).
type EgressQuotas interface {
	ClaudeQuota(ctx context.Context, refresh bool) (egress.ClaudeQuotaStatus, error)
}

// The change hint topics (Java WorkspaceChangeHint.Topic).
const (
	TopicAgents        = "AGENTS"
	TopicAgentActivity = "AGENT_ACTIVITY"
	TopicRuntime       = "RUNTIME"
)

// Service is the agent machinery.
type Service struct {
	Settings config.Agents
	// Domain is QITS_DOMAIN: the agents' Git identity is agent-<id>@qits.<domain>.
	// A blank or local one mints no agent token, as there is no edge.
	Domain       string
	DB           DB
	Lifecycle    Lifecycle
	Repositories lifecycle.Repositories
	Projects     Projects
	Daemon       Daemon
	Tokens       Tokens
	// TellDaemon sends a frame to a workspace's daemon; nil: none is sent.
	TellDaemon       func(ctx context.Context, rowID int64, m daemonproto.Message) error
	AgyTermsAccepted func(ctx context.Context) bool // of Antigravity (lifecycle.AgyTermsToggle); nil: they are not
	AgentConfigs     lifecycle.AgentConfigurations
	Bus              lifecycle.Publisher
	Waits            Waits
	Sessions         Sessions
	Handovers        Handovers
	// HandoverSettle is the minimum time after an ad-hoc agent's handover turn ends
	// before finishTransition reads LastAnswer from transcripthost, giving the daemon's
	// TranscriptShipper time to flush the final chunk (qits-6034). Zero skips waiting.
	HandoverSettle         time.Duration
	Memory                 Memory
	Branches               Branches
	EgressQuotas           EgressQuotas
	StandingReconcileEvery time.Duration
	// ImageVersion is the workspace image's tag a new lease gets now: the
	// version of the daemon baked into it (config.Lifecycle.ImageVersion).
	ImageVersion string
	// WorkerMemoryMb is the full container memory size in MiB captured when a worker is created (qits-5866).
	WorkerMemoryMb int
	// ActiveProcess is the technical process narrating row id now, "" when none.
	ActiveProcess func(rowID int64) string
	// OnChange, when set, hears a change hint for the workspace event stream
	// (qits-3347): rowID 0 is none.
	OnChange func(repositoryID string, rowID int64, topic string)
	// Feed, when set, tells the open pages which agents changed (qits-5603).
	Feed *feed.Feed
	Log  *slog.Logger

	q     *store.Queries
	clock atomic.Pointer[func() time.Time]
	base  context.Context
	wg    sync.WaitGroup

	kicks     chan struct{}
	passLock  sync.Mutex
	placeLock sync.Mutex
	startQ    chan slotStart
	pass      passState

	// standingLock is held for a whole standing reconcile pass.
	standingLock sync.Mutex
	// projectLock: one statement of a project's agents is applied at a time (qits-4851).
	projectLock sync.Mutex
	// refsLock: the Git refs of an agent's token are read and written by one at a time, or an older list
	// could reach qits-idp last.
	refsLock sync.Mutex
	// adhocLock is held while an ad-hoc workspace or its agents are changed.
	adhocLock sync.Mutex
	// renewLock: one token is renewed at a time, from its mint to its write (qits-5534).
	renewLock sync.Mutex
	// workerLock: one worker is created at a time (qits-5421).
	workerLock sync.Mutex

	activity *activity
	sink     *sink
	twins    *twins

	mu                     sync.Mutex
	started                map[uuid.UUID]int64
	pendingSince           map[uuid.UUID]time.Time
	factsAt                map[uuid.UUID]time.Time // when a daemon last got an agent's entity facts
	lastRefusal            map[uuid.UUID]string
	daemons                map[int64]daemonSeen     // the connected daemons
	told                   map[uuid.UUID]string     // what a daemon answered last of an agent's message
	workingEnded           map[uuid.UUID]workingEnd // when a daemon stopped answering HELD WORKING for a message
	nameDue                map[uuid.UUID]bool       // the ad-hoc agents whose session name is to be worked out
	workIDs                workids.IDs              // what the qualified ids of the events stand for
	nameTold               map[uuid.UUID]toldName   // the session name a daemon was told last
	limitTold              map[uuid.UUID]toldLimit  // the usage limit a daemon was told last
	labelled               map[uuid.UUID]string     // the UnheardLabel qits-projects was told last
	unheardRaised          map[uuid.UUID]uuid.UUID  // the message whose alarm was raised
	lastSkip               map[uuid.UUID]string
	lastStandingSkip       map[int64]string
	requeued               map[uuid.UUID]backoff
	agentConfigHeldUntil   time.Time // standingInitialPrompt
	slotStarts             map[int64]backoff
	stoppedSlotSince       map[int64]time.Time
	unaskedExits           map[uuid.UUID]unaskedExit
	closedBranchCheckedAt  map[uuid.UUID]time.Time
	keptByItems            map[uuid.UUID]keptByItems // the answers of heldItemsOf that keep an agent
	lastSlotRemovalFailure map[int64]string
	unresolvedPushes       []pendingPush
	provisionFailures      map[string][]time.Time
	provisionAlarmedAt     map[string]time.Time
	// adhocExits is the last command of an ad-hoc agent that ended before its row named it.
	adhocExits map[uuid.UUID]string
	// removalAway is what an asked removal waits for, and since when (adhoc_resolve.go).
	removalAway map[uuid.UUID]time.Time
	// transitionAway is what an ad-hoc transition waits for, and since when (adhoc_transition.go).
	transitionAway map[uuid.UUID]time.Time
	// transitionNudged tracks ad-hoc transitions that already received one leftover-work nudge (qits-6030).
	transitionNudged map[uuid.UUID]bool
	// transitionSettle tracks in-flight handover transcript settling per source agent (qits-6034).
	transitionSettle map[uuid.UUID]*handoverSettle
	// replacing: the replaces of a container that are under way, until the new
	// container's daemon is there (replace.go).
	replacing map[int64]replacement
	// renewed is the image a project workspace's container was replaced for last.
	renewed map[int64]string
	// recreateWaits is why a requested recreate waits, as it was logged last.
	recreateWaits map[int64]string
	// inPlace is how often a FAILED slot was started again in place since its failure was counted.
	inPlace map[int64]int
	// gaveUp is the workspace a QUEUED agent does not get again, until it is placed in another one.
	gaveUp map[uuid.UUID]int64
	// firstStarts are the asks to start a workspace for an agent that never ran, until it runs or is placed
	// again. A workspace that came up and stopped clears slotStarts but not this: the agent may not have
	// started there.
	firstStarts map[uuid.UUID]backoff
	// worktreesIn are the other projects in which a daemon said an agent has a worktree, since its last start.
	worktreesIn map[uuid.UUID][]string
	// checking counts who looks now for the leftovers of an ending worker, outside of the pass (qits-5421).
	checking map[uuid.UUID]int
	// leaving are the removed workers whose harness could not be stopped in a workspace that others go on in, and
	// when that is tried again (qits-5553).
	leaving map[uuid.UUID]time.Time
	// crashes are the harnesses of workers that died unasked, and when the next one starts (qits-5421).
	crashes map[uuid.UUID]backoff
	// cameUp are the workspaces whose daemon connected since they stopped, or were asked to start, last.
	cameUp map[int64]bool
	// changingSession are the agents whose harness is stopped now for a new session (new_session.go) or a new
	// token (renew_noted.go).
	changingSession map[uuid.UUID]bool
	// sessionEndHeld is why a session that shall end was not ended when it was tried last.
	sessionEndHeld map[uuid.UUID]heldSessionEnd
	// renewalHeld is why a noted token renewal was not done when it was tried last, renewalLooks what the
	// calls that asked for one wait on, and renewing the agents whose noted renewal is at qits-idp off-pass
	// (renew_noted.go).
	renewalHeld  map[uuid.UUID]heldRenewal
	renewalLooks map[uuid.UUID]*renewalLook
	renewing     map[uuid.UUID]bool
	// goalLooks is what each agent's active goal was looked at with last (goal_ends.go).
	goalLooks map[uuid.UUID]goalLook
	// endedSessions are the sessions this process ended last.
	endedSessions map[uuid.UUID]string
	// endedCommands are the harnesses this process ended last that had not named their session.
	endedCommands map[uuid.UUID]string
	// agyAlarms is what was logged last as an ERROR of a project's agent that does not run on Antigravity (agy.go).
	agyAlarms map[uuid.UUID]string
	// Egress quota polling throttle state (quota_poll.go, qits-6027).
	egressQuotaPassiveAt    time.Time
	egressQuotaRefreshAt    time.Time
	egressQuotaBackoffUntil time.Time
}

type backoff struct {
	times     int
	notBefore time.Time
}

type unaskedExit struct {
	sessionID string
	at        time.Time
}

type pendingPush struct {
	agentID                uuid.UUID
	rowID                  int64
	repositoryName, branch string
	// project is the slug of the repository's project, "" from a daemon that does not say it.
	project  string
	sha      *string
	pushedAt time.Time
}

// The backoffs, as in Java.
const (
	requeueBackoff    = time.Minute
	requeueBackoffMax = 30 * time.Minute
	// failuresInOne failures in a row in one workspace, whatever their causes, lead to another one: the
	// first and that of the one start in place after it (qits-5440).
	failuresInOne     = 2
	orphanSlotGrace   = 2 * time.Minute
	pushRetryLimit    = time.Hour
	provisionFailedBy = "qits-workspaces"
)

// New is a Service over its parts.
func New(s *Service) *Service {
	if s.Waits == nil {
		s.Waits = noWaits{}
	}
	if s.clock.Load() == nil {
		now := time.Now
		s.clock.Store(&now)
	}
	if s.ActiveProcess == nil {
		s.ActiveProcess = func(int64) string { return "" }
	}
	s.q = store.New(s.DB)
	s.base = context.Background()
	s.kicks = make(chan struct{}, 1)
	s.startQ = make(chan slotStart, 256)
	s.activity = newActivity(s.Settings.ActivityEndedTTL)
	s.sink = newSink()
	s.workIDs.Lookup, s.workIDs.Missing = s.lookUpWork, s.q.AreReadableIDsMissing
	s.workIDs.Unnamed, s.workIDs.Unlinked = s.q.ListItemsNamedByUUIDAlone, s.q.AreUUIDsMissing
	s.twins = &twins{s: s, held: map[string]heldTwin{}, slugs: map[string]string{}}
	s.started = map[uuid.UUID]int64{}
	s.pendingSince = map[uuid.UUID]time.Time{}
	s.factsAt = map[uuid.UUID]time.Time{}
	s.limitTold = map[uuid.UUID]toldLimit{}
	s.lastRefusal = map[uuid.UUID]string{}
	s.daemons = map[int64]daemonSeen{}
	s.told = map[uuid.UUID]string{}
	s.workingEnded = map[uuid.UUID]workingEnd{}
	s.nameDue = map[uuid.UUID]bool{}
	s.nameTold = map[uuid.UUID]toldName{}
	s.labelled = map[uuid.UUID]string{}
	s.unheardRaised = map[uuid.UUID]uuid.UUID{}
	s.lastSkip = map[uuid.UUID]string{}
	s.lastStandingSkip = map[int64]string{}
	s.requeued = map[uuid.UUID]backoff{}
	s.slotStarts = map[int64]backoff{}
	s.stoppedSlotSince = map[int64]time.Time{}
	s.unaskedExits = map[uuid.UUID]unaskedExit{}
	s.closedBranchCheckedAt = map[uuid.UUID]time.Time{}
	s.keptByItems = map[uuid.UUID]keptByItems{}
	s.lastSlotRemovalFailure = map[int64]string{}
	s.provisionFailures = map[string][]time.Time{}
	s.provisionAlarmedAt = map[string]time.Time{}
	s.adhocExits = map[uuid.UUID]string{}
	s.removalAway = map[uuid.UUID]time.Time{}
	s.transitionAway = map[uuid.UUID]time.Time{}
	s.transitionNudged = map[uuid.UUID]bool{}
	s.transitionSettle = map[uuid.UUID]*handoverSettle{}
	s.replacing = map[int64]replacement{}
	s.renewed = map[int64]string{}
	s.recreateWaits = map[int64]string{}
	s.inPlace = map[int64]int{}
	s.gaveUp = map[uuid.UUID]int64{}
	s.firstStarts = map[uuid.UUID]backoff{}
	s.worktreesIn = map[uuid.UUID][]string{}
	s.crashes = map[uuid.UUID]backoff{}
	s.checking = map[uuid.UUID]int{}
	s.leaving = map[uuid.UUID]time.Time{}
	s.cameUp = map[int64]bool{}
	s.changingSession = map[uuid.UUID]bool{}
	s.sessionEndHeld = map[uuid.UUID]heldSessionEnd{}
	s.renewalHeld = map[uuid.UUID]heldRenewal{}
	s.renewalLooks = map[uuid.UUID]*renewalLook{}
	s.renewing = map[uuid.UUID]bool{}
	s.goalLooks = map[uuid.UUID]goalLook{}
	s.endedSessions = map[uuid.UUID]string{}
	s.endedCommands = map[uuid.UUID]string{}
	s.agyAlarms = map[uuid.UUID]string{}
	return s
}

type noWaits struct{}

func (noWaits) Sweep(context.Context)             {}
func (noWaits) ResolveUnresolved(context.Context) {}

func (s *Service) now() time.Time { return (*s.clock.Load())() }

// SetClock replaces the clock, for tests.
func (s *Service) SetClock(now func() time.Time) { s.clock.Store(&now) }

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// background is the context work outliving a request runs under.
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

func (s *Service) changed(repositoryID string, rowID *int64, topic string) {
	if s.OnChange == nil {
		return
	}
	var id int64
	if rowID != nil {
		id = *rowID
	}
	s.OnChange(repositoryID, id, topic)
}

// daemonLive tells whether row rowID's daemon holds a live socket.
func (s *Service) daemonLive(rowID int64) bool {
	return s.Daemon != nil && s.Daemon.Live(rowID)
}

// awaitsLateDaemon is Lifecycle.AwaitsLateDaemon.
func (s *Service) awaitsLateDaemon(w store.Workspace) bool {
	return s.Lifecycle != nil && s.Lifecycle.AwaitsLateDaemon(w)
}

// holdsForDaemon tells whether the workspace's daemon may still connect late or finish cloning
// (qits-5438, qits-5974): neither process starts a new container over it or requeues its agents.
func (s *Service) holdsForDaemon(w store.Workspace) bool {
	return s.awaitsLateDaemon(w) || lifecycle.MayStillClone(w)
}

func (s *Service) isStarted(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.started[id]
	return ok
}

// forget drops what the scheduler holds in memory of an agent that left its
// slot.
func (s *Service) forget(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.started, id)
	delete(s.pendingSince, id)
	delete(s.factsAt, id)
	delete(s.told, id)
	delete(s.workingEnded, id)
	delete(s.nameTold, id)
	delete(s.limitTold, id)
	delete(s.worktreesIn, id)
}

// uniqueViolation tells whether err is a unique-constraint failure (23505).
func uniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return asPg(err, &pg) && pg.Code == "23505"
}

// violates: err is the violation of that constraint or unique index.
func violates(err error, constraint string) bool {
	var pg *pgconn.PgError
	return asPg(err, &pg) && pg.ConstraintName == constraint
}

func ptr[T any](v T) *T { return &v }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// trimmed is the value without surrounding space, nil when nothing is left.
func trimmed(s *string) *string {
	if s == nil {
		return nil
	}
	t := trimSpace(*s)
	if t == "" {
		return nil
	}
	return &t
}

func idOf(id *int64) *string {
	if id == nil {
		return nil
	}
	return ptr(itoa(*id))
}

func sameInt(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameString(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func holdsToken(a store.AgentWorktree) bool {
	return a.CommissionedTokenID != nil && trimSpace(*a.CommissionedTokenID) != ""
}

func halted(a store.AgentWorktree) bool {
	return a.RunState == apigen.AgentRunStateStopped.String() || a.State == apigen.AgentStateRemoved.String()
}

// mayHoldWorktree is Java AgentWorktreeGuard.mayHoldWorktree: whether the
// agent may hold a worktree in the row.
func mayHoldWorktree(a store.AgentWorktree, rowID int64) bool {
	if a.StartedWorkspaceID == nil {
		return a.CommandID != nil
	}
	return *a.StartedWorkspaceID == rowID
}

// neverRan: nothing was ever seen of the agent running, here or in another workspace. started_workspace_id alone
// is no sign of it in the agent's workspace: a start whose answer could not be read writes only that (startUnread).
// A harness that ran there after all was heard of, since every frame of it writes last_activity_at.
func neverRan(a store.AgentWorktree) bool {
	return (a.StartedWorkspaceID == nil || sameInt(a.StartedWorkspaceID, a.WorkspaceID)) && a.CommandID == nil &&
		a.StartedAt == nil && nonBlank(a.SessionID) == nil && a.LastActivityAt == nil
}

// firstStartOpen: an ACTIVE work agent of an open item, placed in a workspace, that never ran (qits-5463).
func firstStartOpen(a store.AgentWorktree) bool {
	return a.State == apigen.AgentStateActive.String() && a.RunState == apigen.AgentRunStateRunning.String() && a.WorkspaceID != nil &&
		!isAdhoc(a) && !alwaysPlaced(a) && !isClosed(a.EntityStatus) && neverRan(a)
}

// awaitsFirstStart: such an agent with nothing to hear. Its workspace is started for it all the same.
func awaitsFirstStart(a store.AgentWorktree) bool { return firstStartOpen(a) && a.PendingText == nil }

func unplaced(a *store.AgentWorktree) {
	a.PlacedAt = nil
	a.StartedAt = nil
}

// resumedAt stamps the clock of the state a stopped agent resumes to
// (resumeState): queued now, or placed now in its slot.
func (s *Service) resumedAt(a *store.AgentWorktree) {
	switch a.RunState {
	case apigen.AgentRunStateQueued.String():
		a.QueuedAt = ptr(s.now())
	case apigen.AgentRunStateRunning.String():
		placedIfNot(a, s.now())
	}
}

func placedIfNot(a *store.AgentWorktree, when time.Time) {
	if a.PlacedAt == nil {
		a.PlacedAt = &when
	}
}

// update writes the whole row, as a Hibernate flush of a loaded row does.
func update(ctx context.Context, q *store.Queries, a store.AgentWorktree) error {
	_, err := q.UpdateAgent(ctx, Params(a))
	return err
}

// Params is the UpdateAgent of the whole row a.
func Params(a store.AgentWorktree) store.UpdateAgentParams {
	return store.UpdateAgentParams{
		ID: a.ID, WorkspaceID: a.WorkspaceID, WorkID: a.WorkID,
		EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: a.WrapperBranch,
		Harness: a.Harness, State: a.State, RunState: a.RunState, SessionID: a.SessionID,
		CommandID: a.CommandID, EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus,
		EntityBlocked: a.EntityBlocked, BlockSource: a.BlockSource, BlockAuthor: a.BlockAuthor,
		PendingText: a.PendingText, PendingCompact: a.PendingCompact, SaidID: a.SaidID, SaidText: a.SaidText,
		SaidAt: a.SaidAt, SaidFirstAt: a.SaidFirstAt, SaidTries: a.SaidTries, SaidHeldReason: a.SaidHeldReason,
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
		RemovedAt: a.RemovedAt, Surface: a.Surface, Description: a.Description,
	}
}

// lockAgent reads the agent locked, found = false when there is none.
func lockAgent(ctx context.Context, q *store.Queries, id uuid.UUID) (store.AgentWorktree, bool, error) {
	a, err := q.LockAgent(ctx, id)
	if isNoRows(err) {
		return a, false, nil
	}
	return a, err == nil, err
}

// getAgent reads the agent, found = false when there is none.
func (s *Service) getAgent(ctx context.Context, id uuid.UUID) (store.AgentWorktree, bool, error) {
	a, err := s.q.GetAgent(ctx, id)
	if isNoRows(err) {
		return a, false, nil
	}
	return a, err == nil, err
}

// require reads the agent, or refuses with Java's 404.
func (s *Service) require(ctx context.Context, id uuid.UUID) (store.AgentWorktree, error) {
	a, found, err := s.getAgent(ctx, id)
	if err != nil {
		return a, err
	}
	if !found {
		return a, notFound("Agent not found: " + id.String())
	}
	return a, nil
}

// activeWorkspace reads the ACTIVE row, nil when it is not ACTIVE or gone.
func (s *Service) activeWorkspace(ctx context.Context, id int64) (*store.Workspace, error) {
	w, err := s.q.FindActiveWorkspace(ctx, id)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// workspace reads a row of any status, nil when there is none.
func (s *Service) workspace(ctx context.Context, id int64) (*store.Workspace, error) {
	w, err := s.q.GetWorkspace(ctx, id)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}
