package agents

import (
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// IsStarted tells whether the scheduler holds the agent as started.
func (s *Service) IsStarted(id uuid.UUID) bool { return s.isStarted(id) }

// Forget is what a new daemon connection does to an agent: it is no longer held as started.
func (s *Service) Forget(id uuid.UUID) { s.forget(id) }

// AwaitStandingPass waits for the end of the standing pass under way.
func (s *Service) AwaitStandingPass() {
	s.standingLock.Lock()
	defer s.standingLock.Unlock()
}

// ShortenForcedLook has an end by force give up after look, until the test is over.
func ShortenForcedLook(cleanup func(func()), look time.Duration) {
	was := forcedLook
	forcedLook = look
	cleanup(func() { forcedLook = was })
}

// IdleSince has the agent's last IDLE frame come at at.
func (s *Service) IdleSince(a store.AgentWorktree, at time.Time) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	e := s.activity.byAgent[keyOf(a)]
	e.idleAt = at
	s.activity.byAgent[keyOf(a)] = e
}

// FreeSince has the agent have stopped working at at.
func (s *Service) FreeSince(a store.AgentWorktree, at time.Time) {
	s.activity.mu.Lock()
	defer s.activity.mu.Unlock()
	e := s.activity.byAgent[keyOf(a)]
	e.freeAt = at
	s.activity.byAgent[keyOf(a)] = e
}
