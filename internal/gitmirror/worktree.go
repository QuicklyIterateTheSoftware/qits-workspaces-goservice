package gitmirror

import (
	"context"
	"strings"
)

// Worktree is a detached checkout on a mirror: where a merge is built, a
// version is written, and the one commit carrying both is made. The verbs
// are typed, so the caller keeps the order and this package keeps the argv,
// the identity and the reading of git's answers.
type Worktree struct {
	mirror *Mirror
	path   string
}

// Path is the checkout's directory, what a version bump writes into.
func (w *Worktree) Path() string { return w.path }

// HeadSha is the commit checked out.
func (w *Worktree) HeadSha(ctx context.Context) (string, error) {
	res, err := w.run(ctx, nil, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fail("Could not read the worktree's HEAD: "+res.Output, nil)
	}
	return strings.TrimSpace(res.Output), nil
}

// MergeNoCommit stages `git merge --no-ff --no-commit` of source and does not
// commit, so a version bump can join the same commit. A conflict aborts the
// merge (the worktree stays removable) and comes back as an outcome.
func (w *Worktree) MergeNoCommit(ctx context.Context, source string, id Identity) (MergeOutcome, error) {
	return w.merge(ctx, id, []string{"merge", "--no-ff", "--no-commit", "--no-edit"}, source, "")
}

// MergeAndCommit is a plain `git merge -m <message>` that commits itself,
// fast-forwarding when it can.
func (w *Worktree) MergeAndCommit(ctx context.Context, source, message string, id Identity) (MergeOutcome, error) {
	return w.merge(ctx, id, []string{"merge", "--no-edit"}, source, message)
}

func (w *Worktree) merge(ctx context.Context, id Identity, verb []string, source, message string) (MergeOutcome, error) {
	if err := checkRev(source); err != nil {
		return MergeOutcome{}, err
	}
	args := append(id.inlineArgs(), verb...)
	if message != "" {
		args = append(args, "-m", message)
	}
	args = append(args, "--end-of-options", source)
	res, err := w.run(ctx, id.env(), args...)
	if err != nil {
		return MergeOutcome{}, err
	}
	if res.ExitCode == 0 {
		return MergeOutcome{Clean: true, ConflictedPaths: []string{}, Output: res.Output}, nil
	}
	conflicts := w.unmergedPaths(ctx)
	_, _ = w.run(ctx, nil, "merge", "--abort")
	return MergeOutcome{ConflictedPaths: conflicts, Output: res.Output}, nil
}

func (w *Worktree) unmergedPaths(ctx context.Context) []string {
	paths := []string{}
	res, err := w.run(ctx, nil, "diff", "--name-only", "--diff-filter=U")
	if err != nil || res.ExitCode != 0 {
		return paths
	}
	for _, line := range strings.Split(res.Output, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			paths = append(paths, line)
		}
	}
	return paths
}

// Stage adds files (relative to Path) to the open index.
func (w *Worktree) Stage(ctx context.Context, files []string) error {
	if len(files) == 0 {
		return nil
	}
	res, err := w.run(ctx, nil, append([]string{"add", "--"}, files...)...)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fail("Could not stage the version bump: "+res.Output, nil)
	}
	return nil
}

// Commit makes the one commit and returns its sha.
func (w *Worktree) Commit(ctx context.Context, subject, body string, id Identity) (string, error) {
	args := append(id.inlineArgs(), "commit", "-m", subject, "-m", body)
	res, err := w.run(ctx, id.env(), args...)
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fail("Could not commit the merge: "+res.Output, nil)
	}
	return w.HeadSha(ctx)
}

// Tag makes an annotated tag named exactly name on HEAD, in the mirror only;
// nobody sees it before a push. A name already taken is AlreadyExists.
func (w *Worktree) Tag(ctx context.Context, name, message string, id Identity) (TagOutcome, error) {
	if err := checkRefName("tag", name); err != nil {
		return TagOutcome{}, err
	}
	args := append(id.inlineArgs(), "tag", "-a", "-m", message, "--end-of-options", name, "HEAD")
	res, err := w.run(ctx, id.env(), args...)
	if err != nil {
		return TagOutcome{}, err
	}
	if res.ExitCode == 0 {
		return TagOutcome{Created: true, Output: res.Output}, nil
	}
	if strings.Contains(strings.ToLower(res.Output), "already exists") {
		return TagOutcome{AlreadyExists: true, Output: res.Output}, nil
	}
	return TagOutcome{}, fail("Could not tag the release: "+res.Output, nil)
}

// Push pushes from this worktree, so HEAD in a refspec is the commit made
// here.
func (w *Worktree) Push(ctx context.Context, spec PushSpec) (PushOutcome, error) {
	return w.mirror.push(ctx, w.path, spec)
}

// Close removes the worktree and prunes its registration. It uses a fresh
// context, so a cancelled request still cleans up.
func (w *Worktree) Close() error {
	w.mirror.removeWorktree(context.Background(), w.path)
	return nil
}

func (w *Worktree) run(ctx context.Context, env []string, args ...string) (Result, error) {
	return runLocal(ctx, w.mirror.set.cli, w.path, env, args...)
}
