package lifecycle

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

// Refusal is a refusal the API answers as it is: its status, and the body
// {message, code}. Every other error is a 500.
type Refusal struct {
	Status  int
	Code    string
	Message string
	// why is the reason alone, where the message says more around it.
	why string
}

func (r *Refusal) Error() string { return r.Message }

// Answer implements calls.Refused.
func (r *Refusal) Answer() (int, apigen.APIError) {
	return r.Status, apigen.APIError{Message: r.Message, Code: r.Code}
}

// AsRefusal finds a Refusal in err.
func AsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}

func notFound(format string, args ...any) *Refusal {
	return &Refusal{Status: http.StatusNotFound, Message: fmt.Sprintf(format, args...)}
}

// The codes a row's runtime error starts with when a start was refused before
// a lease, as in Java, and AGENT_CONFIGURATION_UNAVAILABLE (qits-5154).
const (
	codeTokenUnavailable   = "WORKSPACE_TOKEN_UNAVAILABLE"
	codeProjectUnknown     = "WORKSPACE_PROJECT_UNKNOWN"
	codeNoAgentConfig      = "AGENT_CONFIGURATION_UNAVAILABLE"
	codeTargetRefused      = "TARGET_REFUSED"
	codeTargetUnavailable  = "TARGET_UNAVAILABLE"
	codeTargetTimeout      = "TARGET_TIMEOUT"
	codeEdgeUnconfigured   = "EDGE_PLANE_UNCONFIGURED"
	codeDaemonUnreachable  = "AGENT_DAEMON_UNREACHABLE"
	codeAgentBusy          = "AGENT_BUSY"
	codeAgentLeftoverWork  = "AGENT_HAS_LEFTOVER_WORK"
	codeStartLost          = "WORKSPACE_START_LOST"
	codeStoppedDuringStart = "WORKSPACE_STOPPED_DURING_START"
)

// unavailable is Java's TargetRefusals.unavailable: qits-system did not take
// the call.
func unavailable(rowID int64, verb, why string) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: codeTargetUnavailable,
		Message: fmt.Sprintf("Workspace %d cannot %s: qits-system did not take the lease call (%s)", rowID, verb, why)}
}

// timeout is Java's TargetRefusals.timeout: the previous lease is still ending.
func timeout(rowID int64, verb string) *Refusal {
	return &Refusal{Status: http.StatusGatewayTimeout, Code: codeTargetTimeout,
		Message: fmt.Sprintf("The previous lease of workspace %d did not finish ending in time, so it cannot %s yet; try again shortly", rowID, verb)}
}

// The codes that start a row's runtime error when a coding agent there was killed; the agent machinery writes it.
const (
	AgentKilled    = "AGENT_KILLED"
	AgentOomKilled = "AGENT_OOM_KILLED"
)

// IsAgentKill tells whether a row's runtime error says that a coding agent there was killed.
func IsAgentKill(err *string) bool {
	return strings.HasPrefix(deref(err), AgentOomKilled+": ") || strings.HasPrefix(deref(err), AgentKilled+": ")
}

// truncate cuts s to the runtime_error column's 2000 characters.
func truncate(s string) string {
	if utf8.RuneCountInString(s) <= 2000 {
		return s
	}
	return string([]rune(s)[:2000])
}

// truncated is truncate for a nullable column: nil for "".
func truncated(s string) *string {
	if s == "" {
		return nil
	}
	t := truncate(s)
	return &t
}
