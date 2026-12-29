package agents

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
)

// The Agent* events of the Java workspaces-events module, their fields in
// the records' order. A null field is left out, as the Java library's
// canonical JSON does; eventId and occurredAt are the frame's.

// The event names.
const (
	EventActivityChanged  = "AgentActivityChanged"
	EventAttentionChanged = "AgentAttentionChanged"
	EventCleanupDeferred  = "AgentCleanupDeferred"
	EventHarnessExited    = "AgentHarnessExited"
	EventNudged           = "AgentNudged"
	EventObsolete         = "AgentObsolete"
	EventPlaced           = "AgentPlaced"
	EventRemoved          = "AgentRemoved"
	EventRequeued         = "AgentRequeued"
	EventStarted          = "AgentStarted"
	EventStartRefused     = "AgentStartRefused"
	EventStopped          = "AgentStopped"
)

// The events' reasons and codes, as the Java records name them.
const (
	// AgentRemoved
	RemovedObsoleteNeverPlaced   = "OBSOLETE_NEVER_PLACED"
	RemovedObsoleteWorkspaceGone = "OBSOLETE_WORKSPACE_GONE"
	RemovedObsoleteNeverStarted  = "OBSOLETE_NEVER_STARTED"
	RemovedFailedSlotUnchecked   = "FAILED_SLOT_UNCHECKED"
	RemovedUnknownToDaemon       = "UNKNOWN_TO_DAEMON"
	RemovedReleasedIdleClean     = "RELEASED_IDLE_CLEAN"
	RemovedDroppedIdleClean      = "DROPPED_IDLE_CLEAN"
	RemovedDiscarded             = "DISCARDED"
	// AgentRequeued
	RequeuedWorkspaceFailed = "WORKSPACE_FAILED"
	RequeuedWorkspaceGone   = "WORKSPACE_GONE"
	// AgentNudged
	NudgedIdle        = "IDLE"
	NudgedSelfBlocked = "SELF_BLOCKED"
	// AgentHarnessExited
	StoppedByKilled = "KILLED"
	StoppedBySelf   = "SELF"
	// AgentCleanupDeferred
	DeferredItemNotClosed        = "ITEM_NOT_CLOSED"
	DeferredRecentlyActive       = "RECENTLY_ACTIVE"
	DeferredTurnPending          = "TURN_PENDING"
	DeferredHarnessBusy          = "HARNESS_BUSY"
	DeferredDaemonNotConnected   = "DAEMON_NOT_CONNECTED"
	DeferredNoDaemonClient       = "NO_DAEMON_CLIENT"
	DeferredCheckUnanswered      = "CHECK_UNANSWERED"
	DeferredBusyInBackground     = "BUSY_IN_BACKGROUND"
	DeferredRemovalUnanswered    = "REMOVAL_UNANSWERED"
	DeferredLeftoverWorkPrompted = "LEFTOVER_WORK_PROMPTED"
	DeferredInRelease            = "IN_RELEASE"
	DeferredSlotFailed           = "SLOT_FAILED"
	DeferredLeftoverWorkStopped  = "LEFTOVER_WORK_STOPPED"
)

// ActivityChanged is AgentActivityChanged.
type ActivityChanged struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	ProjectID       *string `json:"projectId,omitempty"`
	ProjectSlug     string  `json:"projectSlug,omitempty"`
	Activity        string  `json:"activity,omitempty"`
	WaitingSince    *string `json:"waitingSince,omitempty"`
	At              string  `json:"at"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// AttentionChanged is AgentAttentionChanged.
type AttentionChanged struct {
	AgentID string `json:"agentId"`
	// AgentName is a named agent's, such as a worker's or a desk's; an item's agent has none.
	AgentName       string  `json:"agentName,omitempty"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	ProjectID       *string `json:"projectId,omitempty"`
	ProjectSlug     string  `json:"projectSlug,omitempty"`
	Code            *string `json:"code,omitempty"`
	Reason          *string `json:"reason,omitempty"`
	Since           *string `json:"since,omitempty"`
	WaitID          *string `json:"waitId,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
	// The row's store.Repository.Key and Item, for the twins.
	repository, item string
}

// CleanupDeferred is AgentCleanupDeferred.
type CleanupDeferred struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	Reason          string  `json:"reason"`
	Detail          string  `json:"detail,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// HarnessExited is AgentHarnessExited.
