package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strconv"

	"go.opentelemetry.io/otel/trace"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
)

// FillToggle is the toggle of qits-toggles that has new placements filled from the node's git mirror
// (qits-5400). It goes once its default is on.
const FillToggle = "workspaces-fill-from-mirror"

// FillSubject is what a USER rule of FillToggle names a workspace by. The agent scheduler makes the
// workspaces, for whichever agent waits, so there is no person to ask for.
func FillSubject(rowID int64) string { return "workspace-" + strconv.FormatInt(rowID, 10) }

// ToggleOptions are those of FillToggle's client: no answer is kept, so that a change works at once.
func ToggleOptions(tokens toggles.TokenSource) toggles.Options {
	return toggles.Options{Tokens: tokens, HTTP: httpx.NewClient(nil), CacheFor: -1,
		OnBehalfOf: func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf }}
}

// FillsFromMirror asks FillToggle for a workspace. Without an answer it is off: a new workspace is then
// made as before.
func FillsFromMirror(c *toggles.Client) func(ctx context.Context, rowID int64) bool {
	return func(ctx context.Context, rowID int64) bool {
		return c.BoolOr(askedFor(ctx, FillSubject(rowID)), FillToggle, false)
	}
}

// askedFor is ctx for a question about subject. It is a chain of its own: qits-toggles gives one chain the
// same answer for an hour, and a pass of the scheduler or a request may have asked for another subject.
func askedFor(ctx context.Context, subject string) context.Context {
	origin := make([]byte, 16)
	_, _ = rand.Read(origin)
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	return httpx.With(ctx, httpx.Incoming{OnBehalfOf: subject, OriginTraceID: hex.EncodeToString(origin)})
}
