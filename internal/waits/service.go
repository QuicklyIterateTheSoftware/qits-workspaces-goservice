// Package waits is declared waits (Java AgentWaits, qits-1153; qits-3346):
// an agent, a project's front desk or a project's long-running agent says
// which event it waits on, and is told when one arrives, when its subject can
// no longer get there (BROKEN), or when the wait times out.
//
// A wait is OPEN until it is MATCHED (an event, or a lookup of its subject),
// TIMED_OUT (its expiry; a timer has nothing else), BROKEN or CANCELLED (by
// its holder, or because its agent left ACTIVE). Every wait ends: one that
// asks for no timeout gets the platform's ceiling (DefaultTimeout). Only a
// wait the platform declares may have none (Declaration.Lifetime, qits-3639).
//
// How a close reaches its waiter:
//   - an agent: the turn is appended to the agent's pending_text in the
//     closing transaction, and the scheduler is kicked after the commit
//     (Agents.Kick). The scheduler (qits-3344) says it to the agent.
//   - a desk: DeskWaitClosed, with the turn, under an id fixed on the row in
//     the closing transaction; qits-projects hands the turn to the desk.
//   - a project agent: ProjectAgentWaitClosed, the same way; delivered
//     directly to the standing agent in qits-workspaces (qits-4213).
//
// The desk's and the project agent's announcements are an outbox: a row
// whose announcement the bus never took is published again, under the same
// id, by every sweep.
package waits

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The limits, as in Java.
const (
	// MaxOpen is how many OPEN waits one holder may have (per agent, per desk,
	// per project agent and item).
	MaxOpen = 8
	// DefaultTimeout is the ceiling of a wait that asks for no timeout.
	DefaultTimeout = 8 * time.Hour
	// MaxTimeout is the longest timeout a waiter may ask for.
	MaxTimeout = 24 * time.Hour
	// RecheckEvery is how old an OPEN wait's last lookup may be before it is
	// looked up again.
	RecheckEvery = 5 * time.Minute

	maxLabel           = 200
	maxSubjectError    = 300
	maxBrokenReason    = 400
	maxResolvedPerPass = 20
	resolveBudget      = 10 * time.Second
	defaultWorkBudget  = 2 * time.Second
	lookupLocks        = 64
)

// The relay causes.
const (
	CauseWait      = "Wait"
	CauseMatched   = "WaitMatched"
	CauseTimedOut  = "WaitTimedOut"
	CauseBroken    = "WaitBroken"
	CauseCancelled = "WaitCancelled"
)

// ListenerID is the durable listener's consumer id: storage, never change it.
const ListenerID = "qits-workspaces-goservice.AgentWaits"

// DB is what the waits need of the database. *db.Pool is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Bus publishes events. *eventstream.Bus is one.
type Bus interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Hints is the event streams' hub (qits-3347): a wait opening or closing
// changes what the agent listing says.
type Hints interface {
	AgentsChanged(repositoryID string, rowID int64)
}

// Settings are the waits' settings (qits.workspaces.waits.*).
type Settings struct {
	// Lookback is how far before its declaration a wait looks for a matching
	// event; zero: not at all (default 15m).
	Lookback time.Duration
	// SubjectRetryEvery is how long after a failed lookup a wait is not asked
	// again; zero: every pass (default 1m).
	SubjectRetryEvery time.Duration
	// FieldWitnessWindow is how far back a refused condition looks for a
	// payload that carries it; zero turns the witness off (default 7 days).
	FieldWitnessWindow time.Duration
	// SweepInterval is the scheduler pass's (default 5s).
	SweepInterval time.Duration
}

// DefaultSettings are the Java defaults.
var DefaultSettings = Settings{Lookback: 15 * time.Minute, SubjectRetryEvery: time.Minute,
	FieldWitnessWindow: 7 * 24 * time.Hour, SweepInterval: 5 * time.Second}

// Service is the waits.
type Service struct {
	DB           DB
	Bus          Bus
	Hints        Hints
	Repositories lifecycle.Repositories
	Agents       Agents
	Reporter     Reporter
	WorkItems    WorkItems
	Lifecycles   Lifecycles
	Twins        Twins
	Resolver     Resolver
	Recent       RecentEvents
	// ProjectID is the UUID of the project with a slug, as qits-projects says it. It is asked for the
	// platform's own project, and for an agent's whose row has the slug alone; nil cannot tell.
	ProjectID func(ctx context.Context, slug string) (id string, found bool, err error)
	Settings  Settings
	Log       *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	q *store.Queries
	// workIDs are what the qualified ids of the events stand for.
	workIDs workids.IDs

	namesMu     sync.Mutex
	names       map[string]bool
	namesLoaded bool

	mu         sync.Mutex
	retryAfter map[uuid.UUID]time.Time
	announcing map[uuid.UUID]bool
	projects   map[string]string
	repoNames  map[string]heldName

	locks [lookupLocks]sync.Mutex
}

type heldName struct {
	name  string
	until time.Time
}

