// Package store is the service's database access: SQL in queries/, compiled to Go by sqlc on
// pgx. The generated files are committed; run `sqlc generate` after changing a query or a
// migration.
//
// The values below are the closed sets the schema's checks admit, as the Java service's enums
// name them.
package store

// Workspace status (workspace.status).
const (
	WorkspaceActive     = "ACTIVE"
	WorkspaceIntegrated = "INTEGRATED"
	WorkspaceAbandoned  = "ABANDONED"
)

// Workspace runtime status (workspace.runtime_status). The API also answers UNAVAILABLE, which is
// computed on read and never stored.
const (
	RuntimeRunning      = "RUNNING"
	RuntimeStopped      = "STOPPED"
	RuntimeProvisioning = "PROVISIONING"
	RuntimeFailed       = "FAILED"
	RuntimeQueued       = "QUEUED"
	RuntimeUnavailable  = "UNAVAILABLE"
)

// Workspace event type (workspace_event.type).
const (
	EventCreated           = "CREATED"
	EventMerged            = "MERGED"
	EventUpdatedFromParent = "UPDATED_FROM_PARENT"
	EventIntegrated        = "INTEGRATED"
	EventAbandoned         = "ABANDONED"
)

// Placement is the one value the API still answers for workspace.placement, which this schema
// does not store: DIRECT is not ported (owner ruling 2026-12-07).
const Placement = "TARGET"

// Agent harness (agent_worktree.harness).
const (
	HarnessClaude = "CLAUDE"
	HarnessKimi   = "KIMI"
	HarnessAgy    = "AGY"
)

// Agent kind (agent_worktree.kind).
const (
	KindWork     = "WORK"
	KindStanding = "STANDING"
	// KindAdhoc is an agent a person leads in a container on their own machine (qits-4755).
	KindAdhoc = "ADHOC"
	// KindProject is a project's desk, a named agent of it or a refinement session (qits-4851).
	KindProject = "PROJECT"
)

// Agent state (agent_worktree.state).
const (
	AgentActive   = "ACTIVE"
	AgentObsolete = "OBSOLETE"
	AgentRemoved  = "REMOVED"
)

// Agent run state (agent_worktree.run_state).
const (
	RunQueued  = "QUEUED"
	RunRunning = "RUNNING"
	RunStopped = "STOPPED"
)

// Wait state (agent_wait.state).
const (
	WaitOpen      = "OPEN"
	WaitMatched   = "MATCHED"
	WaitTimedOut  = "TIMED_OUT"
	WaitBroken    = "BROKEN"
	WaitCancelled = "CANCELLED"
)

// Prompt attachment source (agent_prompt_attachment.source). The schema does not check it, as in
// Java.
const (
	AttachmentSketch = "SKETCH"
	AttachmentPaste  = "PASTE"
)
