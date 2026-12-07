package gitmirror

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The ConfiguredGitHostAddressTest cases of Java's domain module.

func lookupOne(id, projectID, name string) RepositoryLookup {
	return func(_ context.Context, repoID string) (string, string, error) {
		if repoID != id {
			return "", "", errors.New("not in the repository registry")
		}
		return projectID, name, nil
	}
}

func TestComposesThePublicProjectScopedRoute(t *testing.T) {
	h := HostRemotes{BaseURL: "https://githost.qits.test.wohlben.eu", Lookup: lookupOne("row-uuid-123", "qits", "qits-workspaces")}
	if got := must(h.FetchURL(context.Background(), "row-uuid-123")); got != "https://githost.qits.test.wohlben.eu/git/qits/qits-workspaces" {
		t.Fatalf("got %q", got)
	}
}

func TestReadAndWriteAddressesAreTheSame(t *testing.T) {
	h := HostRemotes{BaseURL: "https://githost.qits.test.wohlben.eu", Lookup: lookupOne("row-uuid-123", "qits", "qits-workspaces")}
	ctx := context.Background()
	if must(h.FetchURL(ctx, "row-uuid-123")) != must(h.PushURL(ctx, "row-uuid-123")) {
		t.Fatal("the two addresses differ")
	}
}

func TestTrimsTrailingSlashesOnTheHost(t *testing.T) {
	h := HostRemotes{BaseURL: "https://githost.qits.test.wohlben.eu///", Lookup: lookupOne("r1", "qits", "qits-projects")}
	if got := must(h.FetchURL(context.Background(), "r1")); got != "https://githost.qits.test.wohlben.eu/git/qits/qits-projects" {
		t.Fatalf("got %q", got)
	}
}

func TestFailsWhenTheRepositoryIsNotInTheRegistry(t *testing.T) {
	h := HostRemotes{BaseURL: "https://githost.qits.test.wohlben.eu", Lookup: lookupOne("other", "qits", "x")}
	_, err := h.FetchURL(context.Background(), "missing")
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("the failure names the id: %v", err)
	}
}

// Falling back to /git/<repoId> would only meet the git host's 403.
func TestFailsRatherThanFallBackToTheUUIDRouteWhenTheNameIsMissing(t *testing.T) {
	h := HostRemotes{BaseURL: "https://githost.qits.test.wohlben.eu", Lookup: lookupOne("r1", "", "")}
	if _, err := h.FetchURL(context.Background(), "r1"); err == nil {
		t.Fatal("a nameless repository was addressed")
	}
}

type staticTokens struct {
	token string
	err   error
}

func (s staticTokens) Token(context.Context) (string, error) { return s.token, s.err }

func TestTheBearerComesFromTheTokenSourceAndALineBreakIsRefused(t *testing.T) {
	ctx := context.Background()
	if got := must(HostRemotes{Tokens: staticTokens{token: "abc"}}.Bearer(ctx)); got != "abc" {
		t.Fatalf("got %q", got)
	}
	if got := must(HostRemotes{}.Bearer(ctx)); got != "" {
		t.Fatalf("no source gave %q", got)
	}
	if _, err := (HostRemotes{Tokens: staticTokens{token: "abc\r\nX: y"}}).Bearer(ctx); err == nil || strings.Contains(err.Error(), "abc") {
		t.Fatalf("got %v", err)
	}
}
