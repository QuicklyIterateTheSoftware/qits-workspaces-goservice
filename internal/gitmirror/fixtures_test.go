package gitmirror

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestMain gives every git the tests start an empty home, so a developer's
// ~/.gitconfig cannot change what the fixtures or the mirror do.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "gitmirror-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// localBares is the test Remotes: repository ids mapped to local bares. It
// counts FetchURL and PushURL apart, which proves a read never asks for the
// push URL.
type localBares struct {
	mu        sync.Mutex
	bares     map[string]string
	fetchURLs atomic.Int32
	pushURLs  atomic.Int32
}

func newLocalBares() *localBares { return &localBares{bares: map[string]string{}} }

func (l *localBares) register(repoID, bare string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bares[repoID] = bare
}

func (l *localBares) url(repoID string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	bare, ok := l.bares[repoID]
	if !ok {
		return "", fmt.Errorf("no bare registered for %s", repoID)
	}
	return bare, nil
}

func (l *localBares) FetchURL(_ context.Context, repoID string) (string, error) {
	l.fetchURLs.Add(1)
	return l.url(repoID)
}

func (l *localBares) PushURL(_ context.Context, repoID string) (string, error) {
	l.pushURLs.Add(1)
	return l.url(repoID)
}

func (l *localBares) Bearer(context.Context) (string, error) { return "", nil }

// newBare makes <dir>/<name>.git with main (two commits) and feature, forked
// before main's second commit.
func newBare(t *testing.T, dir, name string) string {
	t.Helper()
	bare := filepath.Join(dir, name+".git")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "--bare", "-q", "-b", "main", bare)
	// Push options are off by default for a local receive-pack, and a push
	// with --push-option fails against a server that does not offer them.
	git(t, bare, "config", "receive.advertisePushOptions", "true")
	work := t.TempDir()
	git(t, work, "init", "-q", "-b", "main")
	git(t, work, "remote", "add", "origin", bare)
	commitFile(t, work, "README.md", "# fixture\n", "initial commit")
	git(t, work, "push", "-q", "origin", "main")
	git(t, work, "switch", "-q", "-c", "feature")
	commitFile(t, work, "feature.txt", "feature side\n", "feature commit")
	git(t, work, "push", "-q", "origin", "feature")
	git(t, work, "switch", "-q", "main")
	commitFile(t, work, "main.txt", "main side\n", "second main commit")
	git(t, work, "push", "-q", "origin", "main")
	return bare
}

// commitOnBranch commits a file onto a branch of a bare, through a clone.
func commitOnBranch(t *testing.T, bare, branch, file, content, message string) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(work), "clone", "-q", bare, work)
	git(t, work, "switch", "-q", branch)
	commitFile(t, work, file, content, message)
	git(t, work, "push", "-q", "origin", branch)
}

func commitFile(t *testing.T, work, file, content, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", file)
	git(t, work, "commit", "-q", "-m", message)
}

func refIn(t *testing.T, repo, rev string) string {
	t.Helper()
	return strings.TrimSpace(git(t, repo, "rev-parse", rev))
}

func refsOf(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(git(t, repo, "for-each-ref", "--format=%(refname)"))
}

// git runs a fixture git with a fixed identity and no user or system config.
func git(t *testing.T, dir string, args ...string) string {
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

// newMirrors is a registry over remotes under a fresh root.
func newMirrors(t *testing.T, remotes Remotes, freshness time.Duration, causation func(context.Context) string) *Mirrors {
	t.Helper()
	m, err := New(Options{
		Root:           filepath.Join(t.TempDir(), "workspaces-data"),
		Remotes:        remotes,
		NetworkTimeout: 60 * time.Second,
		Freshness:      freshness,
		Causation:      causation,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// must is v, or a panic (a failed test) on err. A panic, because Go cannot
// pass a (value, error) call to a function that also takes t.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