// New is a Service over its parts.
func New(s *Service) *Service {
	s.q = store.New(s.DB)
	s.workIDs.Lookup, s.workIDs.Unlinked = s.lookUpWork, s.q.AreWaitItemUUIDsMissing
	s.workIDs.Missing = func(context.Context) (bool, error) { return false, nil } // a wait on an item has its qualified id
	s.names = map[string]bool{}
	s.retryAfter = map[uuid.UUID]time.Time{}
	s.announcing = map[uuid.UUID]bool{}
	s.projects = map[string]string{}
	s.repoNames = map[string]heldName{}
	return s
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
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

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// --- errors the APIs answer ----------------------------------------------------------------

// Error is a refusal with its status, as the Java service's DomainException.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Answer implements calls.Refused.
func (e *Error) Answer() (int, apigen.APIError) {
	return e.Status, apigen.APIError{Message: e.Message, Code: e.Code}
}

func badRequest(msg string) error      { return &Error{400, "", msg} }
func forbidden(msg string) error       { return &Error{403, "", msg} }
func notFound(msg string) error        { return &Error{404, "", msg} }
func conflict(code, msg string) error  { return &Error{409, code, msg} }
func waitNotFound(id uuid.UUID) error  { return notFound("Wait not found: " + id.String()) }
func agentNotFound(id uuid.UUID) error { return notFound("Agent not found: " + id.String()) }

// Declaration is what a declare names: its label (nil: the default), its
// selection (nil: a timer) and its timeout (nil: the ceiling).
type Declaration struct {
	Label     *string
	Selection *selection.Selection
	Timeout   *jduration
	// Lifetime (qits-3639) is a wait the platform declares on something
	// that is certain to end, such as a review thread, which resolves or
	// ends with its request: it has no expiry at all, so it never times out.
	// It still closes on its match and when its holder goes (the sweep's
	// inactive agents, a dropped item's project agent). No API declares
	// one: a waiter's own wait always ends. It takes no timeout.
	Lifetime bool
	// Preset is the preset that composed it (qits-3651): PresetBranch or
	// PresetReleaseRequest; "" for a wait declared by its selection.
	Preset string
	// Work is the item an agent named with its wait (qits-5106), nil for none:
	// Create then takes the one the wait is on. A project agent's item is an
	// argument of its own, for each of its waits has one.
	Work *HeldFor
	// join is the add the wait answers for (qits-5060); only the listener
	// names one.
	join *branchJoin
}

// HeldFor is the work item a wait is held for, by both its ids. ID is nil when
// qits-projects does not say the UUID.
type HeldFor struct {
	ID          *uuid.UUID
	QualifiedID string
}

// validated is the label a wait is stored under, once its selection and
// timeout are valid.
func validated(d Declaration, declaredAt time.Time) (string, error) {
	if d.Selection == nil && d.Timeout == nil {
		return "", badRequest(`A wait needs a selection: {"event": …, "when": […]}; or, for a timer, a timeout.`)
	}
	if d.Lifetime && (d.Selection == nil || d.Timeout != nil) {
		return "", badRequest("A lifetime wait names a selection and no timeout.")
	}
	if d.Timeout != nil && !d.Timeout.positive() {
		return "", badRequest("A timeout must be positive, got " + d.Timeout.String() + ".")
	}
	if d.Timeout != nil && d.Timeout.cmp(fromDuration(MaxTimeout)) > 0 {
		return "", badRequest("A timeout may be at most " + fromDuration(MaxTimeout).String() +
			" (24 hours, the platform's cap), got " + d.Timeout.String() + ". A wait on a person declares again when it lapses.")
	}
	var named string
	switch {
	case d.Label != nil && !javaBlank(*d.Label):
		named = javaTrim(*d.Label)
	case d.Selection == nil:
		named = timerLabel(expiryOf(declaredAt, d.Timeout))
	default:
		named = selection.Describe(*d.Selection)
	}
	return bounded(named, maxLabel), nil
}

// timerLabel is a timer's default label: when it is up, to the second.
func timerLabel(expiresAt time.Time) string {
	return "timer until " + javaInstant(expiresAt.Truncate(time.Second))
}

func expiryOf(declaredAt time.Time, timeout *jduration) time.Time {
	if timeout == nil {
		return declaredAt.Add(DefaultTimeout)
	}
	return declaredAt.Add(timeout.duration())
}

func subjectOfDeclaration(sel *selection.Selection) Subject {
	if sel == nil {
		return subjectTimer
	}
	return ParseSubject(sel)
}

func eventOf(sel *selection.Selection) *string {
	if sel == nil {
		return nil
	}
	return ptr(sel.Event)
}

func selectionJSON(sel *selection.Selection) *string {
	if sel == nil {
		return nil
	}
	return ptr(sel.JSON())
}

func targetStatesJSON(states []string) *string {
	if len(states) == 0 {
		return ptr("[]")
	}
	parts := make([]string, len(states))
	for i, s := range states {
		parts[i] = quoted(s)
	}
	return ptr("[" + strings.Join(parts, ",") + "]")
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// insertParams is the row of a new wait; the holder fields are the caller's.
func insertParams(id uuid.UUID, label string, d Declaration, subject Subject, declaredAt time.Time) store.InsertWaitParams {
	var expires *time.Time
	if !d.Lifetime {
		expires = ptr(expiryOf(declaredAt, d.Timeout))
	}
	return store.InsertWaitParams{ID: id, Label: label, Selection: selectionJSON(d.Selection), EventName: eventOf(d.Selection),
		CreatedAt: declaredAt, ExpiresAt: expires, ExpiryIsCeiling: d.Timeout == nil && !d.Lifetime, SubjectKind: ptr(subject.Kind),
		SubjectRef: optional(subject.Ref), TargetStates: targetStatesJSON(subject.TargetStates), Preset: optional(d.Preset)}
}

// --- an agent's APIs -----------------------------------------------------------------------

// RequireOwnAgent refuses a caller whose principal is not the subject of the
// agent's own credential (W4): an agent acts on its own waits only.
func (s *Service) RequireOwnAgent(ctx context.Context, agentID uuid.UUID, subject string) error {
	a, err := s.requireAgent(ctx, agentID)
	if err != nil {
		return err
	}
	if subject == "" || a.CommissionedTokenSubject == nil || subject != *a.CommissionedTokenSubject {
		return forbidden("An agent may declare, list and cancel only its own waits; this credential is not agent " +
			agentID.String() + "'s.")
	}
	return nil
}

func (s *Service) requireAgent(ctx context.Context, id uuid.UUID) (store.AgentWorktree, error) {
	a, err := s.q.GetAgent(ctx, id)
	if isNoRows(err) {
		return a, agentNotFound(id)
	}
	return a, err
}

// Create declares a wait for an agent. It may answer MATCHED or BROKEN at
// once, when its look-back or its subject's lookup closed it.
func (s *Service) Create(ctx context.Context, agentID uuid.UUID, d Declaration) (store.AgentWait, error) {
	declaredAt := micros(s.now())
	label, err := validated(d, declaredAt)
	if err != nil {
		return store.AgentWait{}, err
	}
	id := uuid.Must(uuid.NewV7())
	subject := subjectOfDeclaration(d.Selection)
	if d.Work == nil {
		d.Work = s.workOfSubject(ctx, agentID, subject)
	}
	var agent store.AgentWorktree
	err = s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockAgent(ctx, agentID)
		if isNoRows(err) {
			return agentNotFound(agentID)
		}
		if err != nil {
			return err
		}
		if row.State != apigen.AgentStateActive.String() {
			return conflict("AGENT_NOT_ACTIVE", "Agent "+agentID.String()+" is "+row.State+"; only an ACTIVE agent waits.")
		}
		n, err := q.CountOpenWaitsOfAgent(ctx, agentID)
		if err != nil {
			return err
		}
		if n >= MaxOpen {
			return conflict("TOO_MANY_WAITS", "Agent "+agentID.String()+" already has "+strconv.Itoa(MaxOpen)+
				" open waits; cancel one first.")
		}
		p := insertParams(id, label, d, subject, declaredAt)
		p.AgentID = &agentID
		if d.Work != nil {
			// It tells what the wait is for. It says nothing to qits-projects: the queries that cap,
			// relay and end the waits of an item take a project agent's only.
			p.WorkID, p.WorkQualifiedID = d.Work.ID, &d.Work.QualifiedID
		}
		// The agent waits, even when an admin declares for it (qits-1759).
		p.WaiterSubject = row.CommissionedTokenSubject
		if _, err := q.InsertWait(ctx, p); err != nil {
			return err
		}
		if err := account(ctx, q, id, d.join); err != nil {
			return err
		}
		// It said what it waits on: a later quiet period earns a fresh nudge.
		row.NudgeCount = 0
		if _, err := q.UpdateAgent(ctx, agentUpdate(row)); err != nil {
			return err
		}
		agent = row
		return nil
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	s.addName(eventOf(d.Selection))
	s.log().Info("an agent waits", "agent", agentID, "label", label, "wait", id)
	ids := agentIDs{agentID: agent.ID.String(), workID: deref(agent.WorkID), repositoryID: deref(agent.RepositoryID),
		projectID: s.projectOf(ctx, agent.Repository().Key()), rowTwins: twinsOf(agent)}
	if agent.WorkspaceID != nil {
		ids.workspaceID = ptr(itoa(*agent.WorkspaceID))
	}
	s.publish(ctx, eventstream.Event{Name: NameAgentWaitOpened, OccurredAt: declaredAt, Payload: agentWaitOpened{
		rowTwins: ids.rowTwins, AgentID: ids.agentID, WorkID: ids.workID, WorkspaceID: ids.workspaceID, RepositoryID: ids.repositoryID,
		ProjectID: ids.projectID, WaitID: id.String(), Label: label, EventName: eventOf(d.Selection),
		SubjectKind: subject.Kind, SubjectRef: subject.Ref, TargetStates: subject.TargetStates}})
	if looksUp(subject.Kind) {
		s.resolveSubject(ctx, id, micros(s.now()))
	}
	s.hint([]placed{placedOfRow(agent)})
	if s.isOpen(ctx, id) {
		s.relayWaits(ctx, &agent, CauseWait)
		s.catchUp(ctx, id, d.Selection, declaredAt, d.join)
	}
	if s.Agents != nil {
		s.Agents.Reevaluate(ctx, []uuid.UUID{agentID})
	}
	return s.Get(ctx, agentID, id)
}

// List is an agent's waits, newest first; a nil item is every item and none,
// a nil state every state.
func (s *Service) List(ctx context.Context, agentID uuid.UUID, work *workids.Ref, state *string) ([]store.AgentWait, error) {
	if _, err := s.requireAgent(ctx, agentID); err != nil {
		return nil, err
	}
	in := store.ListWaitsOfAgentParams{AgentID: agentID, ByWork: work != nil, State: state}
	if work != nil {
		in.QualifiedID, in.WorkID = work.QualifiedID, uuidPtr(work.WorkID)
	}
	return s.q.ListWaitsOfAgent(ctx, in)
}

// workOfAgent is the work item an agent names with its wait: one of its own
// project, of any archetype. Unlike a project agent's, the wait changes
// nothing about the item, so it need not be an EPIC or a TICKET.
func (s *Service) workOfAgent(ctx context.Context, agentID uuid.UUID, work string) (*HeldFor, error) {
	item, err := s.findWorkOfAgent(ctx, agentID, work)
	var unread *unreadWork
	if errors.As(err, &unread) {
		ref := bounded(javaTrim(work), maxEcho)
		s.log().Warn("the work item of an agent's wait could not be read", "agent", agentID, "work", ref, "error", err)
		return nil, &Error{503, "", "Work item " + ref + " cannot be read now, so nothing was done. Try again, or leave out `work`."}
	}
	return item, err
}

// workOfSubject is the item of an agent's wait that names none: the one it is
// on, or the one its branch is worked for (qits-5109). Nobody asked for it, so
// one that is not there, is of another project or cannot be read soon is nil.
func (s *Service) workOfSubject(ctx context.Context, agentID uuid.UUID, subject Subject) *HeldFor {
	var ref string
	switch subject.Kind {
	case apigen.WaitSubjectKindWorkItem.String():
		ref = subject.Ref
	case apigen.WaitSubjectKindBranch.String():
		ref = itemNamedBy(subject.Ref)
	}
	if javaBlank(ref) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, defaultWorkBudget)
	defer cancel()
	item, err := s.findWorkOfAgent(ctx, agentID, ref)
	if err != nil {
		s.log().Info("an agent's wait is declared without the item it is on", "agent", agentID, "work", bounded(ref, maxEcho), "reason", err)
		return nil
	}
	return item
}

// unreadWork: whether the item is there and of the project is not known now.
type unreadWork struct{ error }

func (s *Service) findWorkOfAgent(ctx context.Context, agentID uuid.UUID, work string) (*HeldFor, error) {
	agent, err := s.requireAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	ref := bounded(javaTrim(work), maxEcho)
	if s.WorkItems == nil {
		return nil, &unreadWork{errors.New("no work item lookup is configured")}
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, javaTrim(work))
	if err != nil {
		return nil, &unreadWork{err}
	}
	if !found {
		return nil, notFound("Work item not found: " + ref)
	}
	id, err := item.uuid()
	if err == nil && desk.StandingWithoutProject(ctx) {
		// The caller is this agent (authorizedAgent), and may wait for an item of any project.
		return &HeldFor{ID: id, QualifiedID: item.QualifiedID}, nil
	}
	projectID, slug := deref(agent.ProjectID), deref(agent.ProjectSlug)
	if slug == "" && projectID == "" {
		slug = s.projectOf(ctx, agent.Repository().Key())
	}
	switch {
	case slug != "" && item.ProjectSlug != "":
		if !strings.EqualFold(slug, item.ProjectSlug) {
			return nil, badRequest("Work item " + ref + " is not of this agent's project " + slug + ".")
		}
	case projectID == "":
		return nil, &unreadWork{errors.New("the project of the agent's repository is not known")}
	case !strings.EqualFold(projectID, item.ProjectID):
		return nil, badRequest("Work item " + ref + " is not of the project of agent " + agentID.String() + ".")
	}
	if err != nil {
		return nil, err
	}
	return &HeldFor{ID: id, QualifiedID: item.QualifiedID}, nil
}

// Get is one wait of the agent.
func (s *Service) Get(ctx context.Context, agentID, waitID uuid.UUID) (store.AgentWait, error) {
	w, err := s.q.GetWait(ctx, waitID)
	if isNoRows(err) || (err == nil && (w.AgentID == nil || *w.AgentID != agentID)) {
		return w, waitNotFound(waitID)
	}
	return w, err
}

// Cancel cancels an agent's wait: an OPEN one becomes CANCELLED, with no turn;
// a closed one is answered as it is.
func (s *Service) Cancel(ctx context.Context, agentID, waitID uuid.UUID) (store.AgentWait, error) {
	closed := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWait(ctx, waitID)
		if isNoRows(err) || (err == nil && (w.AgentID == nil || *w.AgentID != agentID)) {
			return waitNotFound(waitID)
		}
		if err != nil || w.State != apigen.AgentWaitStateOpen.String() {
			return err
		}
		s.close(&w, apigen.AgentWaitStateCancelled.String(), nil)
		closed = true
		return writeWait(ctx, q, w)
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	if closed {
		s.refreshNames(ctx)
		s.log().Info("an agent cancelled its wait", "agent", agentID, "wait", waitID)
		s.announceAll(ctx, []pending{s.closedEvent(agentID, waitID, apigen.AgentWaitStateCancelled.String(), nil, nil, nil)})
		a, err := s.q.GetAgent(ctx, agentID)
		if err == nil {
			s.hint([]placed{placedOfRow(a)})
			s.relayWaits(ctx, &a, CauseCancelled)
		}
	}
	return s.Get(ctx, agentID, waitID)
}

// project is what the waits of a desk or a project agent are found by: the project's slug, and its
// UUID for a wait without one, or when this service holds no slug of the project ("").
type project struct {
	slug string
	id   uuid.UUID
}

// projectOfHolder is the project a holder's token names by its UUID. Nobody is asked for the slug.
func (s *Service) projectOfHolder(ctx context.Context, id uuid.UUID) (project, error) {
	slug, err := s.q.FindProjectSlug(ctx, id.String())
	if err != nil && !isNoRows(err) {
		return project{}, err
	}
	return project{slug: slug, id: id}, nil
}

// projectIDOf is the UUID of the project with the slug, for a holder whose token names none: from this
// service's own rows, else from qits-projects. While neither tells it, whose waits are asked for is not
// known, and the answer is a 503, never a list without them.
func (s *Service) projectIDOf(ctx context.Context, slug string) (uuid.UUID, error) {
	raw, err := s.q.FindProjectIDBySlug(ctx, slug)
	if err != nil && !isNoRows(err) {
		return uuid.Nil, err
	}
	if id := uuidPtr(raw); err == nil && id != nil {
		return *id, nil
	}
	if err = errors.New("nobody can be asked"); s.ProjectID != nil {
		if raw, _, err = s.ProjectID(ctx, slug); err == nil {
			if id := uuidPtr(raw); id != nil {
				return *id, nil
			}
			err = errors.New("qits-projects names no such project")
		}
	}
	if ctx.Err() != nil {
		return uuid.Nil, ctx.Err()
	}
	s.log().Warn("the project of a holder of waits could not be looked up", "project", slug, "error", err)
	return uuid.Nil, &Error{503, "", "The project " + slug + ", whose waits these are, cannot be looked up now. Try again shortly."}
}

// has tells whether the project a wait names is p, as the queries do.
func (p project) has(slug *string, id *uuid.UUID) bool {
	if p.slug != "" && slug != nil {
		return p.slug == *slug
	}
	return id != nil && *id == p.id
}

func (p project) hasDesk(w store.AgentWait) bool {
	return w.IsDesk() && p.has(w.ProjectSlug, w.DeskProjectID)
}

// --- the desk's APIs (qits-1618) -----------------------------------------------------------

// CreateForDesk declares a wait for a project's front desk. The project is not
// looked up; the caller's authorization binds the id.
func (s *Service) CreateForDesk(ctx context.Context, projectID uuid.UUID, d Declaration, waiter string) (store.AgentWait, error) {
	declaredAt := micros(s.now())
	label, err := validated(d, declaredAt)
	if err != nil {
		return store.AgentWait{}, err
	}
	id := uuid.Must(uuid.NewV7())
	subject := subjectOfDeclaration(d.Selection)
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return store.AgentWait{}, err
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		// Always in this order: the version before takes the first alone.
		if err := q.LockDesk(ctx, projectID); err != nil {
			return err
		}
		if project.slug != "" {
			if err := q.LockDeskBySlug(ctx, project.slug); err != nil {
				return err
			}
		}
		n, err := q.CountOpenWaitsOfDesk(ctx, store.CountOpenWaitsOfDeskParams{ProjectSlug: project.slug, ProjectID: projectID})
		if err != nil {
			return err
		}
		if n >= MaxOpen {
			return conflict("TOO_MANY_WAITS", "The desk of project "+projectID.String()+" already has "+
				strconv.Itoa(MaxOpen)+" open waits; cancel one first.")
		}
		p := insertParams(id, label, d, subject, declaredAt)
		p.DeskProjectID, p.ProjectSlug = &projectID, optional(project.slug)
		p.WaiterSubject = optional(waiter)
		_, err = q.InsertWait(ctx, p)
		return err
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	s.addName(eventOf(d.Selection))
	s.log().Info("a desk waits", "project", projectID, "label", label, "wait", id)
	if looksUp(subject.Kind) {
		s.resolveSubject(ctx, id, micros(s.now()))
	}
	if s.isOpen(ctx, id) {
		s.catchUp(ctx, id, d.Selection, declaredAt, nil)
	}
	return s.GetForDesk(ctx, projectID, id)
}

// ListForDesk is a desk's waits, newest first; a nil state is every state.
func (s *Service) ListForDesk(ctx context.Context, projectID uuid.UUID, state *string) ([]store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return s.q.ListWaitsOfDesk(ctx, store.ListWaitsOfDeskParams{ProjectSlug: project.slug, ProjectID: projectID, State: state})
}

// GetForDesk is one wait of the desk; another holder's is not found.
func (s *Service) GetForDesk(ctx context.Context, projectID, waitID uuid.UUID) (store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return store.AgentWait{}, err
	}
	w, err := s.q.GetWait(ctx, waitID)
	if isNoRows(err) || (err == nil && !project.hasDesk(w)) {
		return w, waitNotFound(waitID)
	}
	return w, err
}

