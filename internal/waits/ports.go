package waits

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What the waits need of the rest of the service and of other services. Each
// is a port, so a test fakes it and main wires it; a nil one is absent, as an
// unresolvable Instance<> is in Java.

// Agents is the agent machinery (qits-3344): the scheduler that says an
// agent's pending_text, and its attention. A close of an agent's wait stores
// the turn on the agent row in the closing transaction (Java AgentWaits.wake)
// and then calls Kick; it never talks to the daemon itself.
type Agents interface {
	// Kick asks the scheduler for a pass soon (Java AgentService.kick).
	Kick()
	// Reevaluate evaluates the agents' attention again (Java
	// AgentAttentions.reevaluate). It never fails the caller.
	Reevaluate(ctx context.Context, agentIDs []uuid.UUID)
	// UnheardLabel is the message of the platform that the waiting agent has not
	// heard, as a label beside its waits' (qits-4749); "" when there is none.
	UnheardLabel(a store.AgentWorktree) string
}

// Waiting is the agent-waiting report of a work item to qits-projects
// (POST /projects/api/work/{id}/agent-waiting), the Java body.
type Waiting struct {
	Waiting   bool    `json:"waiting"`
	Cause     string  `json:"cause"`
	SessionID *string `json:"sessionId"`
	At        int64   `json:"at"`
	WaitingOn *string `json:"waitingOn,omitempty"`
}

// Reporter relays a work item's waiting state (Java AgentWaitingReporter).
type Reporter interface {
	ReportWaiting(ctx context.Context, workID string, w Waiting) error
}

// WorkItem is what a project agent's wait reads of its item.
type WorkItem struct {
	// ID is the item's UUID, "" when qits-projects does not say it (qits-4935).
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	Archetype   string `json:"archetype"`
	ProjectID   string `json:"projectId"`
	// ProjectSlug is "" when the answer names the project by its UUID alone.
	ProjectSlug string `json:"projectSlug"`
}

// WorkItems finds a work item by its uuid or qualified id (Java
// WorkItemLookup); found = false for one qits-projects does not know.
type WorkItems interface {
	FindWorkItem(ctx context.Context, ref string) (WorkItem, bool, error)
}

// Lifecycles are the statuses each archetype of work walks, by its name.
type Lifecycles interface {
	Lifecycles(ctx context.Context) (map[string][]string, error)
}

// Twins name an event's ids for people (Java EventTwins): the work item's
// qualified id and the project's slug; "" when it cannot be had.
type Twins interface {
	WorkQualifiedID(ctx context.Context, workID string) string
	ProjectSlug(ctx context.Context, projectID string) string
}

// Resolved is what a subject's lookup found (Java WaitSubjectResolver.Resolved).
type Resolved struct {
	SubjectID          string
	SubjectQualifiedID string
	// ProjectSlug is the subject's project; "" when it is not known, and for a branch, whose Branch says it.
	ProjectSlug string
	State       string
	StateAt     *time.Time
	ExpectedBy  *time.Time
	Detail      string
	Branch      *Branch
}

// Branch is a branch's deliveries: in every project, or in the one asked for.
type Branch struct {
	Everywhere string
	Deliveries []Delivery
}

// Delivery is one repository's last delivery step.
type Delivery struct {
	// Repository is its name, or its id when it had none at the time.
	Repository string
	// ProjectSlug is "" when qits-release does not know it.
	ProjectSlug string
	Step        string
	QualifiedID string
	RunID       string
	ChangedAt   *time.Time
	// repoID is the id the wait names this repository by, "" when the row is not known to be its
	// (knowRepositories); no answer carries it.
	repoID string
}

// ErrNotFound marks a lookup whose provider names the subject as missing: the
// one failure that breaks a wait. Wrap it; the message is the sentence stored.
var ErrNotFound = errors.New("no such subject")

// Resolver looks a wait's subject up (Java WaitSubjectResolver): nil, nil when
// it does not look that kind up; an error whose message is one sentence for
// subject_error, wrapping ErrNotFound when the provider names the subject as missing.
// The subject may be of any project, not only the holder's (qits-5074).
type Resolver interface {
	Resolve(ctx context.Context, kind, ref string) (*Resolved, error)
	// ResolveBranch looks a branch up in one project, by its slug: everywhere is then that project's.
	ResolveBranch(ctx context.Context, branch, project string) (*Resolved, error)
}

// Frame is an event read back from the log.
type Frame struct {
	ID         string
	Name       string
	OccurredAt *time.Time
	Payload    string
}

// RecentEvents reads the log back (Java RecentEvents): the events of name
// that occurred at or after since, oldest first.
type RecentEvents interface {
	Since(ctx context.Context, name string, since time.Time) ([]Frame, error)
}

// notFoundError is a lookup whose provider names the subject as missing.
type notFoundError struct{ msg string }

func (e *notFoundError) Error() string { return e.msg }
func (e *notFoundError) Unwrap() error { return ErrNotFound }

// NotFound is such a lookup with its sentence.
func NotFound(msg string) error { return &notFoundError{msg} }
