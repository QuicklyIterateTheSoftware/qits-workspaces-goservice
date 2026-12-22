package agents

import "github.com/google/uuid"

// IsStarted tells whether the scheduler holds the agent as started.
func (s *Service) IsStarted(id uuid.UUID) bool { return s.isStarted(id) }

// Forget is what a new daemon connection does to an agent: it is no longer held as started.
func (s *Service) Forget(id uuid.UUID) { s.forget(id) }
