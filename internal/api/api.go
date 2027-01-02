// Package api says who may call which operation of docs/openapi.yml: under the
// same path and guarded by the same roles as in the Java service
// (qits-workspaces-service). The operations stand by the Java controllers they
// come from; the roles are those of its @RolesAllowed (a method's own list
// replaces the class's). qits:system is admitted everywhere by the guard, as on
// every platform API (qits-3092).
//
// The daemon's sockets and the two proxies are no operations: see
// server.Register.
package api

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
)

// The roles the Java service names.
const (
	Admin      = "qits:admin"
	AdminAgent = "qits:admin-agent"
	DeskAdmin  = "qits:desk-admin"
	Desk       = "qits:desk"
	Agent      = "qits:agent"
	System     = "qits:system"
)

// Route is an operation and the roles that admit a caller holding one of them.
type Route struct {
	Operation    apicall.Operation
	Method, Path string
	Roles        []string
}

// Key is the operation's pattern in docs/openapi.yml: "METHOD path".
func (r Route) Key() string { return r.Operation.Pattern }

func op(o apicall.Operation, roles ...string) Route {
	method, path, _ := strings.Cut(o.Pattern, " ")
	return Route{Operation: o, Method: method, Path: path, Roles: roles}
}

// Gate lets the callers of an operation's roles in, then serves what then makes
// of the operation. An operation without roles panics when it is registered.
func Gate(guard app.Guard, then apicall.Gate) apicall.Gate {
	roles := make(map[apicall.Operation][]string, len(Routes))
	for _, r := range Routes {
		roles[r.Operation] = r.Roles
	}
	checked := apicall.Roles(func(roles ...string) func(http.Handler) http.Handler { return javaRefusal(guard.Middleware(roles...)) }, roles)
	return func(o apicall.Operation, next http.Handler) http.Handler { return checked(o, then(o, next)) }
}

// Role lists the Java controllers repeat.
var (
	people           = []string{Admin, AdminAgent, DeskAdmin, Desk}
	readers          = []string{Admin, AdminAgent, DeskAdmin, Agent}
	readersAndSystem = []string{Admin, AdminAgent, DeskAdmin, System, Agent}
	holders          = []string{Admin, AdminAgent, DeskAdmin, Desk, Agent} // the roles a person may hold
	peopleAndSystem  = []string{Admin, AdminAgent, DeskAdmin, System, Desk}
	everyone         = []string{Admin, AdminAgent, DeskAdmin, System, Desk, Agent}
)

