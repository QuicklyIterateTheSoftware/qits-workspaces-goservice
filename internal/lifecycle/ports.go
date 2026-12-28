// Package lifecycle is a workspace's life on an execution target
// (qits-3341): a slot row asks qits-system for a WORKSPACE lease, follows the
// lease through QUEUED, PROVISIONING, RUNNING, STOPPED and FAILED, and gives it
// back on stop, delete, recreate and discard. It is the TARGET path of the
// Java service's WorkspaceService, TargetLeaseStates, TargetLeaseEvents,
// TargetLoginEvents, StaleResolverRefresh and CommissionReconciler. The DIRECT
// path is not ported (owner ruling 2026-12-07).
//
// The service talks to qits-system, qits-idp, qits-projects and the daemon
// connections only through the interfaces in this file, so tests use fakes.
package lifecycle

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Leases is the part of qits-system's lease client the lifecycle uses.
// *leases.Client is one.
type Leases interface {
	CreateLease(ctx context.Context, req leases.CreateLease) (leases.Lease, error)
	ListLeases(ctx context.Context, f leases.ListFilter) ([]leases.Lease, error)
	GetLease(ctx context.Context, id string) (leases.Lease, bool, error)
	EndLease(ctx context.Context, id, reason string) (leases.Lease, bool, error)
	RefreshLease(ctx context.Context, id string) (leases.Lease, error)
	FollowLeases(ctx context.Context, opts leases.FollowOptions) error
	PurgeWorkVolume(ctx context.Context, workKey string) (leases.WorkVolume, bool, error)
	ListTargets(ctx context.Context) ([]leases.Target, error)
}

// Repository is a repository row as the githost answers it.
type Repository struct {
	ID   string
	Name string
	// ProjectSlug is "" when the githost does not know it.
	ProjectSlug string
	MainBranch  string
	// Gone: the githost said, by its code, that it has no repository with this UUID. Only Find says it,
	// beside found = false. Without it a repository that was not found may still be there: another 404,
	// or a name, which may only have changed.
	Gone bool
}

// RepositoryWithProject is a repository with the UUID of its project, by which
// a token's project claim, a lease and a workspace name the project. Only
// Repositories.FindWithProject gives it.
type RepositoryWithProject struct {
	Repository
	// ProjectID is "" when the githost holds no slug for the project, or
	// qits-projects lists none with it.
	ProjectID string
}

// Ref is how a row names the repository (qits-4935).
func (r Repository) Ref() store.Repository {
	return store.Repository{RepositoryID: r.ID, RepositoryProject: r.ProjectSlug, RepositoryName: r.Name}
}

// Repositories looks repositories up at the githost. Find takes a
// store.Repository's Key, the repository's UUID or <project>/<name>. It answers
// found = false for an unknown one, and an error when the githost did not
// answer. *RepositoryClient is one.
//
// FindWithProject is Find with the project's UUID, which only qits-projects
// knows: it answers an error too when that cannot be told now. It is for the
// caller that needs the UUID; every other uses Find, which works while
// qits-projects is away (qits-4950).
type Repositories interface {
	Find(ctx context.Context, key string) (Repository, bool, error)
	FindWithProject(ctx context.Context, key string) (RepositoryWithProject, bool, error)
}

// Token is a workspace token qits-idp minted for one lease's container.
type Token struct {
	ID      string
	Value   string
	Subject string
}

// TokenView is a token as qits-idp lists it.
type TokenView struct {
	TokenID     string     `json:"tokenId"`
	Subject     string     `json:"subject"`
	ContextKind string     `json:"contextKind"`
	ContextID   string     `json:"contextId"`
	CreatedAt   *time.Time `json:"createdAt"`
}

// Tokens mints and deletes workspace tokens at qits-idp. *TokenClient is one.
type Tokens interface {
	// Commission mints the token of row rowID's next container, claiming
	// projectID and workspace where they are not empty.
	Commission(ctx context.Context, rowID int64, projectID, workspace string) (Token, error)
	// CommissionImagePull mints a token to pull images with, for the containers that reference names. It
	// has no role, no claim and no Git ref, but is a valid token: it reads all of the registry and opens
	// whatever else takes any caller, as the toggles and the egress proxy do. It ends by itself after
	// imagePullLife.
	CommissionImagePull(ctx context.Context, reference string) (Token, error)
	// Delete deletes a token. An unknown token is no failure; any other
	// failure is logged, and the commission reconcile deletes it later.
	Delete(ctx context.Context, tokenID string)
	// List lists the tokens this service minted.
	List(ctx context.Context) ([]TokenView, error)
}

// DaemonInfo is what the daemon registry knows of a connected
// workspace-daemon.
type DaemonInfo struct {
	RowID       int64
	ConnectedAt time.Time
	Version     string
	BuildTime   *time.Time
	// Activity is the agents' activity rollup the daemon reports, nil when
	// unknown.
	Activity *string
}

