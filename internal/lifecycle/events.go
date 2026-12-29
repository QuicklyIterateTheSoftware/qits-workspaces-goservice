package lifecycle

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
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

// agentsOfRowChanged tells the open pages that the live agents of a row
// changed with it.
func (s *Service) agentsOfRowChanged(ctx context.Context, rowID int64) {
	ids, err := s.LiveAgentIDs(ctx, rowID)
	if err != nil {
		s.log().Warn("the open pages were not told of a workspace's agents", "workspace", rowID, "error", err)
	}
	s.Feed.AgentsChanged(ids...)
}

func (s *Service) announceStarted(ctx context.Context, row store.Workspace) {
	s.agentsOfRowChanged(ctx, row.ID)
	s.announce(ctx, EventWorkspaceStarted, startedPayload{WorkspaceID: strconv.FormatInt(row.ID, 10),
		RepositoryID: deref(row.RepositoryID), RepoName: s.repoName(ctx, row.Repository().Key())})
}

func (s *Service) announceFailed(ctx context.Context, row store.Workspace) {
	s.agentsOfRowChanged(ctx, row.ID)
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
	// gone is closed once the slot is not the row's any more: nothing is said to it from then on.
	gone chan struct{}
	// failed: the daemon said its checkout failed. Of the wait's goroutine alone.
	failed bool
	// started: a start of this process made the slot. Under s.mu.
	started bool
	// waited: a wait for the daemon has the slot. Under s.mu.
	waited bool
}

type provisionResult struct {
	ok      bool
	message string
}

func newProvisionSlot() *provisionSlot {
	return &provisionSlot{connected: make(chan struct{}), result: make(chan provisionResult, 1), gone: make(chan struct{})}
}

func (s *Service) expectProvision(rowID int64) *provisionSlot {
	slot := newProvisionSlot()
	slot.started = true
	s.mu.Lock()
	s.dropSlot(rowID, s.provisions[rowID])
	s.provisions[rowID] = slot
	s.mu.Unlock()
	return slot
}

// dropSlot takes slot off the row, if it is the row's, and ends a wait on it (qits-5438): a stop would
// else leave the wait, and with it the next start, for as long as a provision may take. s.mu is held.
func (s *Service) dropSlot(rowID int64, slot *provisionSlot) {
	if slot != nil && s.provisions[rowID] == slot {
		delete(s.provisions, rowID)
		close(slot.gone)
	}
}

func (s *Service) forgetProvisionSlot(rowID int64, slot *provisionSlot) {
	s.mu.Lock()
	s.dropSlot(rowID, slot)
	s.mu.Unlock()
}

func (s *Service) forgetProvision(rowID int64) {
	s.mu.Lock()
	s.dropSlot(rowID, s.provisions[rowID])
	s.mu.Unlock()
}

// slotForgotten is awaitProvision's answer when the row's slot went while it waited.
const slotForgotten = "the provision is not waited for any more"

// awaitProvision waits for row rowID's daemon to connect within the connect
// timeout, or after a lease another process asked for until the overlap is over, and report its self-provision within the provision timeout. It
// answers "" on success, else the runtime error, and the slot, which stays the
// row's until endWait: a daemon may connect before the error is written.
func (s *Service) awaitProvision(ctx context.Context, rowID int64) (*provisionSlot, string) {
	s.mu.Lock()
	slot := s.provisions[rowID]
	if slot == nil {
		slot = newProvisionSlot()
		s.provisions[rowID] = slot
	}
	slot.waited = true
	started := slot.started
	s.mu.Unlock()
	connect, total := s.Settings.ProvisionConnectTimeout, s.Settings.ProvisionTimeout
	if row, err := s.q.GetWorkspace(ctx, rowID); err == nil {
		if row.Adhoc && s.Settings.AdhocConnectTimeout > 0 {
			connect = s.Settings.AdhocConnectTimeout
		}
		if row.LeaseID != nil && !started {
			// The process that asked for the lease may live yet, with the daemon connected to it. One of a
			// release before qits-5566 does not write that down (daemon_connected_at).
			connect = max(connect, s.began.Add(overlap).Sub(s.now()))
		}
	}
	if s.Registry.Connected(rowID) {
		slot.once.Do(func() { close(slot.connected) })
	}
	select {
	case <-ctx.Done():
		return slot, "the service stopped"
	case <-slot.gone:
		return slot, slotForgotten
	case <-slot.connected:
	case r := <-slot.result:
		slot.failed = !r.ok
		return slot, provisionError(r)
	case <-time.After(connect):
		return slot, noDaemonWithin(connect)
	}
	select {
	case <-ctx.Done():
		return slot, "the service stopped"
	case <-slot.gone:
		return slot, slotForgotten
	case r := <-slot.result:
		slot.failed = !r.ok
		return slot, provisionError(r)
	case <-time.After(total):
		return slot, fmt.Sprintf("workspace-daemon self-provision failed: no result within %dms", total.Milliseconds())
	}
}

func provisionError(r provisionResult) string {
	if r.ok {
		return ""
	}
	return "workspace-daemon self-provision failed: " + r.message
}

// repeatsResultSince is the first daemon release that says its result again on every connection (qits-5490).
const repeatsResultSince = "2026.1227.100225"

// DaemonConnected says row rowID's daemon dialed home; version is what its hello said. When nothing
// waits for it, its start may have given up (qits-5438), or be another process's (qits-5492): the slot is
// there at once, for the result that may follow. takeOver, off the socket's goroutine, does the rest.
func (s *Service) DaemonConnected(rowID int64, version string) {
	s.mu.Lock()
	slot := s.provisions[rowID]
	by := connection{expected: slot != nil, tooOld: !daemonhost.ReleasedSince(version, repeatsResultSince)}
	if slot == nil {
		slot = newProvisionSlot()
		s.provisions[rowID] = slot
	}
	slot.once.Do(func() { close(slot.connected) }) // under the lock: endWait reads it
	delete(s.leaselessSince, rowID)
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.takeOver(s.background(), rowID, slot, by)
	}()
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
	if slot != nil {
		slot.say(provisionResult{ok: ok, message: message})
	}
}

// say hands the wait on the slot a result; the first one counts.
func (p *provisionSlot) say(r provisionResult) {
	select {
	case p.result <- r:
	default:
	}
}

var _ DaemonEvents = (*Service)(nil)
