// Package gitmirror is the service's git: one private mirror per repository,
// fetched from the git host over HTTP, and every ref change made by a push
// back to it. It is the Java module gitmirror of qits-workspaces-service,
// running the git command line.
//
// Three kinds of call, as in Java:
//
//   - Wire reads (RemoteBranchSha, RemoteBranches): ls-remote against the git
//     host. They decide whether a branch exists, so a stale mirror can never
//     answer "gone".
//   - Local reads (Resolve, IsAncestor, AheadBehind, PreviewMerge): in the
//     mirror; the caller refreshes it first.
//   - Writes: pushes only, from the mirror or from a Worktree.
//
// The bearer never reaches argv, logs or errors: it goes to git as
// environment config, bound to the git host (http.<host>/.extraHeader), and
// only for an http(s) remote. A redirect is not followed.
package gitmirror

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Options configure Mirrors. Every value is plain: the caller reads them
// from its configuration.
type Options struct {
	// Root is the service's own data directory (qits.workspaces.data-dir).
	// Mirrors live in <Root>/mirrors/<repoId>.git, worktrees in
	// <Root>/worktrees/<repoId>/.
	Root    string
	Remotes Remotes
	// NetworkTimeout bounds every call to the git host: clone, fetch,
	// ls-remote and push (qits.workspace.git.network-timeout-ms, Java
	// default 120 s). 0 means no bound; do not ship that.
	NetworkTimeout time.Duration
	// Freshness is how long Refresh trusts a fetched mirror
	// (qits.workspace.git.mirror-freshness-ms, Java default 5 s). 0 means
	// every Refresh fetches.
	Freshness time.Duration
	// Causation names what caused a push, asked once per push. "" or a
	// value that is not a UUID sends no header. Nil means never.
	Causation func(ctx context.Context) string
}

// Mirrors is the registry: one Mirror per repository id, all under Root.
// It is safe for concurrent use.
type Mirrors struct {
	opts    Options
	root    string
	cli     Cli
	mu      sync.Mutex
	mirrors map[string]*Mirror
}

// New builds the registry. Nothing is cloned until a caller needs objects.
func New(opts Options) (*Mirrors, error) {
	if opts.Remotes == nil {
		return nil, errors.New("gitmirror: no remotes")
	}
	if strings.TrimSpace(opts.Root) == "" {
		return nil, errors.New("gitmirror: no root directory")
	}
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, err
	}
	if opts.Causation == nil {
		opts.Causation = func(context.Context) string { return "" }
	}
	return &Mirrors{opts: opts, root: root, mirrors: map[string]*Mirror{}}, nil
}

// Root is where the mirrors live.
func (m *Mirrors) Root() string { return m.root }