// Routes are the operations of docs/openapi.yml.
var Routes = []Route{
	// WorkspaceController: /workspaces.
	op(apigen.OpListWorkspaces, readers...),
	op(apigen.OpGetWorkspace, readers...),
	op(apigen.OpListWorkspaceAgents, readersAndSystem...),
	op(apigen.OpEnsureWorkspaceContainer, people...),
	op(apigen.OpGetWorkspaceActiveProcess, readers...),
	op(apigen.OpStopWorkspaceContainer, people...),
	op(apigen.OpDeleteWorkspaceContainer, people...),
	op(apigen.OpRecreateWorkspaceContainer, people...),
	op(apigen.OpDiscardWorkspace, people...),
	// Where new workspaces are placed (qits-5341): a setting of this service, no Java controller's.
	op(apigen.OpListPlacementNodes, everyone...),
	op(apigen.OpPutPlacementNodes, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpSayNodeIsSameMachine, Admin, AdminAgent, DeskAdmin, System),
	// How many more workspaces can start now (qits-5341): qits-projects' desk reads it with qits:system.
	op(apigen.OpGetWorkspaceCapacity, everyone...),
	// WorkspaceEventsController: the server-sent events of one workspace.
	op(apigen.OpStreamWorkspaceEvents, readers...),
	// AgentController: /agents.
	op(apigen.OpListAgents, readersAndSystem...),
	// liveController: which agents changed (qits-5603), which Java has not. For whoever may list them.
	op(apigen.OpStreamLive, readersAndSystem...),
	op(apigen.OpGetMe, readersAndSystem...),
	op(apigen.OpReportQuota, readersAndSystem...),
	op(apigen.OpGetAgent, readersAndSystem...),
	op(apigen.OpDiscardAgent, people...),
	op(apigen.OpSetAgentHarnessPin, people...),
	op(apigen.OpPromptAgent, peopleAndSystem...),
	op(apigen.OpInterruptAgent, peopleAndSystem...),
	op(apigen.OpStopAgent, peopleAndSystem...),
	op(apigen.OpRestartAgent, peopleAndSystem...),
	// A token renewal (qits-4742): qits:admin, qits:admin-agent, qits:desk-admin or qits:desk, never the platform's own system credential.
	op(apigen.OpRenewAgentToken, people...),
	op(apigen.OpCancelAgentTokenRenewal, people...),
	op(apigen.OpListAgentSessions, everyone...),
	op(apigen.OpGetAgentTranscript, everyone...),
	op(apigen.OpGetAgentUsage, everyone...),
	op(apigen.OpGetAgentActiveProcess, everyone...),
	// adhocController: /adhoc/agents (qits-4755), which Java has not. The handler
	// admits only a person's own CLI sign-in, and only to their own agents, and an
	// admin agent to those of its own workspace (qits-5614).
	op(apigen.OpListAdhocAgents, people...),
	op(apigen.OpCreateAdhocAgent, people...),
	op(apigen.OpGetAdhocAgent, people...),
	op(apigen.OpStartAdhocAgent, people...),
	op(apigen.OpStopAdhocAgent, people...),
	op(apigen.OpReplaceAdhocAgent, people...),
	op(apigen.OpRemoveAdhocAgent, people...),
	op(apigen.OpResolveAdhocRemoval, people...),
	op(apigen.OpKeepAdhocAgent, people...),
	op(apigen.OpListAdhocTransitionTargets, people...),
	op(apigen.OpTransitionAdhocAgent, people...),
	op(apigen.OpCancelAdhocTransition, people...),
	// /adhoc/leases (qits-5350): the handler admits only the lease's holder.
	op(apigen.OpClaimAdhocLease, holders...),
	op(apigen.OpReportAdhocLease, holders...),
	op(apigen.OpListRemovedAdhocLeases, holders...),
	// AgentDispatchController: /agent-dispatches. Class: peopleAndSystem.
	op(apigen.OpDeliverAgentTurn, peopleAndSystem...),
	op(apigen.OpMarkAgentDispatchBlocked, peopleAndSystem...),
	op(apigen.OpMarkAgentDispatchEntity, peopleAndSystem...),
	op(apigen.OpListAgentDispatchReferences, readersAndSystem...),
	// waitController: /waits, which Java has not. The handler applies the roles of
	// the holder's own table below.
	op(apigen.OpCreateWait, readersAndSystem...),
	op(apigen.OpListWaits, readersAndSystem...),
	op(apigen.OpCancelWait, readersAndSystem...),
	// projectAgentController: /projects/{projectId}/agents (qits-4851), which Java
	// has not. For the platform's own services only, and qits-projects is the one
	// that asks: the agents run on the tokens of the project's desk.
	op(apigen.OpListProjectAgents, System),
	op(apigen.OpPutProjectAgents, System),
	op(apigen.OpGetProjectAgentLastAnswer, System),
	// workerController: /workers (qits-5421), which Java has not. qits-projects creates and ends the
	// workers with qits:system; the handler refuses a project's own desk.
	op(apigen.OpListWorkers, everyone...),
	op(apigen.OpCreateWorker, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpEndWorker, Admin, AdminAgent, DeskAdmin, System),
	// Worker memory requests (qits-5869).
	op(apigen.OpRequestWorkerMemory, Agent),
	op(apigen.OpGetWorkerMemoryStatus, everyone...),
	op(apigen.OpListWorkerMemoryRequests, everyone...),
	op(apigen.OpGrantWorkerMemoryRequest, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpRefuseWorkerMemoryRequest, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpReleaseWorkerMemory, Admin, AdminAgent, DeskAdmin, System, Agent),
	// quotaController: /quotas (qits-5705), which Java has not: for whoever may list the workers.
	op(apigen.OpListQuotas, everyone...),
	op(apigen.OpListQuotaHistory, everyone...),
	// AgentWaitController: /agents/{agentId}/waits.
	op(apigen.OpCreateAgentWait, readersAndSystem...),
	op(apigen.OpListAgentWaits, readersAndSystem...),
	op(apigen.OpCancelAgentWait, readersAndSystem...),
	// DeskWaitController: /desks/{projectId}/waits.
	op(apigen.OpCreateDeskWait, Admin, AdminAgent, System, DeskAdmin),
	op(apigen.OpListDeskWaits, Admin, AdminAgent, System, DeskAdmin),
	op(apigen.OpCancelDeskWait, Admin, AdminAgent, System, DeskAdmin),
	// ProjectAgentWaitController: /project-agent/waits, the project agent only.
	op(apigen.OpCreateProjectAgentWait, Agent),
	op(apigen.OpListProjectAgentWaits, Agent),
	op(apigen.OpCancelProjectAgentWait, Agent),
	// WorkspacePromptDraftController: /agents/{id}/prompt-draft.
	op(apigen.OpGetAgentPromptDraft, readers...),
	op(apigen.OpSaveAgentPromptDraft, people...),
	op(apigen.OpDeleteAgentPromptDraft, people...),
	// WorkspacePromptAttachmentController: /agents/{id}/prompt-attachments.
	op(apigen.OpListAgentPromptAttachments, readers...),
	op(apigen.OpAddAgentPromptAttachment, people...),
	op(apigen.OpUpdateAgentPromptAttachment, people...),
	op(apigen.OpGetAgentPromptAttachmentContent, readers...),
	op(apigen.OpDeleteAgentPromptAttachment, people...),
	// BranchController: /branches.
	op(apigen.OpMergeBranch, Admin, AdminAgent),
	op(apigen.OpCleanupBranch, Admin, AdminAgent),
	// BranchResolutionController: /branches/resolution.
	op(apigen.OpResolveReleasedBranch, peopleAndSystem...),
	// GcController: /gc.
	op(apigen.OpSweepBranches, peopleAndSystem...),
	// WorkspaceHistoryController: /history.
	op(apigen.OpListWorkspaceHistory, readers...),
	op(apigen.OpGetWorkspaceHistory, readers...),
	op(apigen.OpListWorkspaceAgentSessions, readers...),
	op(apigen.OpGetWorkspaceAgentTranscript, readers...),
	op(apigen.OpUpdateWorkspaceHistory, people...),
	// WorkItemWorkspacesController: /work.
	op(apigen.OpListOpenWorkspaces, readersAndSystem...),
	op(apigen.OpListWorkItemWorkspaces, readersAndSystem...),
	// PinsController: /pins.
	op(apigen.OpListLaunchPins, readersAndSystem...),
	// CaptureResource: /capture. Java answers its CORS preflight in a raw route
	// (CaptureCorsRoute); that comes with the route itself.
	op(apigen.OpCaptureWork, people...),
	// GlobalEventsController: the server-sent events of every workspace.
	op(apigen.OpStreamEvents, readers...),
	// TechnicalProcessEventsController: the server-sent events of one
	// technical process.
	op(apigen.OpStreamTechnicalProcess, readers...),
	// SignInController: /logins and /sign-ins (qits-5829).
	op(apigen.OpListLogins, readersAndSystem...),
	op(apigen.OpStartSignIn, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpGetSignIn, readersAndSystem...),
	op(apigen.OpSubmitSignInCode, Admin, AdminAgent, DeskAdmin, System),
	op(apigen.OpCancelSignIn, Admin, AdminAgent, DeskAdmin, System),
}
