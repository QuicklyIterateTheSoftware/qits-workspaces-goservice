package lifecycle

import "time"

// SetClock sets the service's clock, for the sweeps' ages.
func SetClock(s *Service, now func() time.Time) { s.setClock(now) }

// SetPause sets the wait between two reads of an ending lease.
func SetPause(s *Service, d time.Duration) { s.pause = d }

// ComposeSpec is composeSpec, for the spec test.
var ComposeSpec = composeSpec

// WorkspaceClaim is workspaceClaim.
var WorkspaceClaim = workspaceClaim

// NewPlane is newPlane.
func NewPlane(domain string) error { _, err := newPlane(domain); return err }

// JavaDuration is javaDuration.
var JavaDuration = javaDuration

// WorkspaceRow is the row composeSpec reads.
type WorkspaceRow = workspaceRow

// Plane is a plane on domain.
func Plane(domain string) plane { return plane{domain: domain} }

// CleanupAnswerOf is cleanupAnswerOf.
var CleanupAnswerOf = cleanupAnswerOf
