package lifecycle

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/trace"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-integrations-golib/toggles"
)

// AgyTermsToggle is the toggle of qits-toggles with which the platform's owner says that they have accepted
// Antigravity's terms (qits-5626). It is a setting that stays. The data use is no part of it: Antigravity keeps that in
// the Google account.
const AgyTermsToggle = "workspaces-agy-terms-accepted"

// agyTermsSubject is whom the question is about: the platform, as there is one owner.
const agyTermsSubject = "platform"

// agyTermsPatience bounds the question: an agent start does not wait for qits-toggles.
const agyTermsPatience = time.Second

// AgyTermsOptions are those of AgyTermsToggle's client: no answer is kept, so that a change works at once.
func AgyTermsOptions(tokens toggles.TokenSource) toggles.Options {
	return toggles.Options{
		Tokens:     tokens,
		HTTP:       httpx.NewClient(nil),
		CacheFor:   -1,
		Timeout:    agyTermsPatience,
		OnBehalfOf: func(ctx context.Context) string { return httpx.From(ctx).OnBehalfOf },
	}
}

// AgyTermsAccepted asks AgyTermsToggle, with AgyTermsOptions' client. Without an answer nothing was accepted.
func AgyTermsAccepted(c *toggles.Client, log *slog.Logger) func(ctx context.Context) bool {
	return func(ctx context.Context) bool {
		on, err := c.Bool(askedFor(ctx, agyTermsSubject), AgyTermsToggle)
		if err != nil {
			log.Warn("qits-toggles was not heard; Antigravity's terms count as not accepted", "toggle", AgyTermsToggle, "error", err)
		}
		return err == nil && on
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