// Registry is what the lifecycle reads of the workspace-daemon connections.
// DaemonWire (UseDaemons) is it over daemonhost; NoDaemons stands in without one.
type Registry interface {
	// Connected tells whether row rowID's daemon holds a live socket.
	Connected(rowID int64) bool
	// Info is the connected daemon of row rowID.
	Info(rowID int64) (DaemonInfo, bool)
	// All are every connected daemon.
	All() []DaemonInfo
	// Drop closes row rowID's daemon socket, when one is open.
	Drop(rowID int64)
}

// DaemonEvents is what the registry tells the lifecycle. *Service is one:
// the registry calls it as daemons connect, report their self-provision and
// go.
type DaemonEvents interface {
	// DaemonConnected runs once the daemon's hello was read; version is its release as the hello said.
	DaemonConnected(rowID int64, version string)
	DaemonDisconnected(rowID int64)
	// ProvisionLine is one line of the daemon's self-provision output.
	ProvisionLine(rowID int64, line string)
	// Provisioned is the daemon's self-provision result.
	Provisioned(rowID int64, ok bool, message string)
}

// CleanupCheck is a daemon's answer about one agent's worktrees.
type CleanupCheck struct {
	Clean bool
	Busy  bool
	// Whole: the check is for all of the workspace, as asked. A daemon from before qits-5499 checks only the agent's
	// worktrees and never says it.
	Whole    bool
	Dirty    []string
	Unpushed []Unpushed
}

// Unpushed is a branch with commits the git host does not have.
type Unpushed struct {
	Repository string
	Branch     string // "" on a detached HEAD
	Commits    int
}

// CleanupAnswer is what asking a daemon about an agent gave.
type CleanupAnswer struct {
	// Found is true when the daemon answered for the agent.
	Found bool
	// UnknownAgent is true when the daemon does not know the agent: it holds
	// no worktree of it.
	UnknownAgent bool
	// Detail says why the daemon could not be asked.
	Detail string
	Check  CleanupCheck
}

// AgentDaemons asks a workspace's daemon about an agent's worktrees. The
// DaemonWire asks through the daemon's tunnel; NoDaemons, without one, reads
// every agent as not checkable.
type AgentDaemons interface {
	// CleanupCheck with whole true is also for the base clones and every other agent directory, as all of the workspace
	// is deleted; with false it leaves the base clones out, as they stay.
	CleanupCheck(ctx context.Context, rowID int64, agentID string, whole bool) CleanupAnswer
}

// Agents is what the lifecycle tells the agent machinery (qits-3344). Until
// it is wired, NoAgents stands in.
type Agents interface {
	// Kick asks the agent scheduler for a pass: a lease moved.
	Kick()
	// ContainerStopped says a live slot's container stopped: its RUNNING
	// agents stay RUNNING until a turn restarts it. The lifecycle announces WorkspaceStopped itself.
	ContainerStopped(ctx context.Context, rowID int64, repositoryID, by, reason string)
	// StopAsked says somebody stopped a slot that was STOPPED already, such as one whose start waits: no
	// container stopped, and nothing else is announced.
	StopAsked(ctx context.Context, rowID int64, by string)
	// Deliver hands text to an agent as a turn (the OOM notice).
	Deliver(ctx context.Context, agentID, text string)
	// LoginsChanged says a target's harness sign-in changed: agents'
	// attention is evaluated again.
	LoginsChanged()
	// Unqueued says a start ended other than by a launch.
	Unqueued(rowID int64, message string)
	// Working says what keeps an agent busy whose daemon says that it is.
	Working(agent store.AgentWorktree) Work
}

// Work is what keeps an agent busy. Its String completes "agent X ...".
type Work int

const (
	// WorkUnknown: it is busy, and this service has not heard with what.
	WorkUnknown Work = iota
	// WorkTurn: it is in a turn.
	WorkTurn
	// WorkBackground: its turn is over, and work it started runs on.
	WorkBackground
)

func (w Work) String() string {
	switch w {
	case WorkTurn:
		return "is in a turn"
	case WorkBackground:
		return "has background work running (a subagent, a monitor or a background shell)"
	}
	return "is busy (a turn or background work)"
}

// NoDaemons is the Registry and AgentDaemons before the daemon socket is
// wired: no daemon is ever connected.
type NoDaemons struct{}

func (NoDaemons) Connected(int64) bool          { return false }
func (NoDaemons) Info(int64) (DaemonInfo, bool) { return DaemonInfo{}, false }
func (NoDaemons) All() []DaemonInfo             { return nil }
func (NoDaemons) Drop(int64)                    {}
func (NoDaemons) CleanupCheck(context.Context, int64, string, bool) CleanupAnswer {
	return CleanupAnswer{Detail: "the daemon is not connected"}
}

// NoAgents is Agents before the agent machinery is wired: it does nothing.
type NoAgents struct{}

func (NoAgents) Kick()                                                           {}
func (NoAgents) ContainerStopped(context.Context, int64, string, string, string) {}
func (NoAgents) StopAsked(context.Context, int64, string)                        {}
func (NoAgents) Deliver(context.Context, string, string)                         {}
func (NoAgents) LoginsChanged()                                                  {}
func (NoAgents) Unqueued(int64, string)                                          {}
func (NoAgents) Working(store.AgentWorktree) Work                                { return WorkUnknown }