// CancelForDesk cancels a desk's wait; it announces nothing.
func (s *Service) CancelForDesk(ctx context.Context, projectID, waitID uuid.UUID) (store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return store.AgentWait{}, err
	}
	closed := false
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWait(ctx, waitID)
		if isNoRows(err) || (err == nil && !project.hasDesk(w)) {
			return waitNotFound(waitID)
		}
		if err != nil || w.State != apigen.AgentWaitStateOpen.String() {
			return err
		}
		s.close(&w, apigen.AgentWaitStateCancelled.String(), nil)
		closed = true
		return writeWait(ctx, q, w)
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	if closed {
		s.refreshNames(ctx)
		s.log().Info("a desk cancelled its wait", "project", projectID, "wait", waitID)
	}
	return s.GetForDesk(ctx, projectID, waitID)
}

// --- a project agent's APIs (qits-2596) ----------------------------------------------------

// requireProjectAgentWork is the work item the project agent h may hold a wait
// for: an EPIC or a TICKET, of its project or, for h.anyItem, of any.
func (s *Service) requireProjectAgentWork(ctx context.Context, h holder, work string) (WorkItem, error) {
	if javaBlank(work) {
		return WorkItem{}, badRequest("a project agent's wait names its work item: work")
	}
	if s.WorkItems == nil {
		return WorkItem{}, errors.New("no work item lookup is configured; " + work + " cannot be read")
	}
	ref := javaTrim(work)
	item, found, err := s.WorkItems.FindWorkItem(ctx, ref)
	if err != nil {
		return WorkItem{}, err
	}
	if !found {
		return WorkItem{}, notFound("Work item not found: " + ref)
	}
	if !h.anyItem && !strings.EqualFold(h.project.String(), item.ProjectID) {
		return WorkItem{}, badRequest("Work item " + ref + " is not of this agent's project " + h.project.String() + ".")
	}
	if item.Archetype != "EPIC" && item.Archetype != "TICKET" {
		return WorkItem{}, badRequest("Work item " + ref + " is a " + item.Archetype +
			"; a project agent's wait is held for an EPIC or a TICKET.")
	}
	if item.QualifiedID == "" {
		return WorkItem{}, errors.New("qits-projects named no id for work item " + ref)
	}
	return item, nil
}

// uuid is the item's UUID, nil when qits-projects did not say it. A wait names
// its item by the qualified id, so one without that is an error.
func (w WorkItem) uuid() (*uuid.UUID, error) {
	id := uuidPtr(w.ID)
	if w.QualifiedID == "" || w.ID != "" && id == nil {
		return nil, errors.New("qits-projects named a work item by '" + w.ID + "' and '" + w.QualifiedID + "'")
	}
	return id, nil
}

// CreateForProjectAgent declares a wait for a project's long-running agent,
// held for one work item. The project is the agent's, whatever the item's is.
// projectSlug may be "": then the one this service holds counts, or the
// background pass finds it. workID is nil when the item's UUID is not known.
func (s *Service) CreateForProjectAgent(ctx context.Context, subject string, projectID uuid.UUID, workID *uuid.UUID,
	workQualifiedID, projectSlug string, d Declaration) (store.AgentWait, error) {
	declaredAt := micros(s.now())
	label, err := validated(d, declaredAt)
	if err != nil {
		return store.AgentWait{}, err
	}
	id := uuid.Must(uuid.NewV7())
	parsed := subjectOfDeclaration(d.Selection)
	if projectSlug == "" {
		held, err := s.projectOfHolder(ctx, projectID)
		if err != nil {
			return store.AgentWait{}, err
		}
		projectSlug = held.slug
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		// Always in this order. The second is every version's since qits-4935; those before take the first alone.
		if workID != nil {
			if err := q.LockProjectAgent(ctx, store.LockProjectAgentParams{Subject: subject, WorkID: *workID}); err != nil {
				return err
			}
		}
		if err := q.LockProjectAgentByItem(ctx, store.LockProjectAgentByItemParams{Subject: subject, QualifiedID: workQualifiedID}); err != nil {
			return err
		}
		n, err := q.CountOpenWaitsOfProjectAgent(ctx, store.CountOpenWaitsOfProjectAgentParams{Subject: subject, QualifiedID: workQualifiedID})
		if err != nil {
			return err
		}
		if n >= MaxOpen {
			return conflict("TOO_MANY_WAITS", subject+" already has "+strconv.Itoa(MaxOpen)+" open waits on "+
				workQualifiedID+"; cancel one first.")
		}
		p := insertParams(id, label, d, parsed, declaredAt)
		p.ProjectAgentSubject, p.ProjectAgentProjectID = &subject, &projectID
		p.WorkID, p.WorkQualifiedID, p.ProjectSlug = workID, &workQualifiedID, optional(projectSlug)
		p.WaiterSubject = &subject
		if _, err = q.InsertWait(ctx, p); err != nil {
			return err
		}
		return account(ctx, q, id, d.join)
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	s.addName(eventOf(d.Selection))
	s.log().Info("a project agent waits", "agent", subject, "work", workQualifiedID, "label", label, "wait", id)
	if looksUp(parsed.Kind) {
		s.resolveSubject(ctx, id, micros(s.now()))
	}
	if s.isOpen(ctx, id) {
		s.relayItem(ctx, workQualifiedID, cmp.Or(idOrNone(workID), workQualifiedID), CauseWait)
		s.catchUp(ctx, id, d.Selection, declaredAt, d.join)
	}
	return s.GetForProjectAgent(ctx, subject, projectID, id)
}

// ListForProjectAgent is a project agent's waits in its project, newest
// first; a nil item is every item, a nil state every state.
func (s *Service) ListForProjectAgent(ctx context.Context, subject string, projectID uuid.UUID, work *workids.Ref,
	state *string) ([]store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return nil, err
	}
	in := store.ListWaitsOfProjectAgentParams{Subject: subject, ProjectSlug: project.slug, ProjectID: projectID,
		ByWork: work != nil, State: state}
	if work != nil {
		in.QualifiedID, in.WorkID = work.QualifiedID, uuidPtr(work.WorkID)
	}
	return s.q.ListWaitsOfProjectAgent(ctx, in)
}

