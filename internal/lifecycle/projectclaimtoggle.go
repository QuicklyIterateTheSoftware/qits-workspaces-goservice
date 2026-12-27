package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/toggles"
)

// ProjectClaimToggle is the toggle of qits-toggles that has new tokens minted without the claim project
// (qits-5404). It goes once its default is on.
const ProjectClaimToggle = "workspaces-tokens-without-project"

// The kinds of tokens, which a USER rule of ProjectClaimToggle names.
const (
	TokenWork      = "work"       // an agent dispatched on an item
	TokenAdhoc     = "adhoc"      // a person's own agent, an admin one too
	TokenRoom      = "room"       // a refinement session
	TokenUIBuilder = "ui-builder" // a project's named agent
	TokenDeveloper = "developer"  // a standing agent, whatever its name
	TokenContainer = "container"  // a workspace container, not an agent
	TokenDesk      = "desk"       // the delivery desk, and a desk session
)

// projectClaimPatience bounds the question: a mint does not wait for qits-toggles.
const projectClaimPatience = time.Second

// WithoutProject tells whether a token of the kind that is minted now names no project. nil: each names it.
type WithoutProject func(ctx context.Context, kind string) bool

// For is the answer for the kind.
func (w WithoutProject) For(ctx context.Context, kind string) bool { return w != nil && w(ctx, kind) }

// ProjectClaimOptions are those of ProjectClaimToggle's client.
func ProjectClaimOptions(tokens toggles.TokenSource) toggles.Options {
	o := ToggleOptions(tokens)
	o.Timeout = projectClaimPatience
	return o
}

// TokensWithoutProject asks ProjectClaimToggle for the kind. Without an answer the token names its project,
// as before.
func TokensWithoutProject(c *toggles.Client, log *slog.Logger) WithoutProject {
	return func(ctx context.Context, kind string) bool {
		on, err := c.Bool(askedFor(ctx, kind), ProjectClaimToggle)
		if err != nil {
			log.Warn("qits-toggles was not heard; the token names its project", "toggle", ProjectClaimToggle, "kind", kind, "error", err)
		}
		return err == nil && on
	}
}
