package projectmemory

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// Topic is the topic of a daemon's WorkspaceChanged frame that says its memory files changed and are now
// still. The event streams do not know it, so no browser hears it (internal/events).
const Topic = "memory"

// syncTimeout bounds one sync: before an agent's start, and after a nudge. A start may wait for the sync
// of a nudge, so that one has no more time.
const syncTimeout = 30 * time.Second

// endTimeout bounds the sync before a workspace's container ends on purpose.
const endTimeout = 10 * time.Second

// BeforeEnd syncs a workspace whose container is about to end: its daemon says that files changed only
// once they were still for a while, so the last change would stay on the machine. It is an attempt: the
// files are on the volume, and the next sync there takes them.
func (s *Service) BeforeEnd(ctx context.Context, workspaceID int64) {
	bounded, cancel := context.WithTimeout(ctx, endTimeout)
	defer cancel()
	if err := s.Sync(bounded, workspaceID); err != nil && ctx.Err() == nil && !errors.Is(err, daemonhost.ErrNoTunnel) {
		s.log().Warn("could not sync a workspace's memory files before its container ends", "workspace", workspaceID, "error", err)
	}
}

// Nudges syncs a workspace when its daemon says that its memory files changed. It is a
// daemonhost.Listener; the syncs run in Run, one at a time, never on the socket's goroutine. Any number
// of nudges of one workspace that wait are one sync.
type Nudges struct {
	service *Service
	wake    chan struct{}

	mu      sync.Mutex
	pending map[int64]struct{}
}

// Nudges returns the listener of s.
func (s *Service) Nudges() *Nudges {
	return &Nudges{service: s, wake: make(chan struct{}, 1), pending: map[int64]struct{}{}}
}

// DaemonConnected is nothing: the sync before an agent's start is the first.
func (n *Nudges) DaemonConnected(daemonhost.Info) {}

// DaemonDisconnected is nothing: a sync that still waits finds no daemon.
func (n *Nudges) DaemonDisconnected(int64) {}

// DaemonFrame notes the workspace whose socket the frame came on.
func (n *Nudges) DaemonFrame(workspaceID int64, m daemonproto.Message) {
	c, ok := m.(daemonproto.WorkspaceChanged)
	if !ok || !strings.EqualFold(daemonproto.V(c.Topic), Topic) {
		return
	}
	n.mu.Lock()
	n.pending[workspaceID] = struct{}{}
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Run syncs the nudged workspaces until ctx ends.
func (n *Nudges) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		}
		for id, ok := n.next(); ok && ctx.Err() == nil; id, ok = n.next() {
			n.one(ctx, id)
		}
	}
}

func (n *Nudges) next() (int64, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for id := range n.pending {
		delete(n.pending, id) // before its sync: a nudge from now on asks for another
		return id, true
	}
	return 0, false
}

func (n *Nudges) one(ctx context.Context, workspaceID int64) {
	bounded, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	err := n.service.Sync(bounded, workspaceID)
	switch {
	case err == nil || ctx.Err() != nil:
	case errors.Is(err, daemonhost.ErrNoTunnel):
		n.service.log().Debug("a workspace's daemon went before its memory files were synced", "workspace", workspaceID)
	default:
		n.service.log().Warn("could not sync a workspace's changed memory files; a later sync does", "workspace", workspaceID, "error", err)
	}
}

var _ daemonhost.Listener = (*Nudges)(nil)