// Of is the mirror of a repository. Cheap: nothing is cloned yet. An id that
// is empty or could leave Root is an *Error.
func (m *Mirrors) Of(repoID string) (*Mirror, error) {
	if strings.TrimSpace(repoID) == "" {
		return nil, fail("A mirror needs a repository id", nil)
	}
	if repoID == "." || repoID == ".." || strings.ContainsAny(repoID, `/\`) {
		return nil, fail(fmt.Sprintf("%q is not a repository id", repoID), nil)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if mirror, ok := m.mirrors[repoID]; ok {
		return mirror, nil
	}
	mirror := &Mirror{
		set:          m,
		repoID:       repoID,
		gitDir:       filepath.Join(m.root, "mirrors", repoID+".git"),
		worktreeRoot: filepath.Join(m.root, "worktrees", repoID),
	}
	m.mirrors[repoID] = mirror
	return mirror, nil
}

// Mirror is one repository's local mirror and every git operation on it.
type Mirror struct {
	set          *Mirrors
	repoID       string
	gitDir       string
	worktreeRoot string

	fetchMu   sync.Mutex
	fetchedAt atomic.Int64 // unix nanoseconds of the last good fetch; 0 means stale
}

// RepoID is the repository's id.
func (m *Mirror) RepoID() string { return m.repoID }

// GitDir is the mirror's bare git directory.
func (m *Mirror) GitDir() string { return m.gitDir }

// --- the mirror's life ---

// Refresh fetches when the mirror is older than the freshness window, and
// clones it first when it is absent.
func (m *Mirror) Refresh(ctx context.Context) error {
	if isDir(m.gitDir) && time.Since(time.Unix(0, m.fetchedAt.Load())) < m.set.opts.Freshness {
		return nil
	}
	return m.RefreshNow(ctx)
}

// RefreshNow fetches whatever the window says, cloning first when the mirror
// is absent. Every flow about to write calls it. Clones and fetches of one
// repository run one at a time.
func (m *Mirror) RefreshNow(ctx context.Context) error {
	m.fetchMu.Lock()
	defer m.fetchMu.Unlock()
	var err error
	if !isDir(m.gitDir) {
		err = m.cloneMirror(ctx)
	} else {
		err = m.fetch(ctx)
	}
	if err != nil {
		return err
	}
	m.fetchedAt.Store(time.Now().UnixNano())
	return nil
}

// MarkStale makes the next Refresh fetch. An accepted push calls it: the
// host has moved a ref the mirror cannot know about.
func (m *Mirror) MarkStale() { m.fetchedAt.Store(0) }

func (m *Mirror) cloneMirror(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(m.gitDir), 0o755); err != nil {
		return fail("Could not create the mirror directory "+filepath.Dir(m.gitDir), err)
	}
	url, err := m.set.opts.Remotes.FetchURL(ctx, m.repoID)
	if err != nil {
		return fail("Could not clone the mirror of "+m.repoID, err)
	}
	// --mirror sets refs/*:refs/* as the fetch refspec, so branches and
	// tags stay the host's: the release flow's "does this tag exist" needs
	// the tags.
	res, err := m.wire(ctx, "Could not clone the mirror of "+m.repoID, "", "clone", "--mirror", "--quiet", "--end-of-options", url, m.gitDir)
	if err != nil {
		_ = os.RemoveAll(m.gitDir)
		return err
	}
	if res.ExitCode != 0 {
		// A half-written directory would make the next try fetch, and fail
		// in a worse way.
		_ = os.RemoveAll(m.gitDir)
		return fail(fmt.Sprintf("Could not clone the mirror of %s: %s", m.repoID, res.Output), nil)
	}
	return nil
}

func (m *Mirror) fetch(ctx context.Context) error {
	url, err := m.set.opts.Remotes.FetchURL(ctx, m.repoID)
	if err != nil {
		return fail("Could not fetch the mirror of "+m.repoID, err)
	}
	res, err := m.wire(ctx, "Could not fetch the mirror of "+m.repoID, m.gitDir, "fetch", "--prune", "--quiet", "--end-of-options", url, "+refs/*:refs/*")
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fail(fmt.Sprintf("Could not fetch the mirror of %s: %s", m.repoID, res.Output), nil)
	}
	return nil
}

// --- wire reads ---

// RemoteBranchSha is the sha the git host holds for a branch, or "" when it
// has no such branch (or the name is empty or starts with "-"). It asks the
// host, never the mirror: "the branch is gone" abandons a workspace.
func (m *Mirror) RemoteBranchSha(ctx context.Context, branch string) (string, error) {
	if strings.TrimSpace(branch) == "" || strings.HasPrefix(branch, "-") {
		return "", nil
	}
	if err := checkRefName("branch", branch); err != nil {
		return "", err
	}
	url, err := m.set.opts.Remotes.FetchURL(ctx, m.repoID)
	if err != nil {
		return "", fail(fmt.Sprintf("Could not read %s of %s", branch, m.repoID), err)
	}
	res, err := m.wire(ctx, fmt.Sprintf("Could not read %s of %s", branch, m.repoID), "",
		"ls-remote", "--heads", "--end-of-options", url, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fail(fmt.Sprintf("Could not read '%s' of %s: %s", branch, m.repoID, res.Output), nil)
	}
	for _, line := range strings.Split(res.Output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, "\trefs/heads/"+branch) {
			return line[:strings.IndexByte(line, '\t')], nil
		}
	}
	return "", nil
}

// RemoteHasBranch reports whether the git host has the branch.
func (m *Mirror) RemoteHasBranch(ctx context.Context, branch string) (bool, error) {
	sha, err := m.RemoteBranchSha(ctx, branch)
	return sha != "", err
}

// RemoteBranches is every branch the git host holds, short names.
func (m *Mirror) RemoteBranches(ctx context.Context) ([]string, error) {
	what := "Could not list the branches of " + m.repoID
	url, err := m.set.opts.Remotes.FetchURL(ctx, m.repoID)
	if err != nil {
		return nil, fail(what, err)
	}
	res, err := m.wire(ctx, what, "", "ls-remote", "--heads", "--end-of-options", url)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fail(what+": "+res.Output, nil)
	}
	branches := []string{}
	for _, line := range strings.Split(res.Output, "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, "\trefs/heads/"); i >= 0 {
			branches = append(branches, line[i+len("\trefs/heads/"):])
		}
	}
	return branches, nil
}

// --- local reads: the caller refreshes first ---

// Resolve is the sha a revision names in the mirror, or "" when it names
// nothing there.
func (m *Mirror) Resolve(ctx context.Context, rev string) (string, error) {
	if err := checkRev(rev); err != nil {
		return "", err
	}
	res, err := m.local(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", rev)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", nil
	}
	return strings.TrimSpace(res.Output), nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func (m *Mirror) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if err := checkRevs(ancestor, descendant); err != nil {
		return false, err
	}
	res, err := m.local(ctx, "merge-base", "--is-ancestor", "--end-of-options", ancestor, descendant)
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

// AheadBehind is how far branch is ahead of and behind parent, both named
// as in the mirror. Unknown when git cannot resolve one of them.
func (m *Mirror) AheadBehind(ctx context.Context, parent, branch string) (AheadBehind, error) {
	if err := checkRevs(parent, branch); err != nil {
		return Unknown(), err
	}
	if strings.Contains(parent, "..") || strings.Contains(branch, "..") {
		return Unknown(), fail("A side of an ahead/behind count cannot itself be a range", nil)
	}
	// `--left-right --count A...B` prints "<behind>\t<ahead>".
	res, err := m.local(ctx, "rev-list", "--left-right", "--count", "--end-of-options", parent+"..."+branch)
	if err != nil {
		return Unknown(), err
	}
	if res.ExitCode != 0 {
		return Unknown(), nil
	}
	parts := strings.Fields(res.Output)
	if len(parts) != 2 {
		return Unknown(), nil
	}
	behind, err1 := strconv.Atoi(parts[0])
	ahead, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return Unknown(), nil
	}
	return counts(ahead, behind), nil
}

// PreviewMerge is the real three-way merge of source into target, in the
// object store with no worktree (merge-tree --write-tree). Exit 1 is a
// conflict, an answer; any other failure is an *Error.
func (m *Mirror) PreviewMerge(ctx context.Context, target, source string) (MergeOutcome, error) {
	if err := checkRevs(target, source); err != nil {
		return MergeOutcome{}, err
	}
	res, err := m.local(ctx, "merge-tree", "--write-tree", "--name-only", "--end-of-options", target, source)
	if err != nil {
		return MergeOutcome{}, err
	}
	switch res.ExitCode {
	case 0:
		return MergeOutcome{Clean: true, ConflictedPaths: []string{}, Output: res.Output}, nil
	case 1:
		return MergeOutcome{ConflictedPaths: conflictedFiles(res.Output), Output: res.Output}, nil
	}
	return MergeOutcome{}, fail(fmt.Sprintf("Could not preview merging '%s' into '%s' [%d]: %s",
		source, target, res.ExitCode, res.Output), nil)
}

// conflictedFiles reads a conflicted `merge-tree --write-tree --name-only`:
// the lines between the tree id and the first blank line.
func conflictedFiles(output string) []string {
	lines := strings.Split(output, "\n")
	files := []string{}
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "" {
			break
		}
		files = append(files, strings.TrimSpace(line))
	}
	return files
}

// --- writes: every one a push ---

// Push pushes from the mirror. A refusal is an answer (Accepted false); a
// push that could not happen is an *Error.
func (m *Mirror) Push(ctx context.Context, spec PushSpec) (PushOutcome, error) {
	return m.push(ctx, m.gitDir, spec)
}

// push is where every push is built, from the mirror or a worktree, and so
// the one place the causation header is added.
func (m *Mirror) push(ctx context.Context, dir string, spec PushSpec) (PushOutcome, error) {
	what := "The push to " + m.repoID + " failed"
	if err := checkSpec(spec); err != nil {
		return PushOutcome{}, err
	}
	url, err := m.set.opts.Remotes.PushURL(ctx, m.repoID)
	if err != nil {
		return PushOutcome{}, fail(what, err)
	}
	var args []string
	if header := causeHeaderFor(hostOf(url), m.set.opts.Causation(ctx)); header != "" {
		args = append(args, "-c", header)
	}
	args = append(args, "push", "--porcelain")
	for _, option := range spec.Options {
		args = append(args, "--push-option="+option)
	}
	if spec.Atomic {
		args = append(args, "--atomic")
	}
	for _, ref := range spec.Refs {
		if ref.Expected != "" {
			args = append(args, "--force-with-lease="+ref.Destination+":"+ref.Expected)
		}
	}
	args = append(args, "--end-of-options", url)
	for _, ref := range spec.Refs {
		args = append(args, ref.refspec())
	}
	res, err := m.wire(ctx, what, dir, args...)
	if err != nil {
		return PushOutcome{}, err
	}
	if res.ExitCode == 0 {
		m.MarkStale()
		return PushOutcome{Accepted: true, Output: res.Output}, nil
	}
	return PushOutcome{Output: res.Output}, nil
}

// CreateBranch pushes refs/heads/<from> as refs/heads/<branch>. By name,
// not sha: the mirror was just refreshed, and an old tip would be refused
// rather than brought back.
func (m *Mirror) CreateBranch(ctx context.Context, branch, from string) (PushOutcome, error) {
	for _, name := range []string{branch, from} {
		if err := checkRefName("branch", name); err != nil {
			return PushOutcome{}, err
		}
	}
	return m.Push(ctx, Push(Branch("refs/heads/"+from, branch)))
}

// DeleteBranch deletes a branch on the git host while it is at commit, the
// full sha the caller checked. A branch that moved stays: the outcome is not
// Accepted and SaysMoved.
func (m *Mirror) DeleteBranch(ctx context.Context, branch, commit string) (PushOutcome, error) {
	if err := checkRefName("branch", branch); err != nil {
		return PushOutcome{}, err
	}
	return m.Push(ctx, Push(DeleteBranch(branch, commit)))
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// causeHeaderFor is the -c value naming a push's cause, or "" when there is
// none. Only a UUID is sent: the value goes into an HTTP header, so anything
// else (a line break above all) is dropped, never sent. A cause is advisory;
// a push never fails for want of one. It is bound to host as the bearer is:
// git drops an unbound extraHeader when there is a bound one.
func causeHeaderFor(host, cause string) string {
	cause = strings.TrimSpace(cause)
	if host == "" || !uuidPattern.MatchString(cause) {
		return ""
	}
	return "http." + host + ".extraHeader=" + httpx.HeaderCausation + ": " + strings.ToLower(cause)
}

// --- worktrees ---

// Worktree is a detached checkout of atRef on the mirror. Detached: no
// branch ref exists in it, so nothing before the push can move one. A
// leftover registration or directory of the same name (a crashed run) is
// pruned first. Close it on every path.
func (m *Mirror) Worktree(ctx context.Context, name, atRef string) (*Worktree, error) {
	if err := checkRev(atRef); err != nil {
		return nil, err
	}
	path, err := m.worktreePath(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(m.worktreeRoot, 0o755); err != nil {
		return nil, fail("Could not create the worktree directory "+m.worktreeRoot, err)
	}
	if _, err := m.local(ctx, "worktree", "prune"); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); err == nil {
		_ = os.RemoveAll(path)
		if _, err := m.local(ctx, "worktree", "prune"); err != nil {
			return nil, err
		}
	}
	res, err := m.local(ctx, "worktree", "add", "--detach", "--end-of-options", path, atRef)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fail(fmt.Sprintf("Could not create a worktree at '%s' of %s: %s", atRef, m.repoID, res.Output), nil)
	}
	return &Worktree{mirror: m, path: path}, nil
}

var slugPattern = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// slug makes a branch name ("task/one") a directory name ("task-one").
func slug(name string) string { return slugPattern.ReplaceAllString(name, "-") }

// worktreePath is where the worktree of name goes: a direct child of the
// worktree root, never the root or above it. A Worktree deletes what is at
// this path, so a name that slugs to "", "." or ".." is refused.
func (m *Mirror) worktreePath(name string) (string, error) {
	s := slug(name)
	if strings.Trim(s, ".") == "" {
		return "", fail(fmt.Sprintf("%q cannot name a worktree", name), nil)
	}
	path := filepath.Join(m.worktreeRoot, s)
	rel, err := filepath.Rel(m.worktreeRoot, path)
	if err != nil || rel != s || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fail(fmt.Sprintf("%q cannot name a worktree", name), nil)
	}
	return path, nil
}

func (m *Mirror) removeWorktree(ctx context.Context, path string) {
	_, _ = m.local(ctx, "worktree", "remove", "--force", "--end-of-options", path)
	_ = os.RemoveAll(path)
	_, _ = m.local(ctx, "worktree", "prune")
}

// DeleteLocalTag drops a tag from the mirror only: so a run that tagged and
// then failed to push does not refuse the next try at the same version.
func (m *Mirror) DeleteLocalTag(ctx context.Context, tag string) error {
	if err := checkRefName("tag", tag); err != nil {
		return err
	}
	_, _ = m.local(ctx, "tag", "-d", "--end-of-options", tag)
	return nil
}

// --- plumbing ---

// local runs git in the mirror with no deadline but ctx's.
func (m *Mirror) local(ctx context.Context, args ...string) (Result, error) {
	return runLocal(ctx, m.set.cli, m.gitDir, nil, args...)
}

func runLocal(ctx context.Context, cli Cli, dir string, env []string, args ...string) (Result, error) {
	res, err := cli.Run(ctx, dir, env, nil, 0, append([]string{"git"}, args...)...)
	if err != nil {
		return Result{}, fail(fmt.Sprintf("git %s failed in %s", strings.Join(args, " "), dir), err)
	}
	return res, nil
}

// wire runs a git command that talks to the git host, bounded by the
// network timeout. For an http(s) remote it adds the bearer as environment
// config, never as an argument, and refuses to go without one.
func (m *Mirror) wire(ctx context.Context, what, dir string, args ...string) (Result, error) {
	var env []string
	if host := hostOf(args...); host != "" {
		bearer, err := m.set.opts.Remotes.Bearer(ctx)
		if err != nil {
			return Result{}, fail("No machine bearer is available for qits-githost", err)
		}
		if strings.TrimSpace(bearer) == "" {
			return Result{}, fail("No machine bearer is available for qits-githost", nil)
		}
		env = []string{
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=http." + host + ".extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Bearer " + bearer,
			"GIT_CONFIG_KEY_1=http.followRedirects",
			"GIT_CONFIG_VALUE_1=false",
		}
	}
	res, err := m.set.cli.Run(ctx, dir, env, nil, m.set.opts.NetworkTimeout, append([]string{"git"}, args...)...)
	if err != nil {
		return Result{}, fail(what, err)
	}
	return res, nil
}

// hostOf is the git host of the first http(s) URL in args, "https://host/",
// or "" when there is none.
func hostOf(args ...string) string {
	for _, a := range args {
		for _, scheme := range []string{"http://", "https://"} {
			if rest, ok := strings.CutPrefix(a, scheme); ok {
				host, _, _ := strings.Cut(rest, "/")
				return scheme + host + "/"
			}
		}
	}
	return ""
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