type HarnessExited struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	CommandID       *string `json:"commandId,omitempty"`
	Status          *string `json:"status,omitempty"`
	ExitCode        *int    `json:"exitCode,omitempty"`
	StoppedBy       *string `json:"stoppedBy,omitempty"`
	RemoteSession   *string `json:"remoteSession,omitempty"`
	RemoteArchive   *string `json:"remoteArchive,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// Nudged is AgentNudged.
type Nudged struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	NudgeCount      int32   `json:"nudgeCount"`
	Reason          string  `json:"reason"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
	// The row's store.Repository.Key and Item, for the twins.
	repository, item string
}

// Obsolete is AgentObsolete.
type Obsolete struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	Branch          string  `json:"branch,omitempty"`
	Version         *string `json:"version,omitempty"`
	CommitSha       *string `json:"commitSha,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
	// The row's store.Repository.Key and Item, for the twins.
	repository, item string
}

// Placed is AgentPlaced.
type Placed struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// Removed is AgentRemoved.
type Removed struct {
	AgentID        string  `json:"agentId"`
	WorkID         string  `json:"workId,omitempty"`
	WorkspaceID    *string `json:"workspaceId,omitempty"`
	RepositoryID   string  `json:"repositoryId,omitempty"`
	Reason         string  `json:"reason"`
	HarnessStopped bool    `json:"harnessStopped"`
	Detail         string  `json:"detail,omitempty"`
	DiscardedBy    string  `json:"discardedBy,omitempty"`
	// TokenSubject is the agent's commissioned token subject, read before the
	// removal nulls it (qits-3639): who the agent was to the platform.
	TokenSubject    string `json:"tokenSubject,omitempty"`
	RepoName        string `json:"repoName,omitempty"`
	WorkQualifiedID string `json:"workQualifiedId,omitempty"`
}

// Requeued is AgentRequeued.
type Requeued struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	Reason          string  `json:"reason"`
	Detail          string  `json:"detail,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// StartRefused is AgentStartRefused.
type StartRefused struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	Detail          string  `json:"detail,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// Started is AgentStarted.
type Started struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	CommandID       *string `json:"commandId,omitempty"`
	Launched        bool    `json:"launched"`
	Resumed         bool    `json:"resumed"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// Stopped is AgentStopped.
type Stopped struct {
	AgentID         string  `json:"agentId"`
	WorkID          string  `json:"workId,omitempty"`
	WorkspaceID     *string `json:"workspaceId,omitempty"`
	RepositoryID    string  `json:"repositoryId,omitempty"`
	By              string  `json:"by,omitempty"`
	Previous        string  `json:"previous,omitempty"`
	RepoName        string  `json:"repoName,omitempty"`
	WorkQualifiedID string  `json:"workQualifiedId,omitempty"`
}

// twinned is an event whose twins announce fills: repoName beside
// repositoryId, workQualifiedId beside workId, and the project's slug in
// place of its UUID (Java EventTwins) and in projectSlug (qits-4935).
type twinned interface {
	twin(t twinValues)
	// agent is the id of the agent it is about.
	agent() string
}

type twinValues struct {
	repoName, workQualifiedID string
	slug                      func(string) string
}

// slugOnly is ref when it is a slug, "" for the UUID of a project whose slug is not known.
func slugOnly(ref string) string {
	if uuidShaped.MatchString(ref) {
		return ""
	}
	return ref
}

