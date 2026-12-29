// Package daemonproto is the wire contract of the workspace daemon's control socket: the frames
// of the Java qits-workspace-daemon-protocol jar (DaemonProtocol, DaemonCodec), byte for byte.
//
// A frame is one JSON object with a "type" and flat fields. Encode writes the keys in the Java
// codec's order, nulls included, with Jackson's string escapes, so a frame this service sends
// is the same bytes the Java service sends. Decode reads a frame as the Java codec does: unknown
// keys are ignored, a missing optional field is nil, and an unknown type, a missing required
// field or an invalid transcript address is an error.
//
// The fixtures in testdata were written by testdata/Gen.java from the released protocol jar
// (2026.1207.54643): encode/ holds frames as Java encodes them, decode/ inputs with Java's
// result. A Java String is a *string here, because null and "" are different frames.
//
// AgentPushRefused came after the Java protocol; the workspace daemon's codec has it too. So did the
// ProjectSlug of the two push frames, which is written only when it is there.
package daemonproto

import (
	"regexp"
	"strings"
	"time"
)

// CapabilityVersion is the capability the Java protocol jar announces (DaemonProtocol).
const CapabilityVersion = 15

// TunnelCapabilityVersion is the first capability whose daemon serves a reverse-tunnel stream.
// Below it a daemon cannot be reached at all (qits-780 removed the direct address).
const TunnelCapabilityVersion = 4

// SharedWorkersCapabilityVersion is the first capability whose daemon pushes for several workers in one workspace, each
// with its own token, and names the worktree of the commits that were not pushed (qits-5553).
const SharedWorkersCapabilityVersion = 15

// ProvisionCorrelationID tags the CommandChunks of the daemon's own provisioning.
const ProvisionCorrelationID = "provision"

// The "type" values.
const (
	// daemon -> service
	TypeHello            = "hello"
	TypeHeartbeat        = "heartbeat"
	TypeClientLog        = "clientLog"
	TypeCommandChunk     = "commandChunk"
	TypeCommandExit      = "commandExit"
	TypeWorkspaceInfo    = "workspaceInfo"
	TypeProvisioned      = "provisioned"
	TypeProvisionFailed  = "provisionFailed"
	TypeConfigView       = "configView"
	TypeGitStatus        = "gitStatus"
	TypeAgentActivity    = "agentActivity"
	TypeWorkspaceChanged = "workspaceChanged"
	TypeAgentBranch      = "agentBranchPushed"
	TypeAgentPushRefused = "agentPushRefused" // not of the Java protocol (qits-5113)
	TypeAgentHarnessExit = "agentHarnessExit"
	TypeTranscriptChunk  = "transcriptChunk"
	// service -> daemon
	TypeAck              = "ack"
	TypeRunCommand       = "runCommand"
	TypeDescribe         = "describe"
	TypeDescribeConfig   = "describeConfig"
	TypePullBranch       = "pullBranch"
	TypeOpenStream       = "openStream"
	TypeTranscriptResync = "transcriptResync"
	TypeAgentUsageLimit  = "agentUsageLimit" // not of the Java protocol (qits-5705)
)

// The hook events of the frames the daemon sends without a hook (DaemonProtocol.AgentEvent).
const (
	EventOomKilled = "OomKilled"
	EventKilled    = "Killed"
)

// The AgentHarnessExit stoppedBy values and the no-archive marker.
const (
	StoppedByDaemonRemove = "DAEMON_REMOVE"
	StoppedByDaemonYield  = "DAEMON_YIELD"
	StoppedByKilled       = "KILLED"
	StoppedBySelf         = "SELF"
	NoArchive             = "NONE"
)

// The output streams of a CommandChunk.
const (
	StreamStdout = "STDOUT"
	StreamStderr = "STDERR"
)

// TargetAPI is the one stream target: the daemon's own API. It is the default and never encoded.
const TargetAPI = "API"

// Message is one frame.
type Message interface {
	// Type is the frame's "type".
	Type() string
}

