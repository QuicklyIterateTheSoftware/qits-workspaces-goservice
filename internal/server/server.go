// Package server is the service's HTTP surface: the REST API under
// /workspaces/api, the daemon's sockets and the proxies under /workspaces,
// and health and the OpenAPI document under /workspaces/q.
package server

import (
	"maps"
	"net/http"

	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-workspaces-goservice/docs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agentapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/app"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproxy"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/prompts"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refs"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/refusal"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/sessionapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workspaceapi"
)

// New builds the whole handler.
func New(d *app.Deps, probes *health.Registry, tables ...api.Table) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, probes, tables...)
	// The capture path alone answers any origin (qits-3347, Java CaptureCorsRoute).
	return httpx.Middleware(capture.CORS(mux))
}

// Register registers every route of the service on mux: health and the
// OpenAPI document under /workspaces/q, and the route tables.
func Register(mux app.Mux, d *app.Deps, probes *health.Registry, tables ...api.Table) {
	q := http.NewServeMux()
	probes.Register(q)
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	// SmallRye's startup probe. This handler is served only once main has
	// migrated both databases, so being served is being started.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/workspaces/q/", http.StripPrefix("/workspaces", q))
	// Every refusal of the daemon sockets and the proxies is logged.
	watched := &refusal.Mux{Next: mux, Log: d.Log, Routes: []string{daemonhost.ControlSocketPath,
		daemonhost.StreamPathPrefix, daemonhost.ContainerPrefix, daemonproxy.AgentPrefix}}
	api.Register(watched, d.Auth, handlers(d), tables...)
}

// handlers are the routes implemented so far, by their patterns in api.
func handlers(d *app.Deps) map[string]http.Handler {
	h := map[string]http.Handler{}
	if d.Daemons != nil {
		h[daemonhost.ControlSocketPath] = refusal.Admitted(d.Daemons.ControlSocket())
		validate := func(next http.Handler) http.Handler { return d.Auth.Middleware()(refusal.Admitted(next)) }
		h[daemonhost.StreamPathPrefix] = d.Daemons.StreamRoute(validate)
		for pattern, proxy := range daemonproxy.New(d.Daemons, d.DB, d.Log).Routes() {
			h[pattern] = refusal.Admitted(proxy)
		}
	}
	if d.Lifecycle != nil {
		maps.Copy(h, workspaceapi.Handlers(d.Lifecycle, d.Log))
	}
	if d.Agents != nil {
		maps.Copy(h, agentapi.Handlers(d.Agents, d.Log))
	}
	if d.Branches != nil {
		maps.Copy(h, branches.Handlers(d.Branches))
	}
	if d.Reads != nil {
		maps.Copy(h, readapi.Handlers(d.Reads))
	}
	if d.Capture != nil {
		maps.Copy(h, capture.Handlers(d.Capture))
	}
	if d.Hints != nil && d.Lifecycle != nil {
		maps.Copy(h, events.Handlers(d.Hints, store.New(d.DB), d.Lifecycle.Processes, d.Lifecycle.Repositories, d.Log))
	}
	if d.Lifecycle != nil && d.Transcripts != nil {
		maps.Copy(h, sessionapi.Handlers(sessionapi.Options{DB: d.DB, Transcripts: d.Transcripts,
			Repositories: d.Lifecycle.Repositories, Log: d.Log, Prompts: &prompts.Service{DB: d.DB, Hint: promptHint(d.Hints),
				DraftMaxBytes: d.Config.Sessions.DraftMaxBytes, AttachmentMaxBytes: d.Config.Sessions.AttachmentMaxBytes}}))
	}
	if d.Waits != nil {
		maps.Copy(h, d.Waits.Handlers())
	}
	ids := &refs.Resolver{Queries: store.New(d.DB), Log: d.Log}
	if d.Agents != nil {
		ids.Projects = d.Agents.Projects
	}
	for pattern, handler := range h {
		h[pattern] = platformDesk(ids, ids.Wrap(pattern, handler))
	}
	return h
}

// platformDesk tells the handler, for a desk's request, which project is the
// platform's own, so that its delivery desk is known (qits-5058).
func platformDesk(ids *refs.Resolver, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if desk.Bound(r) && desk.HasAnyRole(r, desk.RoleDesk) {
			r = r.WithContext(desk.WithPlatform(r.Context(), ids.PlatformProject(r.Context())))
		}
		next.ServeHTTP(w, r)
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
