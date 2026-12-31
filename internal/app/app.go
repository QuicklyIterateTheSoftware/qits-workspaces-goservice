// Package app holds what every handler of the service shares. main builds
// one Deps; the tests build theirs.
package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/capture"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/events"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/feed"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/signin"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/transcripthost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// Mux is what the routes register on. *http.ServeMux is one; so is the
// recorder the OpenAPI check (contracts.CheckOpenAPI) registers them on.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Guard checks the caller's bearer and roles. *auth.Validator of
// qits-integrations-golib is one: 401 without a valid bearer, 403 with the
// wrong roles, 503 when the idp cannot be reached, and qits:system always
// admitted.
type Guard interface {
	Middleware(roles ...string) func(http.Handler) http.Handler
}

// Bus publishes events. *eventstream.Bus is one.
type Bus interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Deps is everything a handler may use.
type Deps struct {
	Config config.Config
	DB     *db.Pool
	Auth   Guard
	Bus    Bus
	Log    *slog.Logger
	// Daemons is the workspace daemons' wire: their control sockets, the
	// tunnel into them and a client for their API.
	Daemons *daemonhost.Host
	// Lifecycle is the workspace lifecycle (qits-3341): the workspace routes
	// are served when it is set.
	Lifecycle *lifecycle.Service
	// Agents is the agent machinery (qits-3344): the agent routes are served
	// when it is set.
	Agents *agents.Service
	// The routes of qits-3347, each served when it is set: branch merge,
	// cleanup, resolution and the sweep; the history, work-item and pin reads;
	// the capture ingest; and the event streams' hub (Hints), which every
	// producer of a change hint calls (the agent machinery too, qits-3344).
	Branches *branches.Service
	Reads    *readapi.Reads
	Capture  *capture.Ingest
	Hints    *events.Hub
	// Feed is the live stream of the agents that changed (qits-5603).
	Feed *feed.Feed
	// Transcripts is the store of the transcripts the daemons ship (qits-3345): the session,
	// transcript and prompt routes are served when it and Lifecycle are set.
	Transcripts *transcripthost.Store
	// Waits is the declared waits (qits-3346): the wait routes are served when it is set.
	Waits *waits.Service
	// SignIn is the container-backed harness sign-in plane and live egress login status (qits-5829).
	SignIn *signin.Service
	// Web TUI dependencies (qits-6045): ShutdownCtx terminates active browser TUI
	// sessions on server shutdown, TUIWait tracks them for clean reaping,
	// TokenCheck verifies refreshed viewer credentials (auth.Normalizer.Check),
	// TrustAnchors supplies the platform CA bundle, and TUICommand optionally
	// overrides the spawned binary/args in tests.
	ShutdownCtx  context.Context
	TUIWait      *sync.WaitGroup
	TokenCheck   func(ctx context.Context, authorization string) (string, *auth.Claims, error)
	TrustAnchors func() string
	TUICommand   func(agentID string) (string, []string)
}

// Problem is the error body: a message, and a code where the refusal has a
// name.
type Problem = apigen.APIError

// JSON writes v as a JSON response with status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
