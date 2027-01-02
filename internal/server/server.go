// Package server is the service's HTTP surface: the REST API under
// /workspaces/api, the daemon's sockets and the proxies under /workspaces,
// and health and the OpenAPI document under /workspaces/q.
package server

import (
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/docs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproxy"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/sessionapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workspaceapi"
)

// New builds the whole handler.
func New(d *app.Deps, probes *health.Registry) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes)
	// The capture path alone answers any origin (qits-3347, Java CaptureCorsRoute).
	return httpx.Middleware(capture.CORS(mux))
}

// Register registers every route of the service on mux: health and the
// OpenAPI document under /workspaces/q, the daemon's sockets and the proxies, and
// the operations of docs/openapi.yml.
func Register(mux app.Mux, d *app.Deps, probes *health.Registry) {
	q := http.NewServeMux()
	probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	// SmallRye's startup probe. This handler is served only once main has
	// migrated both databases, so being served is being started.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/workspaces/q/", http.StripPrefix("/workspaces", q))
	var projects refs.Projects
	if d.Agents != nil && d.Agents.Projects != nil {
		projects = d.Agents.Projects
	}
	ids := refs.New(store.New(d.DB), projects, d.Log)
	if d.Agents != nil {
		ids.ProjectOfAgent = d.Agents.ProjectOfAgent
	}
	if d.Daemons != nil {
		registerDaemons(mux, d, ids)
	}
	if d.SignIn != nil {
		mux.HandleFunc(signin.SocketPath, d.SignIn.ServeSocket)
	}
	registerOperations(mux, d, ids)
}

// registerDaemons registers the daemon's sockets and the two proxies, raw
// routes in Java:
//   - DaemonControlSocket: the daemon's WebSocket, for system and agent (an
//     agent only for its own workspace, checked by the handler).
//   - DaemonStreamRoute: the daemon's dial-back. The nonce is the
//     authentication; a runner's dial-back also carries its token.
//   - ContainerProxyRoute: any workspace for system, admin and admin-agent;
//     an agent only for a workspace it is bound to. Never the desk.
//   - AgentProxyRoute: any agent for system, admin and admin-agent; an agent
//     only for its own; the desk roles the GET routes only.
func registerDaemons(mux app.Mux, d *app.Deps, ids *refs.Resolver) {
	// Every refusal of them is logged.
	watched := &refusal.Mux{Next: mux, Log: d.Log, Routes: []string{daemonhost.ControlSocketPath,
		daemonhost.StreamPathPrefix, daemonhost.ContainerPrefix, daemonproxy.AgentPrefix}}
	proxies := daemonproxy.New(d.Daemons, d.DB, d.Log)
	proxies.SetBus(d.Bus)
	tokenCheck := d.TokenCheck
	if tokenCheck == nil {
		if v, ok := d.Auth.(*auth.Validator); ok && v != nil {
			tokenCheck = (&auth.Normalizer{Validator: v, Log: d.Log}).Check
		}
	}
	proxies.ConfigureTUI(daemonproxy.TUIOptions{
		Domain:        d.Config.Lifecycle.Domain,
		Binary:        d.Config.TUI.Binary,
		MaxSessions:   d.Config.TUI.MaxSessions,
		ShutdownGrace: d.Config.TUI.ShutdownGrace,
		ShutdownCtx:   d.ShutdownCtx,
		WaitGroup:     d.TUIWait,
		TrustAnchors:  d.TrustAnchors,
		TokenCheck:    tokenCheck,
		Command:       d.TUICommand,
	})
	behind := func(pattern string, next http.Handler) http.Handler {
		return tokenProject(ids, ids.Wrap(pattern, refusal.Admitted(next)))
	}
	watched.Handle(daemonhost.ControlSocketPath, d.Auth.Middleware(api.System, api.Agent)(behind(daemonhost.ControlSocketPath, d.Daemons.ControlSocket())))
	validate := func(next http.Handler) http.Handler { return d.Auth.Middleware()(refusal.Admitted(next)) }
	watched.Handle(daemonhost.StreamPathPrefix, d.Daemons.StreamRoute(validate))
	watched.Handle(daemonhost.ContainerPrefix, d.Auth.Middleware(api.System, api.Admin, api.AdminAgent, api.Agent)(behind(daemonhost.ContainerPrefix, proxies.Container())))
	watched.Handle(daemonproxy.AgentPrefix, d.Auth.Middleware(api.System, api.Admin, api.AdminAgent, api.Agent, api.Desk, api.DeskAdmin)(behind(daemonproxy.AgentPrefix, proxies.Agent())))
}

// wire is how the service reads calls and writes answers.
var wire = apicall.Options{}

// Some of the Java controllers are two packages here.
type (
	workspaceOps = workspaceapi.API
	agentOps     = agentapi.API
	sessionOps   = sessionapi.API
	readOps      = readapi.API
)