func (e *ActivityChanged) twin(t twinValues) {
	e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID
	if e.ProjectID != nil {
		e.ProjectID, e.ProjectSlug = ptr(t.slug(*e.ProjectID)), slugOnly(t.slug(*e.ProjectID))
	}
}
func (e *AttentionChanged) twin(t twinValues) {
	e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID
	if e.ProjectID != nil {
		e.ProjectID, e.ProjectSlug = ptr(t.slug(*e.ProjectID)), slugOnly(t.slug(*e.ProjectID))
	}
}
func (e *CleanupDeferred) twin(t twinValues) {
	e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID
}
func (e *HarnessExited) twin(t twinValues) {
	e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID
}
func (e *Nudged) twin(t twinValues)   { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *Obsolete) twin(t twinValues) { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *Placed) twin(t twinValues)   { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *Removed) twin(t twinValues)  { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *Requeued) twin(t twinValues) { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *StartRefused) twin(t twinValues) {
	e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID
}
func (e *Started) twin(t twinValues) { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }
func (e *Stopped) twin(t twinValues) { e.RepoName, e.WorkQualifiedID = t.repoName, t.workQualifiedID }

func (e *ActivityChanged) agent() string  { return e.AgentID }
func (e *AttentionChanged) agent() string { return e.AgentID }
func (e *CleanupDeferred) agent() string  { return e.AgentID }
func (e *HarnessExited) agent() string    { return e.AgentID }
func (e *Nudged) agent() string           { return e.AgentID }
func (e *Obsolete) agent() string         { return e.AgentID }
func (e *Placed) agent() string           { return e.AgentID }
func (e *Removed) agent() string          { return e.AgentID }
func (e *Requeued) agent() string         { return e.AgentID }
func (e *StartRefused) agent() string     { return e.AgentID }
func (e *Started) agent() string          { return e.AgentID }
func (e *Stopped) agent() string          { return e.AgentID }

// announce is publish, whose failure is logged.
func (s *Service) announce(ctx context.Context, name string, at time.Time, repositoryID, workID string, payload twinned) {
	if err := s.publish(ctx, name, at, repositoryID, workID, payload); err != nil {
		s.log().Warn("an agent event was not published", "event", name, "error", err)
	}
}

// publish tells the open pages of the agent and publishes an event with its twins. A failed lookup costs the
// twin, never the event.
func (s *Service) publish(ctx context.Context, name string, at time.Time, repositoryID, workID string, payload twinned) error {
	s.Feed.AgentsChanged(payload.agent())
	payload.twin(twinValues{
		repoName:        s.twins.lookup(ctx, "repo:"+repositoryID, repositoryID, s.repositoryTwin).value,
		workQualifiedID: s.twins.lookup(ctx, "work:"+workID, workID, s.workQualifiedID).value,
		slug:            func(id string) string { return s.twins.slug(ctx, id) },
	})
	if s.Bus == nil {
		return nil
	}
	_, err := s.Bus.Publish(context.WithoutCancel(ctx), eventstream.Event{Name: name, OccurredAt: at, Payload: payload})
	return err
}

func (s *Service) repositoryTwin(ctx context.Context, id string) (twin, bool, error) {
	if s.Repositories == nil {
		return twin{}, false, nil
	}
	r, found, err := s.Repositories.Find(ctx, id)
	return twin{value: r.Name, project: r.ProjectSlug, gone: r.Gone}, found && r.Name != "", err
}

func (s *Service) workQualifiedID(ctx context.Context, id string) (twin, bool, error) {
	if s.Projects == nil {
		return twin{}, false, nil
	}
	w, found, err := s.Projects.WorkItem(ctx, id)
	return twin{value: w.QualifiedID}, found && w.QualifiedID != "", err
}

// twinTTL is how long a twin lookup is kept.
const twinTTL = 10 * time.Minute

// twin is what stands beside an id: a repository's name or an item's qualified id, "" when it is not
// known. project and gone are of a repository only: its project's slug, and that the githost has none
// with the id (lifecycle.Repository.Gone).
type twin struct {
	value, project string
	gone           bool
}