func uuidPtr(raw string) *uuid.UUID {
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}
	return &id
}

func heldBy(w store.AgentWait, subject string, project project) bool {
	return w.ProjectAgentSubject != nil && *w.ProjectAgentSubject == subject && project.has(w.ProjectSlug, w.ProjectAgentProjectID)
}

// GetForProjectAgent is one wait of the project agent; another holder's is
// not found.
func (s *Service) GetForProjectAgent(ctx context.Context, subject string, projectID, waitID uuid.UUID) (store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return store.AgentWait{}, err
	}
	w, err := s.q.GetWait(ctx, waitID)
	if isNoRows(err) || (err == nil && !heldBy(w, subject, project)) {
		return w, waitNotFound(waitID)
	}
	return w, err
}

// CancelForProjectAgent cancels a project agent's wait: its
// ProjectAgentWaitClosed is announced and its item relayed.
func (s *Service) CancelForProjectAgent(ctx context.Context, subject string, projectID, waitID uuid.UUID) (store.AgentWait, error) {
	project, err := s.projectOfHolder(ctx, projectID)
	if err != nil {
		return store.AgentWait{}, err
	}
	var closed *store.AgentWait
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWait(ctx, waitID)
		if isNoRows(err) || (err == nil && !heldBy(w, subject, project)) {
			return waitNotFound(waitID)
		}
		if err != nil || w.State != apigen.AgentWaitStateOpen.String() {
			return err
		}
		s.closeRecorded(&w, apigen.AgentWaitStateCancelled.String(), nil, nil)
		closed = &w
		return writeWait(ctx, q, w)
	})
	if err != nil {
		return store.AgentWait{}, err
	}
	if closed != nil {
		s.refreshNames(ctx)
		s.log().Info("a project agent cancelled its wait", "agent", subject, "wait", waitID)
		s.announceClosed(ctx, projectAgentClosedEvent(*closed), closed.ID)
		s.relayItem(ctx, *closed.WorkQualifiedID, closed.Item(), CauseCancelled)
	}
	return s.GetForProjectAgent(ctx, subject, projectID, waitID)
}

// relayItem relays a work item's project-agent waits: while any is OPEN,
// waiting with cause Wait and their labels; once none is, not waiting with
// the close's cause. workID names the item to qits-projects, by either id.
func (s *Service) relayItem(ctx context.Context, qualifiedID, workID, cause string) {
	open, err := s.q.ListOpenProjectAgentWaitsOnItem(ctx, store.ListOpenProjectAgentWaitsOnItemParams{QualifiedID: qualifiedID})
	if err != nil {
		s.log().Warn("a work item's waits could not be read; not relayed", "work", qualifiedID, "error", err)
		return
	}
	now := s.now()
	if len(open) == 0 {
		s.relay(ctx, workID, false, cause, nil, nil, now)
		return
	}
	labels := make([]string, len(open))
	for i, w := range open {
		labels[i] = w.Label
	}
	s.relay(ctx, workID, true, CauseWait, ptr(bounded(strings.Join(labels, "; "), 4*maxLabel)), nil, now)
}

// --- closing --------------------------------------------------------------------------------

func (s *Service) close(w *store.AgentWait, state string, eventID *string) {
	w.State = state
	w.ClosedAt = ptr(micros(s.now()))
	w.MatchedEventID = eventID
}

// closeRecorded closes a desk's or a project agent's wait and records what is
// to be announced on the row: a fresh event id, and a desk's turn.
func (s *Service) closeRecorded(w *store.AgentWait, state string, eventID, turn *string) {
	s.close(w, state, eventID)
	w.ClosedEventID = ptr(uuid.Must(uuid.NewV7()))
	if w.IsDesk() {
		w.ClosedTurn = turn
	}
}

func writeWait(ctx context.Context, q *store.Queries, w store.AgentWait) error {
	if _, err := q.UpdateWait(ctx, waitUpdate(w)); err != nil {
		return err
	}
	if w.ClosedAt == nil || w.WorkQualifiedID == nil || (w.AgentID == nil && w.ProjectAgentSubject == nil) {
		return nil
	}
	// The item waits no more, so the next goal of its agent names it (qits-5415).
	return q.AgentGoalAfterWait(ctx, store.AgentGoalAfterWaitParams{AgentID: w.AgentID, Subject: w.ProjectAgentSubject,
		QualifiedID: *w.WorkQualifiedID, At: *w.ClosedAt})
}

// closing is what closing waits in one transaction leaves to do once it
// committed.
type closing struct {
	closedFor          []placed
	deskClosed         []store.AgentWait
	projectAgentClosed []store.AgentWait
	announced          []pending
	woken              []woken
	closed             int
}

type woken struct {
	agentID   uuid.UUID
	workID    string
	sessionID *string
	cause     string
}

// placed is where an agent is listed: its wrapper and its slot.
type placed struct {
	repositoryID string
	workspaceID  *int64
}

func placedOfRow(a store.AgentWorktree) placed { return placed{a.Repository().Key(), a.WorkspaceID} }

// closeMatched closes the OPEN, locked wait MATCHED with turn as its wake.
// eventID is nil for a lookup.
func (s *Service) closeMatched(ctx context.Context, q *store.Queries, w *store.AgentWait, eventID *string, turn string, c *closing) error {
	return s.closeWith(ctx, q, w, apigen.AgentWaitStateMatched.String(), eventID, turn, CauseMatched, c, nil)
}

// closeBroken closes the OPEN, locked wait BROKEN.
func (s *Service) closeBroken(ctx context.Context, q *store.Queries, w *store.AgentWait, b Broken, c *closing) error {
	reason := bounded(b.Reason, maxBrokenReason)
	turn := brokenTurn(*w, b.Why, reason)
	w.BrokenReason = &reason
	err := s.closeWith(ctx, q, w, apigen.AgentWaitStateBroken.String(), nil, turn, CauseBroken, c, &reason)
	s.log().Info("a wait is broken", "holder", holderOf(*w), "label", w.Label, "reason", reason)
	return err
}

func (s *Service) closeWith(ctx context.Context, q *store.Queries, w *store.AgentWait, state string, eventID *string,
	turn, cause string, c *closing, reason *string) error {
	c.closed++
	if w.IsDesk() || w.ProjectAgentSubject != nil {
		s.closeRecorded(w, state, eventID, &turn)
		if err := writeWait(ctx, q, *w); err != nil {
			return err
		}
		if w.IsDesk() {
			c.deskClosed = append(c.deskClosed, *w)
		} else {
			c.projectAgentClosed = append(c.projectAgentClosed, *w)
			if agent, err := s.wakeStandingBySubject(ctx, q, *w.ProjectAgentSubject, projectAgentClosedTurn(*w), w.ClosedEventID); err != nil {
				return err
			} else if agent != nil {
				c.woken = append(c.woken, woken{agent.ID, agent.Item(), agent.SessionID, cause})
			}
		}
		return nil
	}
	s.close(w, state, eventID)
	if err := writeWait(ctx, q, *w); err != nil {
		return err
	}
	var label *string
	if state == apigen.AgentWaitStateBroken.String() {
		label = &w.Label
	}
	c.announced = append(c.announced, s.closedEvent(*w.AgentID, w.ID, state, eventID, label, reason))
	agent, err := s.wake(ctx, q, *w.AgentID, turn)
	if err != nil {
		return err
	}
	if p, ok, err := placedOf(ctx, q, *w.AgentID); err != nil {
		return err
	} else if ok {
		c.closedFor = append(c.closedFor, p)
	}
	if agent != nil {
		c.woken = append(c.woken, woken{agent.ID, agent.Item(), agent.SessionID, cause})
	}
	return nil
}

// wake appends turn to what the agent has still to hear, on its locked row,
// and answers the row; nil when it is gone or not ACTIVE.
func (s *Service) wake(ctx context.Context, q *store.Queries, agentID uuid.UUID, turn string) (*store.AgentWorktree, error) {
	a, err := q.LockAgent(ctx, agentID)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.State != apigen.AgentStateActive.String() {
		return nil, nil
	}
	if a.PendingText == nil {
		a.PendingText = &turn
	} else {
		a.PendingText = ptr(*a.PendingText + "\n\n" + turn)
	}
	// waitingSince stays (qits-1511); a turn that is not a nudge earns a fresh nudge later.
	a.NudgeCount = 0
	if _, err := q.UpdateAgent(ctx, agentUpdate(a)); err != nil {
		return nil, err
	}
	return &a, nil
}

func placedOf(ctx context.Context, q *store.Queries, agentID uuid.UUID) (placed, bool, error) {
	a, err := q.GetAgent(ctx, agentID)
	if isNoRows(err) {
		return placed{}, false, nil
	}
	if err != nil {
		return placed{}, false, err
	}
	return placedOfRow(a), true, nil
}

// afterMatched does what a commit of closes leaves: hint, announce, refresh
// the names, relay and kick. It answers how many waits matched with somebody
// to tell.
func (s *Service) afterMatched(ctx context.Context, c *closing) int {
	s.hint(c.closedFor)
	s.announceAll(ctx, c.announced)
	for _, w := range c.deskClosed {
		s.announceClosed(ctx, deskClosedEvent(w), w.ID)
	}
	for _, w := range c.projectAgentClosed {
		s.announceClosed(ctx, projectAgentClosedEvent(w), w.ID)
	}
	if c.closed > 0 {
		s.refreshNames(ctx)
	}
	s.relayItems(ctx, c.projectAgentClosed)
	for _, w := range c.woken {
		s.relay(ctx, w.workID, false, w.cause, s.waitingOn(ctx, w.agentID), w.sessionID, s.now())
	}
	if len(c.woken) > 0 && s.Agents != nil {
		s.Agents.Kick()
	}
	return len(c.woken) + len(c.deskClosed) + len(c.projectAgentClosed)
}