// Hello is the daemon's first frame: who it is and what it speaks.
type Hello struct {
	WorkspaceID, RepoID, Branch, Parent *string
	CapabilityVersion                   int
	DaemonVersion, DaemonBuildTime      *string
}

// Heartbeat is the daemon's liveness ping.
type Heartbeat struct{ WorkspaceID *string }

// DaemonLog is a line of the daemon's own log (type clientLog).
type DaemonLog struct{ Level, Message *string }

// CommandChunk is output of a RunCommand, or of provisioning.
type CommandChunk struct {
	CorrelationID *string
	// Stream is StreamStdout or StreamStderr.
	Stream string
	Text   *string
}

// CommandExit ends a RunCommand.
type CommandExit struct {
	CorrelationID *string
	ExitCode      int
}

// WorkspaceInfo answers a Describe.
type WorkspaceInfo struct {
	WorkspaceID, RepoID, Branch, Parent, Head *string
	Dirty                                     bool
}

// Provisioned says the daemon's self-clone succeeded.
type Provisioned struct{ WorkspaceID, Head *string }

// ProvisionFailed says the daemon's self-clone failed.
type ProvisionFailed struct{ WorkspaceID, Message *string }

// ConfigView answers a DescribeConfig.
type ConfigView struct{ WorkspaceID, CorrelationID, ConfigJSON, Warning *string }

// GitStatus is a frame of daemons before capability 10. It is decoded and dropped.
type GitStatus struct {
	WorkspaceID *string
	Clean       bool
	Head        *string
}

// AgentActivity is an agent's hook (or kill) report.
type AgentActivity struct {
	CommandID, SessionID, State, HookEvent, Source, TranscriptPath *string
	// At is epoch milliseconds.
	At             int64
	ExitCode       *int
	Message        *string
	AwaitingInput  *bool
	AgentID        *string
	BackgroundWork *bool
	// DialogSince is since when, in epoch milliseconds, the harness shows a dialog that only a person
	// can answer, in the main conversation or a subagent's (qits-5596). It is on every frame while one
	// is open, whatever State says, and on none otherwise. When a dialog opens or ends, the daemon
	// sends its last frame again. An older daemon never has it.
	DialogSince *int64
	// UsageLimit is there while the harness waits for the reset of a usage limit at which it stopped
	// (qits-5718): on every frame of it, whatever State says, and on none otherwise. An older daemon never
	// has it.
	UsageLimit *UsageLimit
	// StoppedOnError: the turn ended with an error that names no quota. It may be one all the same.
	StoppedOnError *bool
}

// UsageLimit is a stop at a usage limit of the harness's provider. The times are epoch milliseconds.
type UsageLimit struct {
	// Since is when it stopped: another time is another stop.
	Since int64
	// ResetsAt is when the limit resets, nil when the harness does not say it.
	ResetsAt *int64
	// Window is FIVE_HOUR or WEEKLY, nil when the harness does not say it.
	Window *string
}

// AgentBranchPushed reports a branch the daemon pushed for an agent. ProjectSlug is the project of the
// repository (qits-5430), nil from an older daemon.
type AgentBranchPushed struct{ AgentID, Repository, Branch, SHA, ProjectSlug *string }

// The AgentPushRefused kinds.
const (
	// PushRefused: the git host refused the push by one of its rules.
	PushRefused = "REFUSED"
	// PushDiverged: the branch at the git host has commits that the agent's lacks.
	PushDiverged = "DIVERGED"
)

// AgentPushRefused reports, once per head, a branch whose push was refused for good. Reason is what
// the git host and git wrote. ProjectSlug is as AgentBranchPushed's.
type AgentPushRefused struct{ AgentID, Repository, Branch, SHA, Kind, Reason, ProjectSlug *string }

// AgentHarnessExit reports an agent harness command that settled.
type AgentHarnessExit struct {
	AgentID, CommandID, AgentType, Status *string
	ExitCode                              *int
	StoppedBy                             *string
	At                                    *time.Time
	RemoteSession, RemoteArchive          *string
}

