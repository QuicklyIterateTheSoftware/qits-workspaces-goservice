package agents

import "github.com/google/uuid"

// IsStarted tells whether the scheduler holds the agent as started.
func (s *Service) IsStarted(id uuid.UUID) bool { return s.isStarted(id) }
