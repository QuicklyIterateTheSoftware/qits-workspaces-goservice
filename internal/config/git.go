package config

import (
	"fmt"
	"strings"
	"time"
)

// DefaultGitCacheDir is the separate volume for internal git mirrors and
// worktrees, excluded from backups (qits-6000).
const DefaultGitCacheDir = "/git-cache"

// Git is how the service reaches the git host for branch merge, cleanup and
// the sweep (qits-3347): the Java qits.githost.url, qits.workspaces.data-dir,
// qits.git.author-* and qits.workspace.git.* settings.
type Git struct {
	// HostURL is the git host's origin (QITS_GITHOST_URL, default
	// https://githost.qits.<domain>).
	HostURL string
	// CacheDir holds the mirrors and their worktrees, under mirrors/ and
	// worktrees/ (QITS_WORKSPACES_GIT_CACHE_DIR, default DefaultGitCacheDir).
	CacheDir string
	// DataDir is the service's data directory (QITS_WORKSPACES_DATA_DIR,
	// default DefaultDataDir), kept so startup can remove any legacy
	// mirrors/ and worktrees/ left there before the split (qits-6000).
	DataDir string
	// AuthorName and AuthorEmail are who merge commits are by
	// (QITS_GIT_AUTHOR_NAME, _EMAIL, default qits <qits@local>).
	AuthorName, AuthorEmail string
	// NetworkTimeout bounds one call to the git host
	// (QITS_WORKSPACES_GIT_NETWORK_TIMEOUT, default 120s).
	NetworkTimeout time.Duration
	// Freshness is how long a fetched mirror is trusted for a screen
	// (QITS_WORKSPACES_GIT_MIRROR_FRESHNESS, default 5s).
	Freshness time.Duration
}

func loadGit(domain string) (Git, error) {
	g := Git{
		CacheDir:    get("QITS_WORKSPACES_GIT_CACHE_DIR", DefaultGitCacheDir),
		DataDir:     get("QITS_WORKSPACES_DATA_DIR", DefaultDataDir),
		AuthorName:  get("QITS_GIT_AUTHOR_NAME", "qits"),
		AuthorEmail: get("QITS_GIT_AUTHOR_EMAIL", "qits@local"),
	}
	var err error
	if g.HostURL, err = origin("QITS_GITHOST_URL", "githost", domain); err != nil {
		return g, err
	}
	for _, v := range []string{g.AuthorName, g.AuthorEmail} {
		if strings.ContainsAny(v, "\r\n\x00<>") {
			return g, fmt.Errorf("QITS_GIT_AUTHOR_NAME and _EMAIL hold no line breaks and no angle brackets")
		}
	}
	if g.NetworkTimeout, err = duration("QITS_WORKSPACES_GIT_NETWORK_TIMEOUT", 120*time.Second); err != nil {
		return g, err
	}
	if g.Freshness, err = duration("QITS_WORKSPACES_GIT_MIRROR_FRESHNESS", 5*time.Second); err != nil {
		return g, err
	}
	return g, nil
}
