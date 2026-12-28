package agents

import (
	"time"

	"github.com/google/uuid"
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
