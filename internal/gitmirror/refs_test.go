package gitmirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Not in Java's suite: Java has the same holes (no --end-of-options in
// rev-list, worktree add, tag -d, tag -a, clone, fetch, push; no name
// checks; a worktree name of ".." deletes the repository's worktree root).

func isMirrorError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

func TestRefNamesFollowCheckRefFormat(t *testing.T) {
	for _, good := range []string{"main", "task/one", "feature-1", "refs/heads/x", "2026.801.120000", "v1.2"} {
		if err := checkRefName("branch", good); err != nil {
			t.Errorf("%q refused: %v", good, err)
		}
	}
	for _, bad := range []string{"", "-x", "--all", "@", "a/", "a.", "a..b", "a@{1}", "a//b", "a b", "a~1", "a^", "a:b",
		"a?", "a*", "a[", `a\b`, "a\nb", "a\x7f", ".hidden", "a/.b", "a.lock", "a/b.lock/c"} {
		if err := checkRefName("branch", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, bad := range []string{"", "-n1", "--output=x", "a b", "a\tb", "a\nb"} {
		if err := checkRev(bad); err == nil {
			t.Errorf("rev %q accepted", bad)
		}
	}
}

// Finding 1: a worktree name must never reach the worktree root or above.
func TestAWorktreeNameCannotLeaveTheWorktreeRoot(t *testing.T) {
	ctx := context.Background()
	_, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	keep := filepath.Join(m.worktreeRoot, "keep")
	ok(t, os.MkdirAll(keep, 0o755))

	for _, name := range []string{"", ".", "..", "...", "...."} {
		if _, err := m.Worktree(ctx, name, "refs/heads/main"); err == nil || !isMirrorError(err) {
			t.Fatalf("%q: got %v", name, err)
		}
	}
	if !isDir(keep) || !isDir(m.GitDir()) {
		t.Fatal("a refused name deleted something")
	}
	// Slashes become '-', so these stay one level under the root.
	for _, name := range []string{"../x", "a/../../b", "/etc"} {
		wt := must(m.Worktree(ctx, name, "refs/heads/main"))
		if filepath.Dir(wt.Path()) != m.worktreeRoot {
			t.Fatalf("%q went to %s", name, wt.Path())
		}
		ok(t, wt.Close())
	}
	if !isDir(keep) {
		t.Fatal("the root's other content is gone")
	}
}

// Finding 2: a revision is never read as an option.
func TestAheadBehindRefusesOptionsAndRanges(t *testing.T) {
	ctx := context.Background()
	_, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	out := filepath.Join(t.TempDir(), "written")
	for _, pair := range [][2]string{
		{"--output=" + out, "refs/heads/main"},
		{"refs/heads/main", "--all"},
		{"refs/heads/main..refs/heads/feature", "refs/heads/main"},
	} {
		ab, err := m.AheadBehind(ctx, pair[0], pair[1])
		if err == nil || !isMirrorError(err) || ab.Known() {
			t.Fatalf("%q: got %+v, %v", pair, ab, err)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("git took a revision as an option")
	}
	for _, rev := range []string{"--git-dir=/", "-h"} {
		if _, err := m.Resolve(ctx, rev); err == nil {
			t.Fatalf("Resolve(%q) accepted", rev)
		}
		if _, err := m.IsAncestor(ctx, rev, "refs/heads/main"); err == nil {
			t.Fatalf("IsAncestor(%q) accepted", rev)
		}
		if _, err := m.PreviewMerge(ctx, "refs/heads/main", rev); err == nil {
			t.Fatalf("PreviewMerge(%q) accepted", rev)
		}
	}
}

// Finding 3: worktree add, tag -d, tag -a, merge and push take no option
// from a name.
func TestNamesThatLookLikeOptionsAreRefusedEverywhere(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))

	if _, err := m.Worktree(ctx, "x", "--orphan"); err == nil {
		t.Fatal("worktree add took an option")
	}
	if err := m.DeleteLocalTag(ctx, "-l"); err == nil {
		t.Fatal("tag -d took an option")
	}
	if _, err := m.RemoteBranchSha(ctx, "a b"); err == nil {
		t.Fatal("ls-remote took a bad name")
	}
	if _, err := m.CreateBranch(ctx, "ok", "--all"); err == nil {
		t.Fatal("create took an option as its source")
	}
	if _, err := m.CreateBranch(ctx, "-x", "main"); err == nil {
		t.Fatal("create took a branch starting with '-'")
	}
	if _, err := m.DeleteBranch(ctx, "-x", refIn(t, bare, "main")); err == nil {
		t.Fatal("delete took a branch starting with '-'")
	}
	for _, spec := range []PushSpec{
		Push(Branch("+refs/heads/feature", "main")),
		Push(Ref{Source: "a:b", Destination: "refs/heads/x"}),
		Push(Ref{Source: "HEAD", Destination: "main"}),
		Push(Branch("--mirror", "x")),
		Push(DeleteBranch("feature", "")),
		Push(DeleteBranch("feature", "main")),
		Push(Ref{Source: "refs/heads/feature", Destination: "refs/heads/main", Expected: refIn(t, bare, "main")}),
		Push(Branch("HEAD", "x")).WithOption("a\nb"),
		Push(),
	} {
		if _, err := m.Push(ctx, spec); err == nil || !isMirrorError(err) {
			t.Fatalf("%+v: got %v", spec, err)
		}
	}
	if refIn(t, bare, "main") == refIn(t, bare, "feature") {
		t.Fatal("a forced push landed")
	}

	wt := must(m.Worktree(ctx, "opts", "refs/heads/main"))
	defer wt.Close()
	if _, err := wt.MergeNoCommit(ctx, "--abort", qits); err == nil {
		t.Fatal("merge took an option")
	}
	if _, err := wt.Tag(ctx, "-f", "m", qits); err == nil {
		t.Fatal("tag -a took an option")
	}

	// The real thing still works with --end-of-options in place.
	tagged := must(wt.Tag(ctx, "2026.801.140000", "m", qits))
	if !tagged.Created {
		t.Fatal(tagged.Output)
	}
	ok(t, m.DeleteLocalTag(ctx, "2026.801.140000"))
	if strings.Contains(refsOf(t, m.GitDir()), "refs/tags/2026.801.140000") {
		t.Fatal("the local tag was not deleted")
	}
}