func (s *Service) relayItems(ctx context.Context, closed []store.AgentWait) {
	var order []store.AgentWait // one of each item
	causes := map[string]string{}
	for _, w := range closed {
		if _, ok := causes[*w.WorkQualifiedID]; !ok {
			order = append(order, w)
		}
		causes[*w.WorkQualifiedID] = causeOf(w.State)
	}
	for _, w := range order {
		s.relayItem(ctx, *w.WorkQualifiedID, w.Item(), causes[*w.WorkQualifiedID])
	}
}

func causeOf(state string) string {
	switch state {
	case apigen.AgentWaitStateMatched.String():
		return CauseMatched
	case apigen.AgentWaitStateTimedOut.String():
		return CauseTimedOut
	case apigen.AgentWaitStateBroken.String():
		return CauseBroken
	}
	return CauseCancelled
}

// Sweep times out OPEN waits past their expiry, cancels the OPEN waits of
// agents no longer ACTIVE (no wake), refreshes the names the listener reads,
// and publishes again every close whose announcement the bus never took. Run
// on every scheduler pass. Never fails the caller.
func (s *Service) Sweep(ctx context.Context) {
	now := s.now()
	c := &closing{}
	var timedOut []woken
	err := s.tx(ctx, func(q *store.Queries) error {
		inactive, err := q.LockOpenWaitsOfInactiveAgents(ctx)
		if err != nil {
			return err
		}
		for _, w := range inactive {
			s.close(&w, apigen.AgentWaitStateCancelled.String(), nil)
			if err := writeWait(ctx, q, w); err != nil {
				return err
			}
			c.announced = append(c.announced, s.closedEvent(*w.AgentID, w.ID, apigen.AgentWaitStateCancelled.String(), nil, nil, nil))
			if p, ok, err := placedOf(ctx, q, *w.AgentID); err != nil {
				return err
			} else if ok {
				c.closedFor = append(c.closedFor, p)
			}
			s.log().Info("an agent is no longer active: its wait is cancelled", "holder", holderOf(w), "label", w.Label)
		}
		expired, err := q.LockExpiredWaits(ctx, now)
		if err != nil {
			return err
		}
		for _, w := range expired {
			turn := timedOutTurn(w)
			if w.IsDesk() || w.ProjectAgentSubject != nil {
				s.closeRecorded(&w, apigen.AgentWaitStateTimedOut.String(), nil, &turn)
				if err := writeWait(ctx, q, w); err != nil {
					return err
				}
				if w.IsDesk() {
					c.deskClosed = append(c.deskClosed, w)
				} else {
					c.projectAgentClosed = append(c.projectAgentClosed, w)
					if a, err := s.wakeStandingBySubject(ctx, q, *w.ProjectAgentSubject, projectAgentClosedTurn(w), w.ClosedEventID); err != nil {
						return err
					} else if a != nil {
						timedOut = append(timedOut, woken{a.ID, a.Item(), a.SessionID, CauseTimedOut})
					}
				}
				s.log().Info("a wait timed out", "holder", holderOf(w), "label", w.Label)
				continue
			}
			s.close(&w, apigen.AgentWaitStateTimedOut.String(), nil)
			if err := writeWait(ctx, q, w); err != nil {
				return err
			}
			c.announced = append(c.announced, s.closedEvent(*w.AgentID, w.ID, apigen.AgentWaitStateTimedOut.String(), nil, nil, nil))
			a, err := s.wake(ctx, q, *w.AgentID, turn)
			if err != nil {
				return err
			}
			if p, ok, err := placedOf(ctx, q, *w.AgentID); err != nil {
				return err
			} else if ok {
				c.closedFor = append(c.closedFor, p)
			}
			if a != nil {
				timedOut = append(timedOut, woken{a.ID, a.Item(), a.SessionID, CauseTimedOut})
			}
			s.log().Info("a wait timed out", "holder", holderOf(w), "label", w.Label)
		}
		return nil
	})
	if err != nil {
		s.log().Warn("the declared-wait sweep failed; the next pass tries again", "error", err)
		s.announceUnannounced(ctx)
		return
	}
	s.hint(c.closedFor)
	s.announceAll(ctx, c.announced)
	for _, w := range c.deskClosed {
		s.announceClosed(ctx, deskClosedEvent(w), w.ID)
	}
	for _, w := range c.projectAgentClosed {
		s.announceClosed(ctx, projectAgentClosedEvent(w), w.ID)
	}
	s.refreshNames(ctx)
	s.relayItems(ctx, c.projectAgentClosed)
	for _, w := range timedOut {
		s.relay(ctx, w.workID, false, CauseTimedOut, s.waitingOn(ctx, w.agentID), w.sessionID, now)
	}
	if len(timedOut) > 0 && s.Agents != nil {
		s.Agents.Kick()
	}
	s.announceUnannounced(ctx)
}

// --- the outbox of the desk's and the project agent's closes ------------------------------

// announceClosed hands a committed close to the bus and marks the row once the
// bus took it. Not twice at once, and not twice in a row: the row is read
// again once this caller holds it (qits-1867).
func (s *Service) announceClosed(ctx context.Context, e eventstream.Event, waitID uuid.UUID) {
	if s.Bus == nil {
		return
	}
	s.mu.Lock()
	if s.announcing[waitID] {
		s.mu.Unlock()
		return
	}
	s.announcing[waitID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.announcing, waitID)
		s.mu.Unlock()
	}()
	owed, err := s.q.IsWaitOwed(ctx, waitID)
	if err != nil {
		s.log().Warn("a wait's close was not announced", "event", e.Name, "id", e.ID, "wait", waitID, "error", err)
		return
	}
	if !owed {
		return
	}
	if !s.publish(ctx, e) {
		return
	}
	if err := s.q.MarkWaitAnnounced(context.WithoutCancel(ctx), store.MarkWaitAnnouncedParams{ID: waitID, At: s.now()}); err != nil {
		s.log().Warn("a wait's announcement was not marked; the next sweep publishes it again", "wait", waitID, "error", err)
	}
}

// announceUnannounced publishes again every close the bus never took, under
// the id its close recorded.
func (s *Service) announceUnannounced(ctx context.Context) {
	if s.Bus == nil {
		return
	}
	rows, err := s.q.ListUnannouncedWaits(ctx)
	if err != nil {
		s.log().Warn("the unannounced wait closes could not be read", "error", err)
		return
	}
	for _, w := range rows {
		switch {
		case w.IsDesk():
			s.announceClosed(ctx, deskClosedEvent(w), w.ID)
		case w.ProjectAgentSubject != nil:
			s.announceClosed(ctx, projectAgentClosedEvent(w), w.ID)
		}
	}
}

// --- what an agent waits on (W5) ----------------------------------------------------------

// waitingOn is the agent's OPEN waits' labels, oldest first, joined; nil when
// none.
func (s *Service) waitingOn(ctx context.Context, agentID uuid.UUID) *string {
	open, err := s.q.ListOpenWaitsOfAgents(ctx, []uuid.UUID{agentID})
	if err != nil || len(open) == 0 {
		return nil
	}
	labels := make([]string, len(open))
	for i, w := range open {
		labels[i] = w.Label
	}
	return ptr(bounded(strings.Join(labels, "; "), 4*maxLabel))
}

// relayWaits says what the agent waits on now, busy or not (qits-1460).
func (s *Service) relayWaits(ctx context.Context, a *store.AgentWorktree, cause string) {
	if a == nil {
		return
	}
	on := s.waitingOn(ctx, a.ID)
	if a.WaitingSince != nil && s.Agents != nil {
		if label := s.Agents.UnheardLabel(*a); label != "" {
			if on != nil {
				label = *on + "; " + label
			}
			on = ptr(bounded(label, 4*maxLabel))
		}
	}
	if on != nil {
		cause = CauseWait
	}
	if a.Item() == "" {
		return
	}
	s.relay(ctx, a.Item(), a.WaitingSince != nil, cause, on, a.SessionID, s.now())
}

func (s *Service) relay(ctx context.Context, workID string, waiting bool, cause string, on, sessionID *string, at time.Time) {
	if s.Reporter == nil || strings.TrimSpace(workID) == "" {
		return
	}
	if err := s.Reporter.ReportWaiting(ctx, workID, Waiting{Waiting: waiting, Cause: cause, SessionID: sessionID,
		At: at.UnixMilli(), WaitingOn: on}); err != nil {
		s.log().Warn("a work item's waiting state was not relayed to qits-projects", "work", workID,
			"waiting", waiting, "cause", cause, "error", err)
	}
}

// hint fires AGENTS once per slot whose agent's wait opened or closed; an
// agent with no slot is in no listing.
func (s *Service) hint(ps []placed) {
	if s.Hints == nil {
		return
	}
	seen := map[string]bool{}
	for _, p := range ps {
		if p.workspaceID == nil {
			continue
		}
		key := p.repositoryID + "/" + itoa(*p.workspaceID)
		if seen[key] {
			continue
		}
		seen[key] = true
		s.Hints.AgentsChanged(p.repositoryID, *p.workspaceID)
	}
}

// --- the event names the listener reads ---------------------------------------------------

func (s *Service) addName(name *string) {
	if name == nil {
		return
	}
	s.namesMu.Lock()
	s.names[*name] = true
	s.namesMu.Unlock()
}

// refreshNames reads the OPEN waits' event names again.
func (s *Service) refreshNames(ctx context.Context) error {
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	names, err := s.q.OpenWaitEventNames(ctx)
	if err != nil {
		s.log().Warn("the open waits' event names could not be read", "error", err)
		return err
	}
	next := make(map[string]bool, len(names))
	for _, n := range names {
		next[n] = true
	}
	s.names, s.namesLoaded = next, true
	return nil
}

// Selects tells whether some OPEN wait names the event, or the event may
// declare or end a membership wait (derives): the listener's cheap
// narrowing. Until the names were read once, and when they cannot be, it
// selects, so the event is handled (and stays owed if that fails).
func (s *Service) Selects(ctx context.Context, name string) bool {
	if derives(name) {
		return true
	}
	s.namesMu.Lock()
	loaded := s.namesLoaded
	s.namesMu.Unlock()
	if !loaded && s.refreshNames(ctx) != nil {
		return true
	}
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	return name != "" && s.names[name]
}

