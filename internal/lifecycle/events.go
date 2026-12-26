package lifecycle

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The lifecycle events, with the Java records' names and fields. A null field
// is left out of the payload, as the Java library's canonical JSON does it.
type startedPayload struct {
	WorkspaceID  string `json:"workspaceId"`
	RepositoryID string `json:"repositoryId"`
	RepoName     string `json:"repoName,omitempty"`
}

type failedPayload struct {
	WorkspaceID  string `json:"workspaceId"`
	RepositoryID string `json:"repositoryId"`
	RuntimeError string `json:"runtimeError,omitempty"`
	RepoName     string `json:"repoName,omitempty"`
}

type stoppedPayload struct {
	WorkspaceID      string   `json:"workspaceId"`
	RepositoryID     string   `json:"repositoryId"`
	StoppedBy        string   `json:"stoppedBy,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	AffectedAgentIDs []string `json:"affectedAgentIds"`
	RepoName         string   `json:"repoName,omitempty"`
}

type removedPayload struct {
	WorkspaceID  string `json:"workspaceId"`
	RepositoryID string `json:"repositoryId"`
	Reason       string `json:"reason,omitempty"`
	RepoName     string `json:"repoName,omitempty"`
}

// RemovedNoAgentLeft is WorkspaceRemoved's reason when a slot's last agent
// went.
const RemovedNoAgentLeft = "NO_AGENT_LEFT"

// The names of the lifecycle events.
const (
	EventWorkspaceStarted = "WorkspaceStarted"
	EventWorkspaceStopped = "WorkspaceStopped"
	EventWorkspaceFailed  = "WorkspaceFailed"
	EventWorkspaceRemoved = "WorkspaceRemoved"
)

func (s *Service) announce(ctx context.Context, name string, payload any) {
	if s.Bus == nil {
		return
	}
	if _, err := s.Bus.Publish(ctx, eventstream.Event{Name: name, OccurredAt: s.now(), Payload: payload}); err != nil {
		s.log().Warn("a lifecycle event was not published", "event", name, "error", err)
	}
}

func (s *Service) announceStarted(ctx context.Context, row store.Workspace) {
	s.announce(ctx, EventWorkspaceStarted, startedPayload{WorkspaceID: strconv.FormatInt(row.ID, 10),
		RepositoryID: deref(row.RepositoryID), RepoName: s.repoName(ctx, row.Repository().Key())})
}

func (s *Service) announceFailed(ctx context.Context, row store.Workspace) {
	s.announce(ctx, EventWorkspaceFailed, failedPayload{WorkspaceID: strconv.FormatInt(row.ID, 10),
		RepositoryID: deref(row.RepositoryID), RuntimeError: deref(row.RuntimeError), RepoName: s.repoName(ctx, row.Repository().Key())})
}

// AnnounceRemoved publishes WorkspaceRemoved: the agent machinery
// (qits-3344) calls it once it removed an empty slot. repositoryID is the repository's
// store.Repository.Key.
func (s *Service) AnnounceRemoved(ctx context.Context, rowID int64, repositoryID, why string) {
	s.announce(ctx, EventWorkspaceRemoved, removedPayload{WorkspaceID: strconv.FormatInt(rowID, 10),
		RepositoryID: store.RepositoryID(repositoryID), Reason: why, RepoName: s.repoName(ctx, repositoryID)})
}

// heldName is a repository name looked up for an event, kept nameTTL.
type heldName struct {
	name  string
	until time.Time
}

const nameTTL = 10 * time.Minute

// repoName is Java EventTwins' repoName: the repository's name, from
// qits-projects, kept ten minutes; "" when it cannot be had. A failed
// lookup costs the twin, never the event.
func (s *Service) repoName(ctx context.Context, repositoryID string) string {
	if repositoryID == "" || s.Repositories == nil {
		return ""
	}
	now := s.now()
	s.mu.Lock()
	held, ok := s.names[repositoryID]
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
		delete(s.names, repositoryID)
		return ""
	}
	s.names[repositoryID] = heldName{name: repo.Name, until: now.Add(nameTTL)}
	return repo.Name
}

// --- the daemon's provision -----------------------------------------------------------------

// provisionSlot is an expected daemon report for one row: its connect and
// its self-provision result, kept from before the lease is asked for, so a
// daemon that reports at once is not missed (qits-1600).
type provisionSlot struct {
	once      sync.Once
	connected chan struct{}
	result    chan provisionResult
}

type provisionResult struct {
	ok      bool
	message string
}

func newProvisionSlot() *provisionSlot {
	return &provisionSlot{connected: make(chan struct{}), result: make(chan provisionResult, 1)}
}

func (s *Service) expectProvision(rowID int64) *provisionSlot {
	slot := newProvisionSlot()
	s.mu.Lock()
	s.provisions[rowID] = slot
	s.mu.Unlock()
	return slot
}

func (s *Service) forgetProvisionSlot(rowID int64, slot *provisionSlot) {
	s.mu.Lock()
	if s.provisions[rowID] == slot {
		delete(s.provisions, rowID)
	}
	s.mu.Unlock()
}

func (s *Service) forgetProvision(rowID int64) {
	s.mu.Lock()
	delete(s.provisions, rowID)
	s.mu.Unlock()
}

// awaitProvision waits for row rowID's daemon to connect within the connect
// timeout and report its self-provision within the provision timeout. It
// answers "" on success, else the runtime error.
func (s *Service) awaitProvision(ctx context.Context, rowID int64) string {
	s.mu.Lock()
	slot := s.provisions[rowID]
	if slot == nil {
		slot = newProvisionSlot()
		s.provisions[rowID] = slot
	}
	s.mu.Unlock()
	defer s.forgetProvisionSlot(rowID, slot)
	connect, total := s.Settings.ProvisionConnectTimeout, s.Settings.ProvisionTimeout
	if row, err := s.q.GetWorkspace(ctx, rowID); err == nil && row.Adhoc && s.Settings.AdhocConnectTimeout > 0 {
		connect = s.Settings.AdhocConnectTimeout
	}
	if s.Registry.Connected(rowID) {
		slot.once.Do(func() { close(slot.connected) })
	}
	select {
	case <-ctx.Done():
		return "the service stopped"
	case <-slot.connected:
	case r := <-slot.result:
		return provisionError(r)
	case <-time.After(connect):
		return fmt.Sprintf("no workspace-daemon dialed home within %dms", connect.Milliseconds())
	}
	select {
	case <-ctx.Done():
		return "the service stopped"
	case r := <-slot.result:
		return provisionError(r)
	case <-time.After(total):
		return fmt.Sprintf("workspace-daemon self-provision failed: no result within %dms", total.Milliseconds())
	}
}

func provisionError(r provisionResult) string {
	if r.ok {
		return ""
	}
	return "workspace-daemon self-provision failed: " + r.message
}

// DaemonConnected says row rowID's daemon dialed home.
func (s *Service) DaemonConnected(rowID int64) {
	s.mu.Lock()
	slot := s.provisions[rowID]
	delete(s.leaselessSince, rowID)
	s.mu.Unlock()
	if slot != nil {
		slot.once.Do(func() { close(slot.connected) })
	}
}

// DaemonDisconnected says row rowID's daemon went.
func (s *Service) DaemonDisconnected(int64) {}

// ProvisionLine narrates one line of the daemon's self-provision in the
// start's clone segment.
func (s *Service) ProvisionLine(rowID int64, line string) {
	s.mu.Lock()
	p := s.starts[rowID]
	s.mu.Unlock()
	if p != nil {
		p.AppendLine(segClone, line)
	}
}

// Provisioned is the daemon's self-provision result.
func (s *Service) Provisioned(rowID int64, ok bool, message string) {
	s.mu.Lock()
	slot := s.provisions[rowID]
	s.mu.Unlock()
	if slot == nil {
		return
	}
	select {
	case slot.result <- provisionResult{ok: ok, message: message}:
	default:
	}
}

var _ DaemonEvents = (*Service)(nil)
