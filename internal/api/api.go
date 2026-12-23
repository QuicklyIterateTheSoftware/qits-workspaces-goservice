// Package api is the service's route table: every route of the Java service
// (qits-workspaces-service), under the same path, guarded by the same roles.
// Each table below is one Java controller or raw route; the roles are its
// @RolesAllowed (a method's own list replaces the class's). qits:system is
// admitted everywhere by the guard, as on every platform API (qits-3092).
//
// Until the task a route names implements it, the route answers 501 after
// the role check, so 401 and 403 are already the real answers.
package api

import (
	"fmt"
	"net/http"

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

// Route is one route of the service.
type Route struct {
	// Method is the HTTP method. Empty for a subtree the service serves
	// itself: the daemon sockets and the proxies, which take WebSocket
	// upgrades and any method.
	Method string
	// Path is the ServeMux path, the Java path with its parameters.
	Path string
	// Roles admit a caller holding one of them. Empty only with Anonymous.
	Roles []string
	// Anonymous routes check no bearer: the daemon's stream tunnel, whose
	// nonce is its authentication.
	Anonymous bool
	// Task is the work item that implements the route.
	Task string
	// Hidden routes are left out of the OpenAPI document, as Java hides them
	// (@Operation(hidden = true)): the capture library's endpoint and the
	// event streams.
	Hidden bool
}

// Pattern is the route's ServeMux pattern.
func (r Route) Pattern() string {
	if r.Method == "" {
		return r.Path
	}
	return r.Method + " " + r.Path
}

// Table is the routes of one Java controller.
type Table struct {
	Name   string
	Routes []Route
}

// Register registers every route of tables on mux, each behind its role
// check. A route whose pattern is in handlers is served by it; the others
// answer 501.
func Register(mux app.Mux, guard app.Guard, handlers map[string]http.Handler, tables ...Table) {
	for _, t := range tables {
		for _, r := range t.Routes {
			h, ok := handlers[r.Pattern()]
			if !ok {
				h = notImplemented(r.Task)
			}
			if !r.Anonymous {
				g := guard.Middleware(r.Roles...)
				if r.Method != "" {
					g = javaRefusal(g)
				}
				h = g(h)
			}
			mux.Handle(r.Pattern(), h)
		}
	}
}

// notImplemented answers 501, naming the task that brings the route.
func notImplemented(task string) http.Handler {
	body := app.Problem{
		Message: fmt.Sprintf("Not implemented yet: %s brings this route.", task),
		Code:    "NOT_IMPLEMENTED",
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusNotImplemented, body)
	})
}

// The tasks of epic qits-3328 that implement the routes.
const (
	taskLifecycle = "qits-3341" // workspace lifecycle through leases
	taskDaemon    = "qits-3342" // daemon control socket, stream tunnel and proxies
	taskAgents    = "qits-3344" // agent API and state machine
	taskSessions  = "qits-3345" // prompt drafts, attachments, sessions, transcripts
	taskWaits     = "qits-3346" // waits
	taskAdhoc     = "qits-4755" // ad-hoc agents
	taskProject   = "qits-4851" // project agents
	taskReads     = "qits-3347" // branches, garbage collection and the read APIs
)

const prefix = "/workspaces/api"

// Tables are every route of the service, one table per Java controller.
var Tables = []Table{
	workspaceController,
	workspaceEventsController,
	agentController,
	adhocController,
	projectAgentController,
	agentDispatchController,
	waitController,
	agentWaitController,
	deskWaitController,
	projectAgentWaitController,
	promptDraftController,
	promptAttachmentController,
	branchController,
	branchResolutionController,
	gcController,
	historyController,
	workItemWorkspacesController,
	pinsController,
	captureResource,
	globalEventsController,
	technicalProcessEventsController,
	daemonAndProxies,
}

// Role lists the Java controllers repeat.
var (
	people           = []string{Admin, AdminAgent, DeskAdmin, Desk}
	readers          = []string{Admin, AdminAgent, DeskAdmin, Agent}
	readersAndSystem = []string{Admin, AdminAgent, DeskAdmin, System, Agent}
	peopleAndSystem  = []string{Admin, AdminAgent, DeskAdmin, System, Desk}
	everyone         = []string{Admin, AdminAgent, DeskAdmin, System, Desk, Agent}
)