// registerOperations registers the operations of docs/openapi.yml, those of
// each service d has. main sets every one; a test may leave some out.
func registerOperations(mux app.Mux, d *app.Deps, ids *refs.Resolver) {
	gate := api.Gate(d.Auth, func(op apicall.Operation, next http.Handler) http.Handler {
		return tokenProject(ids, ids.Wrap(op.Pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, calls.WithRequest(r))
		})))
	})
	agentsAPI := agentOps{Service: d.Agents, Lifecycle: d.Lifecycle}
	var sessions sessionOps
	if d.Lifecycle != nil {
		sessions = sessionOps{DB: d.DB, Transcripts: d.Transcripts, Repositories: d.Lifecycle.Repositories, Log: d.Log,
			Prompts: &prompts.Service{DB: d.DB, Hint: promptHint(d.Hints),
				DraftMaxBytes: d.Config.Sessions.DraftMaxBytes, AttachmentMaxBytes: d.Config.Sessions.AttachmentMaxBytes}}
		if ids.Projects != nil {
			sessions.ProjectSlug = ids.Projects.ProjectSlug
		}
		workspaces := workspaceOps{Lifecycle: d.Lifecycle, Log: d.Log}
		apigen.RegisterWorkspaceController(mux, struct {
			workspaceOps
			agentOps
		}{workspaces, agentsAPI}, gate, calls.Failed(d.Log, "a workspace request failed"), wire)
	}
	if d.Lifecycle != nil && d.Hints != nil {
		streams := events.API{Hub: d.Hints, Workspaces: store.New(d.DB), Processes: d.Lifecycle.Processes,
			Repositories: d.Lifecycle.Repositories, Log: d.Log}
		failed := calls.Failed(d.Log, "an event stream failed")
		apigen.RegisterLiveController(mux, feed.API{Feed: d.Feed, Log: d.Log}, gate, failed, wire)
		apigen.RegisterGlobalEventsController(mux, streams, gate, failed, wire)
		apigen.RegisterWorkspaceEventsController(mux, streams, gate, failed, wire)
		apigen.RegisterTechnicalProcessEventsController(mux, streams, gate, failed, wire)
	}
	if d.Lifecycle != nil && d.Transcripts != nil {
		failed := calls.Failed(d.Log, sessionapi.Failure)
		apigen.RegisterWorkspacePromptDraftController(mux, sessions, gate, failed, wire)
		apigen.RegisterWorkspacePromptAttachmentController(mux, sessions, gate, failed, wire)
	}
	if d.Agents != nil {
		failed := calls.Failed(d.Log, "an agent request failed")
		agents := struct {
			agentOps
			sessionOps
		}{agentsAPI, sessions}
		apigen.RegisterAgentController(mux, agents, gate, failed, wire)
		apigen.RegisterProjectAgentController(mux, agents, gate, failed, wire)
		apigen.RegisterAdhocController(mux, agentsAPI, gate, failed, wire)
		apigen.RegisterAgentDispatchController(mux, agentsAPI, gate, failed, wire)
		apigen.RegisterWorkerController(mux, agentsAPI, gate, failed, wire)
		apigen.RegisterQuotaController(mux, agentsAPI, gate, failed, wire)
	}
	if d.Reads != nil {
		failed := calls.Failed(d.Reads.Log, "a read failed")
		reads := readOps{Reads: d.Reads}
		apigen.RegisterWorkspaceHistoryController(mux, struct {
			readOps
			sessionOps
		}{reads, sessions}, gate, failed, wire)
		apigen.RegisterWorkItemWorkspacesController(mux, reads, gate, failed, wire)
		apigen.RegisterPinsController(mux, reads, gate, failed, wire)
	}
	if d.Branches != nil {
		failed := calls.Failed(d.Branches.Log, "a branch request failed")
		branchesAPI := branches.API{Service: d.Branches}
		apigen.RegisterBranchController(mux, branchesAPI, gate, failed, wire)
		apigen.RegisterBranchResolutionController(mux, branchesAPI, gate, failed, wire)
		apigen.RegisterGcController(mux, branchesAPI, gate, failed, wire)
	}
	if d.Capture != nil {
		apigen.RegisterCaptureResource(mux, d.Capture, gate, calls.Failed(d.Log, "a capture failed"), wire)
	}
	if d.Waits != nil {
		failed := calls.Failed(d.Waits.Log, "a wait request failed")
		waitsAPI := waits.API{Service: d.Waits}
		apigen.RegisterWaitController(mux, waitsAPI, gate, failed, wire)
		apigen.RegisterAgentWaitController(mux, waitsAPI, gate, failed, wire)
		apigen.RegisterDeskWaitController(mux, waitsAPI, gate, failed, wire)
		apigen.RegisterProjectAgentWaitController(mux, waitsAPI, gate, failed, wire)
	}
	if d.SignIn != nil {
		failed := calls.Failed(d.Log, "a sign-in request failed")
		apigen.RegisterSignInController(mux, signin.API{Service: d.SignIn}, gate, failed, wire)
	}
}

// tokenProject lets the handler compare the project of the caller's token by its
// slug, by which the platform's delivery desk is known too (qits-5058).
func tokenProject(ids *refs.Resolver, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(desk.WithSlugs(r.Context(), ids.ProjectSlug)))
	})
}

// promptHint fires a draft's or its images' change on the event streams' hub; nil without one.
func promptHint(hub *events.Hub) func(repositoryID string, rowID *int64, topic string) {
	if hub == nil {
		return nil
	}
	return func(repositoryID string, rowID *int64, topic string) {
		var row int64
		if rowID != nil {
			row = *rowID
		}
		t := events.PromptDraft
		if topic == prompts.TopicAttachments {
			t = events.PromptAttachments
		}
		hub.Fire(repositoryID, row, t)
	}
}