// Listener is the durable listener over every event (Java AgentWaitListener):
// every event some OPEN wait names is matched. An error leaves it owed.
func (s *Service) Listener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ListenerID,
		Names:      []string{"*"},
		Selects:    func(f eventstream.Frame) bool { return s.Selects(context.Background(), f.Name) },
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var at *time.Time
			if !f.OccurredAt.IsZero() {
				at = &f.OccurredAt
			}
			_, err := s.OnEvent(ctx, f.ID, f.Name, at, f.Payload)
			return err
		},
	}
}

// Run runs the scheduler pass's share of the waits every SweepInterval until
// ctx ends: the sweep and the subject lookups.
func (s *Service) Run(ctx context.Context) {
	every := s.Settings.SweepInterval
	if every <= 0 {
		every = DefaultSettings.SweepInterval
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.Sweep(ctx)
		s.ResolveUnresolved(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// --- matching ------------------------------------------------------------------------------

// OnEvent matches an event against every OPEN wait of its name: each match is
// closed MATCHED and its holder told. A second delivery finds the waits closed
// and changes nothing. It answers how many matched with somebody to tell.
//
// An add's JOINED then declares its branch's membership wait, and a dropped
// item ends its project agents' (qits-3636): after the match, so a wait
// declared here is never matched by the event that declared it. The add also
// tells the other OPEN preset waits on its request (qits-3651, joins.go).
func (s *Service) OnEvent(ctx context.Context, eventID, name string, occurredAt *time.Time, payload string) (int, error) {
	n, err := s.match(ctx, eventID, name, occurredAt, payload, nil)
	if err != nil || !derives(name) {
		return n, err
	}
	return n, s.derive(ctx, eventID, name, occurredAt, payload)
}

func (s *Service) match(ctx context.Context, eventID, name string, occurredAt *time.Time, payload string, only *uuid.UUID) (int, error) {
	if strings.TrimSpace(name) == "" {
		return 0, nil
	}
	tree := selection.ParsePayload(payload)
	// Looked up before the transaction, which holds the waits.
	event, err := s.itemEventOf(ctx, name, tree)
	if err != nil {
		return 0, err
	}
	c := &closing{}
	err = s.tx(ctx, func(q *store.Queries) error {
		open, err := q.LockOpenWaitsByEvent(ctx, name)
		if err != nil {
			return err
		}
		for _, w := range open {
			if only != nil && *only != w.ID {
				continue
			}
			sel, why := storedSelection(w.Selection)
			dirty := false
			if !w.IsDesk() {
				if changed := s.recordSubjectState(&w, sel, name, occurredAt, event.technical); changed != nil {
					dirty = true
					if w.AgentID != nil {
						c.announced = append(c.announced, *changed)
					}
				}
			}
			closed, err := func() (bool, error) {
				if sel == nil {
					s.log().Warn("a wait has an unreadable selection; skipped", "wait", w.ID, "error", why)
					return false, nil
				}
				old := occurredBefore(occurredAt, w.CreatedAt)
				if old && only == nil && !answersForJoins(w) {
					return false, nil
				}
				if ownComment(w, name, tree) {
					return false, nil
				}
				tree, matches := event.matchedView(*sel, name)
				if !matches {
					return false, nil
				}
				if old && (only == nil || staleMatch(w, *sel, tree)) {
					// From before the wait, but news all the same after the join it answers for.
					if news, err := newsOfJoin(ctx, q, w, occurredAt, tree); err != nil {
						return false, err
					} else if news {
						old = false
					}
				}
				if old && only == nil {
					return false, nil
				}
				if old && staleMatch(w, *sel, tree) {
					s.log().Info("a preset wait's look-back skipped an outcome from before it", "holder", holderOf(w),
						"label", w.Label, "event", name, "id", eventID)
					return false, nil
				}
				s.log().Info("a wait matched", "holder", holderOf(w), "label", w.Label, "event", name, "id", eventID)
				turn := matchedTurn(calledBy(w), *sel, eventID, occurredAt, tree)
				if isPreset(w) {
					turn = s.namedOutcome(&w, *sel, tree, turn)
				}
				if err := accountOutcome(ctx, q, w, *sel, occurredAt, tree); err != nil {
					return false, err
				}
				return true, s.closeMatched(ctx, q, &w, ptr(eventID), turn, c)
			}()
			if err != nil {
				return err
			}
			if dirty && !closed {
				if err := writeWait(ctx, q, w); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return s.afterMatched(ctx, c), nil
}

// storedSelection reads a stored selection; nil with the reason when it
// cannot be read, and nil for a timer.
func storedSelection(stored *string) (*selection.Selection, string) {
	if stored == nil {
		return nil, "a timer has no selection"
	}
	sel, err := selection.Parse([]byte(*stored))
	if err != nil {
		return nil, err.Error()
	}
	return &sel, ""
}

// occurredBefore tells whether an event at occurredAt happened before a wait
// created at createdAt (qits-1677): only when the whole microsecond it fell
// in is. An event with no time counts as new.
func occurredBefore(occurredAt *time.Time, createdAt time.Time) bool {
	return occurredAt != nil && !createdAt.IsZero() && micros(*occurredAt).Add(time.Microsecond).Before(createdAt)
}

// ownComment tells whether the event is the waiter's own comment (qits-1759),
// which never matches its wait.
func ownComment(w store.AgentWait, name string, tree any) bool {
	obj, ok := tree.(map[string]any)
	if name != EntityCommented || !ok {
		return false
	}
	if w.WaiterSubject != nil {
		if by, ok := text(obj, "changedBy"); ok && by == *w.WaiterSubject {
			return true
		}
	}
	if !w.IsDesk() && w.AgentID != nil {
		author, ok := text(obj, "author")
		return ok && author == w.AgentID.String()
	}
	return false
}

// recordSubjectState writes the state the event says the wait's subject is
// in, when it names the subject and says another state than the recorded one
// at no older instant; it answers the AgentWaitChanged to announce.
func (s *Service) recordSubjectState(w *store.AgentWait, sel *selection.Selection, name string, occurredAt *time.Time, tree any) *pending {
	kind := KindOf(w.SubjectKind)
	if !looksUp(kind) {
		return nil
	}
	var subject *Subject
	if sel != nil {
		p := ParseSubject(sel)
		subject = &p
	}
	state, ok := StateIn(subject, name, tree, subjectRefs(*w))
	if !ok || (w.SubjectState != nil && state == *w.SubjectState) {
		return nil
	}
	if kind == apigen.WaitSubjectKindBranch.String() && subject != nil && subject.StatePath == pathStep {
		obj, _ := tree.(map[string]any)
		if repository, _ := text(obj, pathRepo); !showsStep(BranchScopes(sel), repository, state) {
			return nil
		}
	}
	at := s.now()
	if occurredAt != nil {
		at = *occurredAt
	}
	at = micros(at)
	if w.SubjectStateAt != nil && at.Before(*w.SubjectStateAt) {
		return nil
	}
	w.SubjectState, w.SubjectStateAt = &state, &at
	s.log().Info("a wait's subject moved", "holder", holderOf(*w), "label", w.Label, "subject", deref(w.SubjectRef), "state", state)
	p := s.changedEvent(*w, kind)
	return &p
}

// catchUp is the look-back (qits-1668): the events of the selection's name
// from Lookback before the declaration are matched against this one wait,
// up to the first match. Only what still holds is replayed (qits-1677). A
// wait that answers for an older join looks back to the join.
func (s *Service) catchUp(ctx context.Context, waitID uuid.UUID, sel *selection.Selection, declaredAt time.Time, join *branchJoin) {
	if sel == nil || s.Settings.Lookback <= 0 || s.Recent == nil {
		return
	}
	since := declaredAt.Add(-s.Settings.Lookback)
	if join != nil && join.at.Before(since) {
		since = join.at
	}
	recent, err := s.Recent.Since(ctx, sel.Event, since)
	if err != nil {
		s.log().Warn("a wait could not read the recent events of its name, so it sees new ones only",
			"wait", waitID, "event", sel.Event, "error", err)
		return
	}
	for _, f := range s.replayed(ctx, waitID, *sel, declaredAt, recent) {
		n, err := s.match(ctx, f.ID, f.Name, f.OccurredAt, f.Payload, &waitID)
		if err != nil {
			s.log().Warn("a wait's look-back stopped", "wait", waitID, "error", err)
			return
		}
		if n > 0 {
			return
		}
	}
}

// replayed are the frames the look-back may match the wait against: on a
// stateful subject only the latest frame that says its state; otherwise only
// frames at or after the declaration.
func (s *Service) replayed(ctx context.Context, waitID uuid.UUID, sel selection.Selection, declaredAt time.Time, recent []Frame) []Frame {
	var named []Frame
	for _, f := range recent {
		if f.Name == sel.Event {
			named = append(named, f)
		}
	}
	subject := ParseSubject(&sel)
	switch subject.Kind {
	case apigen.WaitSubjectKindOther.String(), apigen.WaitSubjectKindComments.String():
		var out []Frame
		for _, f := range named {
			if !occurredBefore(f.OccurredAt, declaredAt) {
				out = append(out, f)
			}
		}
		return out
	case apigen.WaitSubjectKindTimer.String():
		return nil
	}
	refs := []string{subject.Ref}
	if row, err := s.q.GetWait(ctx, waitID); err == nil {
		refs = append(refs, deref(row.SubjectID), deref(row.SubjectQualifiedID))
	}
	var latest *Frame
	for i, f := range named {
		event, err := s.itemEventOf(ctx, f.Name, selection.ParsePayload(f.Payload))
		if err != nil {
			s.log().Warn("an earlier event names a work item that could not be looked up; read as it is", "wait", waitID, "event", f.ID, "error", err)
		}
		if _, ok := StateIn(&subject, sel.Event, event.technical, refs); ok {
			latest = &named[i]
		}
	}
	if latest == nil {
		return nil
	}
	return []Frame{*latest}
}

func (s *Service) isOpen(ctx context.Context, id uuid.UUID) bool {
	w, err := s.q.GetWait(ctx, id)
	return err == nil && w.State == apigen.AgentWaitStateOpen.String()
}

// --- the subject's lookup (epic qits-1681) ------------------------------------------------

// resolveSubject looks the wait's subject up now and writes what was found;
// a target state closes it MATCHED, a subject that can no longer get there
// BROKEN. One wait's lookups run one at a time, and one resolved at or after
// asked is not asked again (qits-2508). It answers whether it was resolved.
func (s *Service) resolveSubject(ctx context.Context, waitID uuid.UUID, asked time.Time) bool {
	if s.Resolver == nil {
		return false
	}
	h := fnv.New32a()
	_, _ = h.Write(waitID[:])
	lock := &s.locks[h.Sum32()%lookupLocks]
	lock.Lock()
	defer lock.Unlock()
	return s.resolveLocked(ctx, waitID, asked)
}

func (s *Service) resolveLocked(ctx context.Context, waitID uuid.UUID, asked time.Time) bool {
	w, err := s.q.GetWait(ctx, waitID)
	if err != nil || w.State != apigen.AgentWaitStateOpen.String() {
		return false
	}
	if w.SubjectResolvedAt != nil && !w.SubjectResolvedAt.Before(asked) {
		return false
	}
	kind := KindOf(w.SubjectKind)
	if !looksUp(kind) || w.SubjectRef == nil {
		return false
	}
	ref := *w.SubjectRef
	found, rerr := s.lookUp(ctx, w, kind, ref)
	if found == nil && rerr == nil {
		return false
	}
	if kind == apigen.WaitSubjectKindBranch.String() && rerr == nil {
		sel, _ := storedSelection(w.Selection)
		found, rerr = s.knowRepositories(ctx, sel, found)
	}
	now := s.now()
	if rerr != nil {
		if s.Settings.SubjectRetryEvery > 0 {
			s.mu.Lock()
			s.retryAfter[waitID] = now.Add(s.Settings.SubjectRetryEvery)
			s.mu.Unlock()
		}
		failure := bounded(rerr.Error(), maxSubjectError)
		gone := errors.Is(rerr, ErrNotFound)
		c := &closing{}
		err := s.tx(ctx, func(q *store.Queries) error {
			w, err := q.LockWait(ctx, waitID)
			if isNoRows(err) || (err == nil && w.State != apigen.AgentWaitStateOpen.String()) {
				return nil
			}
			if err != nil {
				return err
			}
			w.SubjectError = &failure
			if gone {
				if b := BreaksOnNotFound(kind, subjectName(w, kind), failure); b != nil {
					return s.closeBroken(ctx, q, &w, *b, c)
				}
			}
			return writeWait(ctx, q, w)
		})
		if err != nil {
			s.log().Warn("a wait's lookup failure was not written", "wait", waitID, "error", err)
			return false
		}
		s.afterMatched(ctx, c)
		s.log().Info("a wait's subject was not looked up", "wait", waitID, "kind", kind, "ref", ref, "error", failure)
		return false
	}
	s.mu.Lock()
	delete(s.retryAfter, waitID)
	s.mu.Unlock()
	c := &closing{}
	err = s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWait(ctx, waitID)
		if isNoRows(err) || (err == nil && w.State != apigen.AgentWaitStateOpen.String()) {
			return nil
		}
		if err != nil {
			return err
		}
		sel, _ := storedSelection(w.Selection)
		read, meets := *found, stateMeets(sel, found.State)
		var met []Delivery
		if kind == apigen.WaitSubjectKindBranch.String() && found.Branch != nil {
			read, met = BranchReading(sel, found.Branch)
			meets = len(met) > 0
		}
		before := w.SubjectState
		if changed := s.applyResolution(&w, kind, read, now); changed != nil && w.AgentID != nil {
			c.announced = append(c.announced, *changed)
		}
		reached, in := meets && reachedTarget(w, kind, read), ""
		broke, err := deliveryOfJoin(ctx, q, w, sel, read.Branch)
		if err != nil {
			return err
		}
		if broke != nil && (reached || subjectOfWait(w).StatePath == pathEvery) {
			// Everywhere never says a delivery broke, and another repository's may have broken too.
			w.SubjectState, w.SubjectStateAt = &broke.Step, microsPtr(broke.ChangedAt)
			reached, in = true, deliveryPlace(broke.Repository, broke.QualifiedID)
		} else {
			broke = nil
			reached = reached && !staleLookup(w, kind, before)
			if reached && kind == apigen.WaitSubjectKindBranch.String() {
				// The same state may be recorded from another repository, by a version before qits-5122.
				w.SubjectStateAt = microsPtr(read.StateAt)
			}
			in = lookedUpIn(w, read)
		}
		if reached {
			s.log().Info("a wait matched on its lookup", "wait", w.ID, "label", w.Label, "kind", kind, "ref", ref,
				"state", deref(w.SubjectState))
			turn := lookedUpTurn(w, kind)
			if isPreset(w) {
				turn = withOutcome(turn, outcomeLine(kind, outcomeName(w, kind, nil), deref(w.SubjectState), in))
			}
			if err := accountLookup(ctx, q, w, met, broke); err != nil {
				return err
			}
			return s.closeMatched(ctx, q, &w, nil, turn, c)
		}
		if b := breaks(w, kind, read, now); b != nil {
			return s.closeBroken(ctx, q, &w, *b, c)
		}
		return writeWait(ctx, q, w)
	})
	if err != nil {
		s.log().Warn("a wait's subject was not looked up", "wait", waitID, "error", err)
		return false
	}
	s.afterMatched(ctx, c)
	return true
}

// lookUp asks for the wait's subject. The lookup of every project says the least advanced step of them
// all as everywhere, so a preset wait on one project's asks for that project; its slug was checked.
func (s *Service) lookUp(ctx context.Context, w store.AgentWait, kind, ref string) (*Resolved, error) {
	if isPreset(w) && kind == apigen.WaitSubjectKindBranch.String() {
		if subject := subjectOfWait(w); subject != nil && subject.Project != "" && subject.StatePath == pathEvery {
			return s.Resolver.ResolveBranch(ctx, ref, subject.Project)
		}
	}
	return s.Resolver.Resolve(ctx, kind, ref)
}

// applyResolution writes a lookup onto the wait: the ids, a run's expected
// finish, the time and no error; the state unless it is the recorded one or
// older than it. It answers the AgentWaitChanged when the state moved.
func (s *Service) applyResolution(w *store.AgentWait, kind string, r Resolved, now time.Time) *pending {
	if r.SubjectID != "" {
		w.SubjectID = &r.SubjectID
	}
	if r.SubjectQualifiedID != "" {
		w.SubjectQualifiedID = &r.SubjectQualifiedID
	}
	w.SubjectProjectSlug = subjectProject(*w, kind, r)
	w.SubjectExpectedBy = microsPtr(r.ExpectedBy)
	w.SubjectResolvedAt = ptr(micros(now))
	w.SubjectError = nil
	if kind == apigen.WaitSubjectKindComments.String() || r.State == "" {
		return nil
	}
	at := microsPtr(r.StateAt)
	older := w.SubjectState != nil && (at == nil || (w.SubjectStateAt != nil && at.Before(*w.SubjectStateAt)))
	if older || (w.SubjectState != nil && r.State == *w.SubjectState) {
		return nil
	}
	w.SubjectState, w.SubjectStateAt = ptr(r.State), at
	s.log().Info("a wait's subject moved (looked up)", "holder", holderOf(*w), "label", w.Label,
		"subject", deref(w.SubjectRef), "state", r.State)
	p := s.changedEvent(*w, kind)
	return &p
}

// subjectProject is the slug of the project a lookup says the wait's subject is of; the one known before
// when it says none. A branch may be in several projects: it is of the one the selection names, else of
// the one all its deliveries are in, else of none.
func subjectProject(w store.AgentWait, kind string, r Resolved) *string {
	if kind != apigen.WaitSubjectKindBranch.String() {
		if r.ProjectSlug == "" {
			return w.SubjectProjectSlug
		}
		return &r.ProjectSlug
	}
	subject := subjectOfWait(w)
	if subject != nil && subject.Project != "" {
		return &subject.Project
	}
	rows := BranchRows(subject, r.Branch)
	if len(rows) == 0 || rows[0].ProjectSlug == "" ||
		slices.ContainsFunc(rows, func(d Delivery) bool { return d.ProjectSlug != rows[0].ProjectSlug }) {
		return nil
	}
	return &rows[0].ProjectSlug
}

func microsPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return ptr(micros(*t))
}

// reachedTarget tells whether a lookup put the subject in one of its target
// states.
func reachedTarget(w store.AgentWait, kind string, r Resolved) bool {
	if kind == apigen.WaitSubjectKindComments.String() || r.State == "" || w.SubjectState == nil || r.State != *w.SubjectState {
		return false
	}
	targets := targetStatesOf(w.TargetStates)
	return targets != nil && slices.Contains(targets, *w.SubjectState)
}

// breaks tells whether the lookup just written onto w breaks it.
func breaks(w store.AgentWait, kind string, r Resolved, now time.Time) *Broken {
	targets := targetStatesOf(w.TargetStates)
	if targets == nil {
		targets = []string{}
	}
	name := subjectName(w, kind)
	if kind == apigen.WaitSubjectKindBranch.String() && r.Branch != nil {
		if r.State != "" && r.State != deref(w.SubjectState) {
			return nil
		}
		return breaksInEveryScope(w, name, targets, r.Branch, now)
	}
	if r.State == "" || r.State != deref(w.SubjectState) {
		return nil
	}
	since := w.SubjectStateAt
	if since == nil {
		since = r.StateAt
	}
	if since == nil {
		since = &w.CreatedAt
	}
	return BreaksOnSeen(kind, targets, &Seen{Name: name, State: r.State, Since: since, Detail: quotedDetail(r.Detail)}, now)
}

// breaksInEveryScope is the rules on a branch's lookup, for each repository the
// wait's groups name: while one may still be met, the wait is not broken. The
// reason is the first one's.
func breaksInEveryScope(w store.AgentWait, name string, targets []string, b *Branch, now time.Time) *Broken {
	sel, _ := storedSelection(w.Selection)
	scopes := BranchScopes(sel)
	if len(scopes) < 2 {
		return BreaksOnBranch(subjectOfWait(w), name, targets, b, w.CreatedAt, now)
	}
	var first *Broken
	for _, s := range scopes {
		one := BreaksOnBranch(&s, name, s.TargetStates, b, w.CreatedAt, now)
		if one == nil {
			return nil
		}
		if first == nil {
			first = one
		}
	}
	return first
}

// subjectOfWait is the wait's parsed subject; nil when its selection cannot
// be read.
func subjectOfWait(w store.AgentWait) *Subject {
	sel, _ := storedSelection(w.Selection)
	if sel == nil {
		return nil
	}
	p := ParseSubject(sel)
	return &p
}

// ResolveUnresolved is the scheduler pass's share of the lookups: the OPEN
// waits never looked up, or last looked up RecheckEvery ago, longest unread
// first, at most 20 and for at most 10s; a failed one waits
// SubjectRetryEvery. Run on every scheduler pass; it satisfies qits-3344's
// agents.Waits with Sweep.
func (s *Service) ResolveUnresolved(ctx context.Context) { s.resolveUnresolved(ctx) }

// resolveUnresolved answers how many were resolved.
func (s *Service) resolveUnresolved(ctx context.Context) int {
	if s.Resolver == nil {
		return 0
	}
	now := s.now()
	s.mu.Lock()
	for id, at := range s.retryAfter {
		if !at.After(now) {
			delete(s.retryAfter, id)
		}
	}
	s.mu.Unlock()
	rows, err := s.q.ListOpenDueWaits(ctx, store.ListOpenDueWaitsParams{ResolvedBefore: now.Add(-RecheckEvery),
		MaxRows: 10 * maxResolvedPerPass})
	if err != nil {
		s.log().Warn("the waits due a lookup could not be read", "error", err)
		return 0
	}
	type due struct {
		id    uuid.UUID
		asked time.Time
	}
	var list []due
	s.mu.Lock()
	for _, w := range rows {
		if len(list) == maxResolvedPerPass {
			break
		}
		if _, skip := s.retryAfter[w.ID]; skip {
			continue
		}
		list = append(list, due{w.ID, askedAfter(w.SubjectResolvedAt)})
	}
	s.mu.Unlock()
	deadline := time.Now().Add(resolveBudget)
	n := 0
	for _, d := range list {
		if time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		if s.resolveSubject(ctx, d.id, d.asked) {
			n++
		}
	}
	return n
}

// askedAfter is the asked of a caller that saw the wait resolved at seen: any
// later resolution is news to it.
func askedAfter(seen *time.Time) time.Time {
	if seen == nil {
		return time.Unix(0, 0)
	}
	return micros(*seen).Add(time.Microsecond)
}

// --- helpers -------------------------------------------------------------------------------

// projectOf is the slug of the repository's project, remembered once known; ""
// when it cannot be found.
func (s *Service) projectOf(ctx context.Context, repositoryID string) string {
	if repositoryID == "" || s.Repositories == nil {
		return ""
	}
	s.mu.Lock()
	known, ok := s.projects[repositoryID]
	s.mu.Unlock()
	if ok {
		return known
	}
	repo, found, err := s.Repositories.Find(ctx, repositoryID)
	if err != nil || !found || repo.ProjectSlug == "" {
		return ""
	}
	s.mu.Lock()
	s.projects[repositoryID] = repo.ProjectSlug
	if len(s.projects) > 10_000 {
		clear(s.projects)
	}
	s.mu.Unlock()
	return repo.ProjectSlug
}

// repoName is the repository's name for an event's twin, kept ten minutes.
func (s *Service) repoName(ctx context.Context, repositoryID string) string {
	if repositoryID == "" || s.Repositories == nil {
		return ""
	}
	now := s.now()
	s.mu.Lock()
	held, ok := s.repoNames[repositoryID]
	s.mu.Unlock()
	if ok && now.Before(held.until) {
		return held.name
	}
	repo, found, err := s.Repositories.Find(ctx, repositoryID)
	if err != nil {
		return held.name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !found {
		delete(s.repoNames, repositoryID)
		return ""
	}
	if len(s.repoNames) > 10_000 {
		clear(s.repoNames)
	}
	s.repoNames[repositoryID] = heldName{repo.Name, now.Add(10 * time.Minute)}
	return repo.Name
}

// targetStatesOf is the stored target states: nil when none is stored, empty
// when they cannot be read.
func targetStatesOf(stored *string) []string {
	if stored == nil {
		return nil
	}
	tree := selection.ParsePayload(*stored)
	list, ok := tree.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v == nil {
			out = append(out, "null")
			continue
		}
		switch v.(type) {
		case map[string]any, []any:
			out = append(out, "")
		default:
			out = append(out, selection.AsString(v))
		}
	}
	return out
}

// holderOf names a wait's holder for a log line, as Java WaitHolder does
// (qits-2668).
func holderOf(w store.AgentWait) string { return waitHolder(w) }

func (s *Service) wakeStandingBySubject(ctx context.Context, q *store.Queries, subject, turn string, sourceEventID *uuid.UUID) (*store.AgentWorktree, error) {
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(turn) == "" {
		return nil, nil
	}
	found, err := q.FindActiveAgentByTokenSubject(ctx, subject)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if found.Kind != apigen.AgentKindStanding.String() && found.Kind != apigen.AgentKindAdhoc.String() {
		return nil, nil
	}
	a, err := q.LockAgent(ctx, found.ID)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if a.State != apigen.AgentStateActive.String() {
		return nil, nil
	}
	if sourceEventID != nil && *sourceEventID != uuid.Nil {
		n, err := q.ClaimStandingNotice(ctx, store.ClaimStandingNoticeParams{
			AgentID: a.ID, SourceEventID: sourceEventID.String(), NoticedAt: s.now(),
		})
		if err != nil || n == 0 {
			return nil, err
		}
	}
	if a.PendingText == nil {
		a.PendingText = &turn
	} else {
		a.PendingText = ptr(*a.PendingText + "\n\n" + turn)
	}
	a.NudgeCount = 0
	if _, err := q.UpdateAgent(ctx, agentUpdate(a)); err != nil {
		return nil, err
	}
	return &a, nil
}

func projectAgentClosedTurn(w store.AgentWait) string {
	item := deref(w.WorkQualifiedID)
	if w.State == apigen.AgentWaitStateMatched.String() {
		what := " matched on lookup"
		if w.MatchedEventID != nil {
			what = " matched " + deref(w.EventName) + " " + *w.MatchedEventID
		}
		tail := ")"
		if isPreset(w) && w.SubjectState != nil {
			out := strings.TrimSpace(*w.SubjectState)
			if strings.HasPrefix(out, "Outcome:") {
				tail = ") " + out
			} else if out != "" {
				tail = ": " + out + ")"
			}
		}
		return `(wait "` + w.Label + `" for ` + item + what + tail
	}
	if w.State == apigen.AgentWaitStateTimedOut.String() {
		if w.EventName == nil {
			return `(timer "` + w.Label + `" for ` + item + ` is up)`
		}
		return `(wait "` + w.Label + `" for ` + item + ` timed out)`
	}
	if w.State == apigen.AgentWaitStateBroken.String() {
		return `(wait "` + w.Label + `" for ` + item + ` broke: ` + deref(w.BrokenReason) + `)`
	}
	return ""
}

func projectAgentJoinedTurn(w store.AgentWait, j joined) string {
	return `(wait "` + w.Label + `" for ` + deref(w.WorkQualifiedID) + `: ` + j.branch + ` joined ` + j.qualifiedID + `)`
}

func agentUpdate(a store.AgentWorktree) store.UpdateAgentParams {
	return store.UpdateAgentParams{WorkspaceID: a.WorkspaceID, WorkID: a.WorkID,
		EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: a.WrapperBranch, Harness: a.Harness,
		State: a.State, RunState: a.RunState, SessionID: a.SessionID, CommandID: a.CommandID, EntityTitle: a.EntityTitle,
		EntityStatus: a.EntityStatus, EntityBlocked: a.EntityBlocked, BlockSource: a.BlockSource, BlockAuthor: a.BlockAuthor,
		PendingText: a.PendingText, PendingCompact: a.PendingCompact, SaidID: a.SaidID, SaidText: a.SaidText,
		SaidAt: a.SaidAt, SaidFirstAt: a.SaidFirstAt, SaidTries: a.SaidTries, CommissionedTokenID: a.CommissionedTokenID,
		CommissionedTokenSubject: a.CommissionedTokenSubject, CommissionedToken: a.CommissionedToken, GitRefs: a.GitRefs,
		WaitingSince: a.WaitingSince, LastActivityAt: a.LastActivityAt, CleanupPromptedAt: a.CleanupPromptedAt,
		ObsoleteAt: a.ObsoleteAt, BranchConsumedAt: a.BranchConsumedAt, ConsumedVersion: a.ConsumedVersion,
		ConsumedCommit: a.ConsumedCommit, StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt,
		StartedWorkspaceID: a.StartedWorkspaceID, NudgedAt: a.NudgedAt, NudgeCount: a.NudgeCount, BlockedAt: a.BlockedAt,
		DeskAskedAt: a.DeskAskedAt, AttentionCode: a.AttentionCode, AttentionReason: a.AttentionReason,
		AttentionSince: a.AttentionSince, AttentionWaitID: a.AttentionWaitID, PlacedAt: a.PlacedAt, StartedAt: a.StartedAt,
		QueuedAt: a.QueuedAt, ProvisionFailures: a.ProvisionFailures, ProvisionFailureCause: a.ProvisionFailureCause,
		ProvisionFailureSlots: a.ProvisionFailureSlots, RemovedAt: a.RemovedAt, Surface: a.Surface,
		Description: a.Description, ID: a.ID}
}

func waitUpdate(w store.AgentWait) store.UpdateWaitParams {
	return store.UpdateWaitParams{State: w.State, ExpiresAt: w.ExpiresAt, ExpiryIsCeiling: w.ExpiryIsCeiling,
		MatchedEventID: w.MatchedEventID, ClosedAt: w.ClosedAt, BrokenReason: w.BrokenReason, ClosedEventID: w.ClosedEventID,
		ClosedTurn: w.ClosedTurn, AnnouncedAt: w.AnnouncedAt, SubjectKind: w.SubjectKind, SubjectRef: w.SubjectRef,
		SubjectID: w.SubjectID, SubjectQualifiedID: w.SubjectQualifiedID, SubjectProjectSlug: w.SubjectProjectSlug, TargetStates: w.TargetStates,
		SubjectState: w.SubjectState, SubjectStateAt: w.SubjectStateAt, SubjectExpectedBy: w.SubjectExpectedBy,
		SubjectResolvedAt: w.SubjectResolvedAt, SubjectError: w.SubjectError, ID: w.ID}
}
