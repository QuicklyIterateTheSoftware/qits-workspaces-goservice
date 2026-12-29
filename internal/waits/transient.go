package waits

import (
	"context"
	"sync"
	"time"
)

// defaultTransientGrace is how long a periodic database read/sweep failure
// logs at INFO (covering neighbour/database restarts) before escalating once
// per outage to an actionable WARN (qits-5517).
const defaultTransientGrace = 90 * time.Second

const (
	transientSweep       = "sweep"
	transientUnannounced = "unannounced"
	transientDueLookups  = "due-lookups"
)

type transientTracker struct {
	mu      sync.Mutex
	entries map[string]transientFailure
}

type transientFailure struct {
	since  time.Time
	warned bool
}

func (t *transientTracker) fail(key string, now time.Time, grace time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[string]transientFailure{}
	}
	f, ok := t.entries[key]
	if !ok {
		t.entries[key] = transientFailure{since: now}
		return false
	}
	if !f.warned && now.Sub(f.since) >= grace {
		f.warned = true
		t.entries[key] = f
		return true
	}
	return false
}

func (t *transientTracker) ok(key string) {
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

func (s *Service) transientGrace() time.Duration {
	if s.TransientGrace > 0 {
		return s.TransientGrace
	}
	return defaultTransientGrace
}

// logTransient logs a periodic sweep/read failure at INFO during shutdown or
// within transientGrace, and once per outage at WARN with actionable text once
// failures persist for at least transientGrace.
func (s *Service) logTransient(ctx context.Context, key, infoMsg, warnMsg string, args ...any) {
	if ctx.Err() != nil {
		s.log().Info(infoMsg, args...)
		return
	}
	if s.transient.fail(key, s.now(), s.transientGrace()) {
		s.log().Warn(warnMsg, args...)
		return
	}
	s.log().Info(infoMsg, args...)
}
