package lifecycle

import (
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What begins the reason of a start that ended without a code.
const (
	workspaceUnread    = "the workspace could not be read: "
	specUncomposed     = "the lease spec could not be composed: "
	sessionsUntold     = "the session volume could not be told: "
	leaseUnwritten     = "the workspace's lease could not be written: "
	containerUnwritten = "the workspace's container could not be written: "
	// containerUnknown begins what a row says whose container nodes-control has lost.
	containerUnknown = "nodes-control does not know the container any more"
	// noProvisionResult begins the runtime error of a row whose connected daemon said no result within ProvisionTimeout.
	noProvisionResult = "workspace-daemon self-provision failed: no result within "
)

// failedStops are the beginnings of the reasons that a start, or the loss of the container, leaves on a STOPPED row. Those of
// a FAILED row are among them, since a start that was cut short writes its reason and keeps the row STOPPED (endStartWaiting).
var failedStops = []string{
	noSpacePrefix, codeNodesUnavailable, codeTargetUnavailable, codeStartLost, containerUnknown,
	workspaceUnread, specUncomposed, sessionsUntold, leaseUnwritten, containerUnwritten,
	codeTokenUnavailable, codeProjectUnknown, codeNoAgentConfig, codeTargetRefused, codeTooLarge,
	codePrepareFailed, codeFillFailed, codeStartBroke,
}

// DownByFailure tells whether the workspace is down because a start or its container failed, and nobody starts it again by
// itself (qits-5949). A stop by a person or on nodes-control leaves STOPPED without a reason, as does a container that ended
// while the workspace ran. So this is a list of reasons: another one, such as a killed agent's, may be left from before the stop.
func DownByFailure(w store.Workspace) bool {
	if w.Status != apigen.WorkspaceStatusActive.String() {
		return false
	}
	if w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() {
		return true
	}
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.LeaseID == nil && w.QueuedAt == nil &&
		slices.ContainsFunc(failedStops, func(why string) bool { return strings.HasPrefix(deref(w.RuntimeError), why) })
}

// DaemonIsOver tells whether a daemon of the workspace that is still connected is of no use: the workspace is FAILED and its
// token is taken off, so its container ends (qits-5949). With its token the daemon may still be cloning.
func DaemonIsOver(w store.Workspace) bool {
	return w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() && w.CommissionedTokenID == nil
}

// MayStillClone tells whether the workspace is FAILED because its connected daemon said no result within
// ProvisionTimeout and still holds its token, so its container may still be cloning (qits-5974).
func MayStillClone(w store.Workspace) bool {
	return w.Status == apigen.WorkspaceStatusActive.String() && !isLocalAdhoc(w) &&
		w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() &&
		strings.HasPrefix(deref(w.RuntimeError), noProvisionResult) &&
		w.CommissionedTokenID != nil
}

// stoppedMeanwhile tells whether somebody stopped the workspace, now w, since its start read it as before. It is asked while the
// start has no token on the row yet: a stop takes that off.
func stoppedMeanwhile(before, w store.Workspace) bool {
	return waitsToStart(before) && !waitsToStart(w) ||
		DownByFailure(before) && w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && w.RuntimeError == nil
}
