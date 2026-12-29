// Package feed is what GET /workspaces/api/live tells (qits-5603): the ids of
// the agents that changed, at most once a second. listAgents and getAgent
// answer what they are now, so whoever hears an id reads again.
//
// It is for open pages. What another part or a person acts on later goes to
// qits-events. Nothing is kept: a reader reads everything after each ready.
package feed

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// KindAgents is the frame with the ids of the agents that changed: their row,
// a wait of theirs, or the workspace they are in.
const KindAgents = "agents"

// Feed tells the open streams. A nil Feed has none and tells nobody.
type Feed struct{ hub *live.Hub }

// New is a feed whose streams end with ctx, the service's own: no deployment
// waits for an open page.
func New(ctx context.Context, log *slog.Logger) *Feed {
	return &Feed{hub: live.NewHub(ctx, live.Options{Log: log})}
}

// AgentsChanged tells that these agents changed. Call it after the commit. It
// reads nothing and waits for nobody.
func (f *Feed) AgentsChanged(ids ...string) {
	if f != nil {
		f.hub.Touch(KindAgents, nil, ids...)
	}
}

// API serves the stream.
type API struct {
	Feed *Feed
	Log  *slog.Logger
}

// StreamLive answers GET /workspaces/api/live. Its roles are those of
// listAgents, which shows each of them every agent, so every reader hears of
// every agent too.
func (a API) StreamLive(w http.ResponseWriter, r *http.Request) {
	err := a.serve(w, r)
	switch {
	case err == nil:
	case errors.Is(err, live.ErrTooMany), errors.Is(err, live.ErrClosed):
		calls.Write(w, http.StatusServiceUnavailable, apigen.APIError{
			Message: "No live stream now: " + strings.TrimPrefix(err.Error(), "live: ") + ". Dial again."})
	default:
		calls.Write(w, http.StatusInternalServerError, calls.Failed(a.Log, "the live stream failed")(r, err))
	}
}

func (a API) serve(w http.ResponseWriter, r *http.Request) error {
	if a.Feed == nil {
		return live.ErrClosed
	}
	sub := live.Subscription{Sees: func(f live.Frame) bool { return f.Kind == KindAgents }}
	if c := auth.ClaimsFrom(r.Context()); c != nil && c.ExpiresAt != nil {
		sub.Until = c.ExpiresAt.Time
	}
	return a.Feed.hub.Serve(w, r, sub)
}