// TranscriptChunk is bytes appended to a session's transcript file.
type TranscriptChunk struct {
	AgentID, CommandID, SessionID, File *string
	Offset                              int64
	Data                                string
}

// WorkspaceChanged nudges the service that a view of the workspace changed.
type WorkspaceChanged struct{ WorkspaceID, Topic *string }

// Ack answers a Hello.
type Ack struct{}

// EnvVar is one RunCommand environment entry, in order.
type EnvVar struct {
	Name  string
	Value *string
}

// RunCommand asks the daemon to run a command.
type RunCommand struct {
	CorrelationID *string
	Argv          []string
	Cwd           *string
	Env           []EnvVar
}

// Describe asks for a WorkspaceInfo.
type Describe struct{ CorrelationID *string }

// DescribeConfig asks for a ConfigView.
type DescribeConfig struct{ CorrelationID *string }

// PullBranch hints that a ref moved on the git host.
type PullBranch struct{ CorrelationID, Branch *string }

// OpenStream asks the daemon to dial back to Path and pipe it to its Target listener.
type OpenStream struct {
	Nonce, Path *string
	// Target is TargetAPI; empty means TargetAPI.
	Target string
}

// TranscriptResync tells the daemon where a transcript's archive ends.
type TranscriptResync struct {
	SessionID, File *string
	Size            int64
}

// AgentUsageLimit tells the daemon that the harness of a command waits for the reset of a usage limit, although its
// frame said StoppedOnError alone. Since is that frame's At. A daemon from before drops it.
type AgentUsageLimit struct {
	CommandID  *string
	UsageLimit UsageLimit
}

func (Hello) Type() string             { return TypeHello }
func (Heartbeat) Type() string         { return TypeHeartbeat }
func (DaemonLog) Type() string         { return TypeClientLog }
func (CommandChunk) Type() string      { return TypeCommandChunk }
func (CommandExit) Type() string       { return TypeCommandExit }
func (WorkspaceInfo) Type() string     { return TypeWorkspaceInfo }
func (Provisioned) Type() string       { return TypeProvisioned }
func (ProvisionFailed) Type() string   { return TypeProvisionFailed }
func (ConfigView) Type() string        { return TypeConfigView }
func (GitStatus) Type() string         { return TypeGitStatus }
func (AgentActivity) Type() string     { return TypeAgentActivity }
func (AgentBranchPushed) Type() string { return TypeAgentBranch }
func (AgentPushRefused) Type() string  { return TypeAgentPushRefused }
func (AgentHarnessExit) Type() string  { return TypeAgentHarnessExit }
func (TranscriptChunk) Type() string   { return TypeTranscriptChunk }
func (WorkspaceChanged) Type() string  { return TypeWorkspaceChanged }
func (Ack) Type() string               { return TypeAck }
func (RunCommand) Type() string        { return TypeRunCommand }
func (Describe) Type() string          { return TypeDescribe }
func (DescribeConfig) Type() string    { return TypeDescribeConfig }
func (PullBranch) Type() string        { return TypePullBranch }
func (OpenStream) Type() string        { return TypeOpenStream }
func (TranscriptResync) Type() string  { return TypeTranscriptResync }
func (AgentUsageLimit) Type() string   { return TypeAgentUsageLimit }

// S returns a pointer to s, for the *string fields.
func S(s string) *string { return &s }

// V returns *s, or "" for nil.
func V(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// The transcript file names a chunk may address (TranscriptFiles).
const (
	TranscriptMain      = "main"
	TranscriptSubagents = "subagents"
)

var (
	sidechain = regexp.MustCompile(`^subagents/agent-[A-Za-z0-9_-]+\.jsonl$`)
	sessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidTranscriptFile reports whether file is "main" or a subagent sidechain.
func ValidTranscriptFile(file string) bool {
	return file == TranscriptMain || sidechain.MatchString(file)
}

// ValidSessionID reports whether id is a session id a transcript path may be built from.
func ValidSessionID(id string) bool {
	return sessionID.MatchString(id) && !strings.Contains(id, "..")
}
