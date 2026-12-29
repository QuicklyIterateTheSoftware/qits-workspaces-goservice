package lifecycle

import (
	"context"
	"log/slog"
	"time"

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

// AgyTermsOptions are those of AgyTermsToggle's client.
func AgyTermsOptions(tokens toggles.TokenSource) toggles.Options {
	o := ToggleOptions(tokens)
	o.Timeout = agyTermsPatience
	return o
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
