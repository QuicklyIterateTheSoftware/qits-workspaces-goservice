package lifecycle

import (
	"context"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// The leases of this service as qits-system's live stream tells them (qits-5566): the states in between
// are no domain events. They go where the events go, to observe, which takes a state twice and late. The
// durable listener stays for the outcomes, and the lease reconcile finds what neither told.

const (
	// overlap is longer than two processes of this service run at once during a deploy.
	overlap = 2 * time.Minute
	// outcomeAfter is how long an outcome of the stream waits before it is applied. The durable event of it
	// comes first then, in order, and a stop has written who asked for it.
	outcomeAfter = 5 * time.Second
)

// outcomeOf tells whether the state is an outcome: a domain event of its own.
func outcomeOf(state leases.LeaseState) bool {
	return state == leases.StateExited || state == leases.StateFailed || state == leases.StateEnded
}

// followLeases applies the live stream's leases until ctx ends. While the stream is away, or qits-system
// has none yet, the events and the reconcile do it alone; the client logs that.
func (s *Service) followLeases(ctx context.Context) {
	between, outcomes := newLeaseQueue(), newLeaseQueue()
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, q := range []*leaseQueue{between, outcomes} {
		wg.Go(func() { q.run(ctx, func(l leases.Lease) { s.apply(ctx, l) }) })
	}
	told := map[string]seen{}
	err := s.Leases.FollowLeases(ctx, leases.FollowOptions{
		SlotType: leases.SlotWorkspace,
		Lease: func(l leases.Lease) {
			now := seenOf(l)
			switch {
			case outcomeOf(l.State):
				if told[l.ID] != now {
					outcomes.add(l, s.outcomeAfter)
				}
			case !s.follows(l):
				return // it may be this process's later, and is repeated then
			case told[l.ID] != now:
				between.add(l, 0)
			}
			if told[l.ID] = now; l.State == leases.StateEnded {
				delete(told, l.ID)
			}
		},
		Held: func() []string { return s.heldLeases(ctx) },
		Log:  s.log(),
	})
	if err != nil {
		s.log().Error("the leases cannot be followed live; the events and the reconcile move the workspaces", "error", err)
	}
}

// seen is what observe reads of a lease. Each connection of the stream repeats every live lease, and what
// was told already costs no transaction again.
type seen struct {
	state               leases.LeaseState
	target, detail, oom string
	exitCode            int
	oomKills            int64
}

func seenOf(l leases.Lease) seen {
	s := seen{state: l.State, target: l.TargetID, detail: l.Detail, oom: l.OOMScope, exitCode: -1, oomKills: -1}
	if l.ExitCode != nil {
		s.exitCode = *l.ExitCode
	}
	if l.OOMKills != nil {
		s.oomKills = *l.OOMKills
	}
	return s
}

// apply observes a lease as the stream told it, as onLeaseChanged does for an event.
func (s *Service) apply(ctx context.Context, l leases.Lease) {
	if s.observe(ctx, l, true) == changed {
		s.Agents.Kick()
	}
	if l.State == leases.StateEnded {
		s.mu.Lock()
		delete(s.asked, l.ID)
		s.mu.Unlock()
	}
}

// follows tells whether this process moves the row by the lease's states in between. Every process hears
// them all, unlike an event, which one of them takes. The workspace's daemon connects to one process, so
// the one that asked for the lease follows it, and another only when that one is gone. Until then the other
// one moves the row when the daemon connects to it, or by the reconcile, and waits for the daemon as well.
func (s *Service) follows(l leases.Lease) bool {
	s.mu.Lock()
	asked := s.asked[l.ID]
	s.mu.Unlock()
	alone := s.now().Add(-overlap)
	return asked || s.began.Before(alone) && l.RequestedAt.Before(alone)
}

// heldLeases are the leases at qits-system that a row names. The ad-hoc ones are kept here: qits-system
// does not know them, and would answer that they ended.
func (s *Service) heldLeases(ctx context.Context) []string {
	rows, err := s.q.ListWorkspacesWithLease(ctx)
	if err != nil {
		s.log().Warn("could not read the workspaces with a lease; the reconcile finds the leases that ended", "error", err)
		return nil
	}
	var ids []string
	for _, row := range rows {
		if !row.Adhoc {
			ids = append(ids, row.LeaseID.String())
		}
	}
	return ids
}

// leaseQueue applies leases one after another, off the stream, which must not wait for a database.
type leaseQueue struct {
	mu    sync.Mutex
	items []dueLease
	more  chan struct{}
}

type dueLease struct {
	lease leases.Lease
	at    time.Time
}

func newLeaseQueue() *leaseQueue { return &leaseQueue{more: make(chan struct{}, 1)} }

func (q *leaseQueue) add(l leases.Lease, after time.Duration) {
	q.mu.Lock()
	q.items = append(q.items, dueLease{l, time.Now().Add(after)})
	q.mu.Unlock()
	select {
	case q.more <- struct{}{}:
	default:
	}
}

func (q *leaseQueue) take() (dueLease, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return dueLease{}, false
	}
	next := q.items[0]
	q.items = q.items[1:]
	return next, true
}

func (q *leaseQueue) run(ctx context.Context, apply func(leases.Lease)) {
	for {
		next, ok := q.take()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-q.more:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next.at)):
		}
		if ctx.Err() != nil {
			return
		}
		apply(next.lease)
	}
}