type heldTwin struct {
	twin
	until time.Time
}

type twins struct {
	s    *Service
	mu   sync.Mutex
	held map[string]heldTwin
	// slugs are the projects' slugs by id, read at slugsAt.
	slugs map[string]string
	// slugsFailedAt is when a project's slug could last not be read.
	slugsFailedAt time.Time
	// reposFailedAt is when a repository's name for an answer could last not be read.
	reposFailedAt time.Time
}

// lookup is Java EventTwins.held: the cached value, else a fresh one; a
// lookup that fails keeps what was held. What find does not find is not
// held, so a repository that is gone is asked for each time: it can be
// restored.
func (t *twins) lookup(ctx context.Context, key, id string, find func(context.Context, string) (twin, bool, error)) twin {
	if id == "" {
		return twin{}
	}
	now := t.s.now()
	t.mu.Lock()
	h, ok := t.held[key]
	t.mu.Unlock()
	if ok && now.Before(h.until) {
		return h.twin
	}
	v, found, err := find(ctx, id)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		return h.twin
	}
	if !found {
		delete(t.held, key)
		return v
	}
	t.held[key] = heldTwin{twin: v, until: now.Add(twinTTL)}
	return v
}

// repository is what an answer says of a repository, nothing when it cannot be had. A githost that fails
// is not asked again for slugsFloor, so that it does not slow every read down.
func (t *twins) repository(ctx context.Context, id string) twin {
	return t.lookup(ctx, "repo:"+id, id, func(ctx context.Context, id string) (twin, bool, error) {
		now := t.s.now()
		t.mu.Lock()
		wait := now.Before(t.reposFailedAt.Add(slugsFloor))
		t.mu.Unlock()
		if wait {
			return twin{}, false, errors.New("qits-githost failed a moment ago")
		}
		v, found, err := t.s.repositoryTwin(ctx, id)
		if err != nil && ctx.Err() == nil {
			t.mu.Lock()
			t.reposFailedAt = now
			t.mu.Unlock()
		}
		return v, found, err
	})
}

var uuidShaped = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// slugsFloor is how long a service that failed is not asked again for a name.
const slugsFloor = time.Minute

// slug is Java ProjectSlugs.logicalId: a project's slug in place of its
// UUID, the id itself when the slug cannot be had.
func (t *twins) slug(ctx context.Context, id string) string {
	if !uuidShaped.MatchString(id) || t.s.Projects == nil {
		return id
	}
	key := strings.ToLower(id)
	now := t.s.now()
	t.mu.Lock()
	known, wait := t.slugs[key], now.Before(t.slugsFailedAt.Add(slugsFloor))
	t.mu.Unlock()
	if known != "" {
		return known
	}
	if wait {
		return id
	}
	slug, err := t.s.Projects.ProjectSlug(ctx, key)
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			t.slugsFailedAt = now
			t.s.log().Warn("a project's slug could not be read; events keep naming unknown projects by id", "project", key, "error", err)
		}
		return id
	}
	if slug == "" {
		return id
	}
	t.slugs[key] = slug
	return slug
}

// ProjectSlugOrID is a project's slug in place of its UUID, for an event; the
// id itself when the slug cannot be had.
func (s *Service) ProjectSlugOrID(ctx context.Context, id string) string {
	return s.twins.slug(ctx, id)
}

// instant is Java's Instant.toString: UTC, the fraction in groups of three
// digits, none when it is zero.
func instant(t time.Time) string {
	t = t.UTC()
	ns := t.Nanosecond()
	switch {
	case ns == 0:
		return t.Format("2006-01-02T15:04:05Z")
	case ns%1_000_000 == 0:
		return t.Format("2006-01-02T15:04:05.000Z")
	case ns%1_000 == 0:
		return t.Format("2006-01-02T15:04:05.000000Z")
	}
	return t.Format("2006-01-02T15:04:05.000000000Z")
}

func instantPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	return ptr(instant(*t))
}
