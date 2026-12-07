// Package branchestest is the git fixtures of the branch tests (qits-3347):
// local bare repositories standing in for the git host, and the mirrors over
// them.
package branchestest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
)

// IsolateGit keeps a developer's git configuration away from the git the
// tests start, the fixtures' and the mirrors' alike. It leaves HOME alone:
// the embedded Postgres finds its settings there. Call it in TestMain.
func IsolateGit() {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
}

// Bares is the test gitmirror.Remotes: repository ids mapped to local bares.
// An id with no bare fails, as a repository the git host does not know.
type Bares struct {
	mu    sync.Mutex
	bares map[string]string
}

// Register maps a repository id to a bare.
func (b *Bares) Register(repoID, bare string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bares == nil {
		b.bares = map[string]string{}
	}
	b.bares[repoID] = bare
}

func (b *Bares) url(repoID string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	bare, ok := b.bares[repoID]
	if !ok {
		return "", fmt.Errorf("the git host knows no repository %s", repoID)
	}
	return bare, nil
}

func (b *Bares) FetchURL(_ context.Context, repoID string) (string, error) { return b.url(repoID) }
func (b *Bares) PushURL(_ context.Context, repoID string) (string, error)  { return b.url(repoID) }
func (b *Bares) Bearer(context.Context) (string, error)                    { return "", nil }

// Mirrors is a mirror registry over bares under a fresh root, with no
// freshness window: every read sees the bare as it is.
func Mirrors(t testing.TB, bares *Bares) *gitmirror.Mirrors {
	t.Helper()
	m, err := gitmirror.New(gitmirror.Options{Root: filepath.Join(t.TempDir(), "workspaces-data"), Remotes: bares,
		NetworkTimeout: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Origin makes <dir>/<name>.git as the Java fixtures' origin: master with two
// commits, feature forked after the first with a commit of its own
// (unmerged), and merged-work at master's tip (fully merged).
func Origin(t testing.TB, name string) string {
	t.Helper()
	dir := t.TempDir()
	bare := filepath.Join(dir, name+".git")
	Git(t, dir, "init", "--bare", "-q", "-b", "master", bare)
	work := filepath.Join(dir, "work")
	Git(t, dir, "init", "-q", "-b", "master", work)
	Git(t, work, "remote", "add", "origin", bare)
	CommitFile(t, work, "README.md", "# fixture\n", "initial commit")
	Git(t, work, "push", "-q", "origin", "master")
	Git(t, work, "switch", "-q", "-c", "feature")
	CommitFile(t, work, "feature.txt", "feature side\n", "feature commit")
	Git(t, work, "push", "-q", "origin", "feature")
	Git(t, work, "switch", "-q", "master")
	CommitFile(t, work, "main.txt", "main side\n", "second master commit")
	Git(t, work, "push", "-q", "origin", "master")
	Git(t, bare, "branch", "-f", "merged-work", "master")
	return bare
}

// CommitOn commits a file onto a branch of a bare through a fresh clone,
// making the branch at from when it does not exist yet.
func CommitOn(t testing.TB, bare, branch, from, file, content string) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "clone")
	Git(t, filepath.Dir(work), "clone", "-q", bare, work)
	if strings.TrimSpace(Git(t, bare, "branch", "--list", branch)) == "" {
		Git(t, work, "switch", "-q", "-c", branch, "origin/"+from)
	} else {
		Git(t, work, "switch", "-q", branch)
	}
	CommitFile(t, work, file, content, "change "+file+" on "+branch)
	Git(t, work, "push", "-q", "origin", branch)
}

// CommitFile writes and commits a file in a work tree.
func CommitFile(t testing.TB, work, file, content, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	Git(t, work, "add", file)
	Git(t, work, "commit", "-q", "-m", message)
}

// Branches is the bare's branch names, one per line, sorted.
func Branches(t testing.TB, bare string) []string {
	t.Helper()
	out := strings.TrimSpace(Git(t, bare, "for-each-ref", "--format=%(refname:short)", "refs/heads"))
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// Sha is a revision of the bare.
func Sha(t testing.TB, bare, rev string) string {
	t.Helper()
	return strings.TrimSpace(Git(t, bare, "rev-parse", rev))
}

// Git runs a fixture git with a fixed identity and no user or system config.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=qits-test", "GIT_AUTHOR_EMAIL=qits-test@local",
		"GIT_COMMITTER_NAME=qits-test", "GIT_COMMITTER_EMAIL=qits-test@local",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
