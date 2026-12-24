package gitmirror

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Remotes says where a repository answers as a git remote, and with which
// bearer. It is Java's GitRemotes.
//
// FetchURL and PushURL are one string in a deployment. They are two methods
// because PushURL is asked once, right before a push: a test can stage a
// second writer there. Reads never ask PushURL.
type Remotes interface {
	// FetchURL is the remote ls-remote and the mirror's fetch read from.
	FetchURL(ctx context.Context, repoID string) (string, error)
	// PushURL is the remote a push goes to, asked once per push.
	PushURL(ctx context.Context, repoID string) (string, error)
	// Bearer is the token for an http(s) remote. "" means none; the mirror
	// then refuses to call an http(s) remote.
	Bearer(ctx context.Context) (string, error)
}

// TokenSource gives the service's own bearer. *auth.ClientCredentials of
// qits-integrations-golib is one.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// RepositoryLookup turns a repository row id into its project's slug and name,
// which the git host's public route is addressed by.
type RepositoryLookup func(ctx context.Context, repoID string) (project, name string, err error)

// HostRemotes is the platform's Remotes, Java's ConfiguredGitHostAddress:
// <BaseURL>/git/<projectSlug>/<name>, with the service's own bearer.
//
// The public route, never /git/<repoId>: qits-githost answers that one 403
// to everyone but qits-projects.
type HostRemotes struct {
	// BaseURL is qits.githost.url: scheme, host and port, no path, for
	// example https://githost.qits.<domain>.
	BaseURL string
	Lookup  RepositoryLookup
	Tokens  TokenSource
}

// FetchURL builds the public route. It fails, naming the id, when the lookup
// does not know the repository or answers without a project slug and a name.
func (h HostRemotes) FetchURL(ctx context.Context, repoID string) (string, error) {
	project, name, err := h.Lookup(ctx, repoID)
	if err != nil {
		return "", fmt.Errorf("cannot address repository %s on the git host: %w", repoID, err)
	}
	if strings.TrimSpace(project) == "" || strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("cannot address repository %s on the git host: the registry answered without a project slug and name, so the public /git/<projectSlug>/<repoName> route cannot be built", repoID)
	}
	return strings.TrimRight(strings.TrimSpace(h.BaseURL), "/") + "/git/" + project + "/" + name, nil
}

// PushURL is FetchURL: one address, so reads and writes cannot drift apart.
func (h HostRemotes) PushURL(ctx context.Context, repoID string) (string, error) {
	return h.FetchURL(ctx, repoID)
}

// Bearer asks the token source. A token holding a line break is refused: it
// would end the header.
func (h HostRemotes) Bearer(ctx context.Context) (string, error) {
	if h.Tokens == nil {
		return "", nil
	}
	token, err := h.Tokens.Token(ctx)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(token, "\r\n") {
		return "", errors.New("the token holds a line break")
	}
	return strings.TrimSpace(token), nil
}