// WorkspaceController: /workspaces. Class: people.
var workspaceController = Table{"WorkspaceController", []Route{
	{Method: "GET", Path: prefix + "/workspaces", Roles: readers, Task: taskLifecycle},
	{Method: "GET", Path: prefix + "/workspaces/{id}", Roles: readers, Task: taskLifecycle},
	{Method: "GET", Path: prefix + "/workspaces/{id}/agents", Roles: readersAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/workspaces/{id}/ensure-container", Roles: people, Task: taskLifecycle},
	{Method: "GET", Path: prefix + "/workspaces/{id}/active-process", Roles: readers, Task: taskLifecycle},
	{Method: "POST", Path: prefix + "/workspaces/{id}/stop-container", Roles: people, Task: taskLifecycle},
	{Method: "POST", Path: prefix + "/workspaces/{id}/delete-container", Roles: people, Task: taskLifecycle},
	{Method: "POST", Path: prefix + "/workspaces/{id}/recreate-container", Roles: people, Task: taskLifecycle},
	{Method: "POST", Path: prefix + "/workspaces/{id}/discard", Roles: people, Task: taskLifecycle},
}}

// WorkspaceEventsController: the server-sent events of one workspace.
var workspaceEventsController = Table{"WorkspaceEventsController", []Route{
	{Method: "GET", Path: prefix + "/workspaces/{id}/events", Roles: readers, Task: taskReads, Hidden: true},
}}

// AgentController: /agents. Class: people.
var agentController = Table{"AgentController", []Route{
	{Method: "GET", Path: prefix + "/agents", Roles: readersAndSystem, Task: taskAgents},
	{Method: "GET", Path: prefix + "/agents/me", Roles: readersAndSystem, Task: taskAgents},
	{Method: "GET", Path: prefix + "/agents/{id}", Roles: readersAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents", Roles: people, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents/{id}/discard", Roles: people, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents/{id}/prompt", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents/{id}/interrupt", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents/{id}/stop", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agents/{id}/restart", Roles: peopleAndSystem, Task: taskAgents},
	// A token renewal (qits-4742): a person's, never the platform's own.
	{Method: "POST", Path: prefix + "/agents/{id}/renew-token", Roles: people, Task: taskAgents},
	{Method: "GET", Path: prefix + "/agents/{id}/sessions", Roles: everyone, Task: taskSessions},
	{Method: "GET", Path: prefix + "/agents/{id}/sessions/{sessionId}/transcript", Roles: everyone, Task: taskSessions},
	{Method: "GET", Path: prefix + "/agents/{id}/active-process", Roles: everyone, Task: taskAgents},
}}

// adhocController: /adhoc/agents (qits-4755), which Java has not. The handler
// admits only a person's own CLI sign-in, and only to their own agents.
var adhocController = Table{"AdhocController", []Route{
	{Method: "GET", Path: prefix + "/adhoc/agents", Roles: people, Task: taskAdhoc},
	{Method: "POST", Path: prefix + "/adhoc/agents", Roles: people, Task: taskAdhoc},
	{Method: "GET", Path: prefix + "/adhoc/agents/{id}", Roles: people, Task: taskAdhoc},
	{Method: "POST", Path: prefix + "/adhoc/agents/{id}/start", Roles: people, Task: taskAdhoc},
	{Method: "POST", Path: prefix + "/adhoc/agents/{id}/stop", Roles: people, Task: taskAdhoc},
	{Method: "POST", Path: prefix + "/adhoc/agents/{id}/replace", Roles: people, Task: taskAdhoc},
	{Method: "DELETE", Path: prefix + "/adhoc/agents/{id}", Roles: people, Task: taskAdhoc},
}}

// AgentDispatchController: /agent-dispatches. Class: peopleAndSystem.
var agentDispatchController = Table{"AgentDispatchController", []Route{
	{Method: "POST", Path: prefix + "/agent-dispatches", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agent-dispatches/delivery", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agent-dispatches/blocked", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "POST", Path: prefix + "/agent-dispatches/entity", Roles: peopleAndSystem, Task: taskAgents},
	{Method: "GET", Path: prefix + "/agent-dispatches/references", Roles: readersAndSystem, Task: taskAgents},
}}

// waitController: /waits, which Java has not. The handler applies the roles of
// the holder's own table below.
var waitController = Table{"WaitController", []Route{
	{Method: "POST", Path: prefix + "/waits", Roles: readersAndSystem, Task: taskWaits},
	{Method: "GET", Path: prefix + "/waits", Roles: readersAndSystem, Task: taskWaits},
	{Method: "DELETE", Path: prefix + "/waits/{waitId}", Roles: readersAndSystem, Task: taskWaits},
}}

// projectAgentController: /projects/{projectId}/agents (qits-4851), which Java
// has not. For the platform's own services only, and qits-projects is the one
// that asks: the agents run on the tokens of the project's desk.
var projectAgentController = Table{"ProjectAgentController", []Route{
	{Method: "GET", Path: prefix + "/projects/{projectId}/agents", Roles: []string{System}, Task: taskProject},
	{Method: "PUT", Path: prefix + "/projects/{projectId}/agents", Roles: []string{System}, Task: taskProject},
	{Method: "GET", Path: prefix + "/projects/{projectId}/agents/{name}/last-answer", Roles: []string{System}, Task: taskProject},
}}

// AgentWaitController: /agents/{agentId}/waits.
var agentWaitController = Table{"AgentWaitController", []Route{
	{Method: "POST", Path: prefix + "/agents/{agentId}/waits", Roles: readersAndSystem, Task: taskWaits},
	{Method: "GET", Path: prefix + "/agents/{agentId}/waits", Roles: readersAndSystem, Task: taskWaits},
	{Method: "DELETE", Path: prefix + "/agents/{agentId}/waits/{waitId}", Roles: readersAndSystem, Task: taskWaits},
}}

// DeskWaitController: /desks/{projectId}/waits.
var deskWaitRoles = []string{Admin, System, DeskAdmin}

var deskWaitController = Table{"DeskWaitController", []Route{
	{Method: "POST", Path: prefix + "/desks/{projectId}/waits", Roles: deskWaitRoles, Task: taskWaits},
	{Method: "GET", Path: prefix + "/desks/{projectId}/waits", Roles: deskWaitRoles, Task: taskWaits},
	{Method: "DELETE", Path: prefix + "/desks/{projectId}/waits/{waitId}", Roles: deskWaitRoles, Task: taskWaits},
}}

// ProjectAgentWaitController: /project-agent/waits, the project agent only.
var projectAgentWaitController = Table{"ProjectAgentWaitController", []Route{
	{Method: "POST", Path: prefix + "/project-agent/waits", Roles: []string{Agent}, Task: taskWaits},
	{Method: "GET", Path: prefix + "/project-agent/waits", Roles: []string{Agent}, Task: taskWaits},
	{Method: "DELETE", Path: prefix + "/project-agent/waits/{waitId}", Roles: []string{Agent}, Task: taskWaits},
}}

// WorkspacePromptDraftController: /agents/{id}/prompt-draft. Class: people.
var promptDraftController = Table{"WorkspacePromptDraftController", []Route{
	{Method: "GET", Path: prefix + "/agents/{id}/prompt-draft", Roles: readers, Task: taskSessions},
	{Method: "PUT", Path: prefix + "/agents/{id}/prompt-draft", Roles: people, Task: taskSessions},
	{Method: "DELETE", Path: prefix + "/agents/{id}/prompt-draft", Roles: people, Task: taskSessions},
}}

// WorkspacePromptAttachmentController: /agents/{id}/prompt-attachments.
// Class: people.
var promptAttachmentController = Table{"WorkspacePromptAttachmentController", []Route{
	{Method: "GET", Path: prefix + "/agents/{id}/prompt-attachments", Roles: readers, Task: taskSessions},
	{Method: "POST", Path: prefix + "/agents/{id}/prompt-attachments", Roles: people, Task: taskSessions},
	{Method: "PUT", Path: prefix + "/agents/{id}/prompt-attachments/{attachmentId}", Roles: people, Task: taskSessions},
	{Method: "GET", Path: prefix + "/agents/{id}/prompt-attachments/{attachmentId}/content", Roles: readers, Task: taskSessions},
	{Method: "DELETE", Path: prefix + "/agents/{id}/prompt-attachments/{attachmentId}", Roles: people, Task: taskSessions},
}}

// BranchController: /branches.
var branchController = Table{"BranchController", []Route{
	{Method: "POST", Path: prefix + "/branches/merge", Roles: []string{Admin, AdminAgent}, Task: taskReads},
	{Method: "POST", Path: prefix + "/branches/cleanup", Roles: []string{Admin, AdminAgent}, Task: taskReads},
}}

// BranchResolutionController: /branches/resolution.
var branchResolutionController = Table{"BranchResolutionController", []Route{
	{Method: "POST", Path: prefix + "/branches/resolution", Roles: peopleAndSystem, Task: taskReads},
}}

// GcController: /gc.
var gcController = Table{"GcController", []Route{
	{Method: "POST", Path: prefix + "/gc/branches", Roles: peopleAndSystem, Task: taskReads},
}}

// WorkspaceHistoryController: /history. Class: people.
var historyController = Table{"WorkspaceHistoryController", []Route{
	{Method: "GET", Path: prefix + "/history", Roles: readers, Task: taskReads},
	{Method: "GET", Path: prefix + "/history/{id}", Roles: readers, Task: taskReads},
	{Method: "GET", Path: prefix + "/history/{id}/agent-sessions", Roles: readers, Task: taskSessions},
	{Method: "GET", Path: prefix + "/history/{id}/agent-sessions/{sessionId}/transcript", Roles: readers, Task: taskSessions},
	{Method: "PATCH", Path: prefix + "/history/{id}", Roles: people, Task: taskReads},
}}

// WorkItemWorkspacesController: /work.
var workItemWorkspacesController = Table{"WorkItemWorkspacesController", []Route{
	{Method: "GET", Path: prefix + "/work/workspaces", Roles: readersAndSystem, Task: taskReads},
	{Method: "GET", Path: prefix + "/work/{workRef}/workspaces", Roles: readersAndSystem, Task: taskReads},
}}

// PinsController: /pins.
var pinsController = Table{"PinsController", []Route{
	{Method: "GET", Path: prefix + "/pins", Roles: readersAndSystem, Task: taskReads},
}}

// CaptureResource: /capture. Java answers its CORS preflight in a raw route
// (CaptureCorsRoute); that comes with the route itself.
var captureResource = Table{"CaptureResource", []Route{
	{Method: "POST", Path: prefix + "/capture", Roles: people, Task: taskReads, Hidden: true},
}}

// GlobalEventsController: the server-sent events of every workspace.
var globalEventsController = Table{"GlobalEventsController", []Route{
	{Method: "GET", Path: prefix + "/events", Roles: readers, Task: taskReads, Hidden: true},
}}

// TechnicalProcessEventsController: the server-sent events of one
// technical process.
var technicalProcessEventsController = Table{"TechnicalProcessEventsController", []Route{
	{Method: "GET", Path: prefix + "/technical-processes/{id}/events", Roles: readers, Task: taskReads, Hidden: true},
}}

// The daemon's sockets and the two proxies: raw routes in Java, outside
// /workspaces/api.
//   - DaemonControlSocket: the daemon's WebSocket, @RolesAllowed system and
//     agent (an agent only for its own workspace, checked by the handler).
//   - DaemonStreamRoute: the daemon's dial-back. The nonce is the
//     authentication; a runner's dial-back also carries its token.
//   - ContainerProxyRoute: any workspace for system, admin and admin-agent;
//     an agent only for a workspace it is bound to. Never the desk.
//   - AgentProxyRoute: any agent for system, admin and admin-agent; an agent
//     only for its own; the desk roles the GET routes only.
var daemonAndProxies = Table{"DaemonControlSocket, DaemonStreamRoute, ContainerProxyRoute, AgentProxyRoute", []Route{
	{Path: "/workspaces/daemon/{id}", Roles: []string{System, Agent}, Task: taskDaemon},
	{Path: "/workspaces/daemon/stream/", Anonymous: true, Task: taskDaemon},
	{Path: "/workspaces/container/", Roles: []string{System, Admin, AdminAgent, Agent}, Task: taskDaemon},
	{Path: "/workspaces/agent/", Roles: []string{System, Admin, AdminAgent, Agent, Desk, DeskAdmin}, Task: taskDaemon},
}}
