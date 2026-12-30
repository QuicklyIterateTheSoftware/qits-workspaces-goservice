package lifecycle

import (
	"context"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
)

// SetClock sets the service's clock, for the sweeps' ages.
func SetClock(s *Service, now func() time.Time) { s.setClock(now) }

// CleanCommand is the command that cleans up what ended, below root instead of /srv/qits/workspaces.
func CleanCommand(root string, args ...string) []string {
	return append([]string{"bash", "-c", strings.ReplaceAll(cleanScript, workspacefill.Workspaces, root), "qits-workspace-clean"}, args...)
}

// SetAnswerWithin sets how long the caller of a start on a node waits for its outcome.
func SetAnswerWithin(s *Service, d time.Duration) { s.answerWithin = d }

// SetOutcomeAfter sets how long an outcome of the live stream waits for its event.
func SetOutcomeAfter(s *Service, d time.Duration) { s.outcomeAfter = d }

// FollowLeases follows the leases live until ctx ends, as Run does.
func FollowLeases(ctx context.Context, s *Service) { s.followLeases(ctx) }

// Overlap is how long two processes may run at once.
const Overlap = overlap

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

// Kept counts what is kept in memory of the rows' daemons: the slots a provision is waited for in, the
// waits, and the rows whose daemon is late.
func Kept(s *Service) (slots, waits, late int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.provisions), len(s.awaiting), len(s.late)
}

// SetPullWithin sets how long a node may take for the image of a renewal or a recreate.
func SetPullWithin(s *Service, d time.Duration) { s.pullWithin = d }

// ForgetNodeNames is what a process of before the table node_name leaves to the next one.
func ForgetNodeNames(ctx context.Context, s *Service) error {
	s.mu.Lock()
	s.nodeNames = nil
	s.mu.Unlock()
	_, err := s.DB.Exec(ctx, "delete from node_name")
	return err
}
