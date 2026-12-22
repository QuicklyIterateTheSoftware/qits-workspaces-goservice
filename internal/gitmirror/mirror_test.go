package gitmirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var qits = Identity{Name: "qits", Email: "qits@local"}

const repoID = "repo-under-test"

func setUp(t *testing.T) (bare string, remotes *localBares, mirrors *Mirrors) {
	t.Helper()
	bare = newBare(t, t.TempDir(), "origin")
	remotes = newLocalBares()
	remotes.register(repoID, bare)
	return bare, remotes, newMirrors(t, remotes, 0, nil)
}

func resolved(t *testing.T, m *Mirror, rev string) string {
	t.Helper()
	return must(m.Resolve(context.Background(), rev))
}

// --- the lifecycle ---

func TestAFirstRefreshClonesTheMirrorAndASecondOneOnlyFetches(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	if _, err := os.Stat(m.GitDir()); !os.IsNotExist(err) {
		t.Fatal("nothing is cloned until something needs objects")
	}
	ok(t, m.RefreshNow(ctx))
	if !isDir(m.GitDir()) {
		t.Fatal("no mirror")
	}
	if resolved(t, m, "refs/heads/main") != refIn(t, bare, "main") || resolved(t, m, "refs/heads/feature") != refIn(t, bare, "feature") {
		t.Fatal("the mirror does not hold the host's branches")
	}
	// A later commit on the host reaches the mirror on the next refresh,
	// and not before.
	commitOnBranch(t, bare, "main", "later.txt", "later\n", "a later commit")
	if resolved(t, m, "refs/heads/main") == refIn(t, bare, "main") {
		t.Fatal("the mirror moved without a refresh")
	}
	ok(t, m.RefreshNow(ctx))
	if resolved(t, m, "refs/heads/main") != refIn(t, bare, "main") {
		t.Fatal("the refresh did not bring the new commit")
	}
}

func TestAFetchPrunesBranchesTheHostNoLongerHas(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	if resolved(t, m, "refs/heads/feature") == "" {
		t.Fatal("no feature")
	}
	git(t, bare, "branch", "-D", "feature")
	ok(t, m.RefreshNow(ctx))
	if resolved(t, m, "refs/heads/feature") != "" {
		t.Fatal("a mirror that kept deleted branches would report ahead/behind against a ghost")
	}
}

func TestTheFreshnessWindowIsWhatSkipsAFetchAndAPushClearsIt(t *testing.T) {
	ctx := context.Background()
	_, remotes, _ := setUp(t)
	windowed := newMirrors(t, remotes, 10*time.Minute, nil)
	m := must(windowed.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	afterClone := remotes.fetchURLs.Load()

	ok(t, m.Refresh(ctx))
	if remotes.fetchURLs.Load() != afterClone {
		t.Fatal("inside the window nothing is fetched")
	}
	// A push certainly made the mirror stale, so it clears the window.
	must(m.CreateBranch(ctx, "windowed", "main"))
	ok(t, m.Refresh(ctx))
	if remotes.fetchURLs.Load() <= afterClone {
		t.Fatal("an accepted push makes the mirror stale")
	}
}

func TestTwoThreadsRefreshingOneMirrorProduceOneUsableMirror(t *testing.T) {
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- m.RefreshNow(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		ok(t, err)
	}
	if resolved(t, m, "refs/heads/main") != refIn(t, bare, "main") {
		t.Fatal("the mirror is not usable")
	}
}

// --- wire reads ---

func TestLsRemoteAnswersFromTheHostEvenWhenTheMirrorIsStale(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	git(t, bare, "branch", "made-outside", "main")

	if !must(m.RemoteHasBranch(ctx, "made-outside")) {
		t.Fatal("existence is decided by the repository of record: a cache saying 'gone' abandons a workspace")
	}
	if resolved(t, m, "refs/heads/made-outside") != "" {
		t.Fatal("and the mirror is still stale")
	}
	if must(m.RemoteBranchSha(ctx, "main")) != refIn(t, bare, "main") {
		t.Fatal("wrong sha for main")
	}
	if must(m.RemoteBranchSha(ctx, "no-such-branch")) != "" {
		t.Fatal("a missing branch has a sha")
	}
	branches := must(m.RemoteBranches(ctx))
	for _, b := range []string{"main", "feature", "made-outside"} {
		if !slices.Contains(branches, b) {
			t.Fatalf("%q lacks %s", branches, b)
		}
	}
}

func TestAReadNeverConsumesThePushURL(t *testing.T) {
	ctx := context.Background()
	_, remotes, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	must(m.RemoteBranches(ctx))
	must(m.RemoteBranchSha(ctx, "main"))
	if remotes.pushURLs.Load() != 0 {
		t.Fatal("PushURL is asked once per push, the instant a staged race is about")
	}
}

// --- local reads ---

func TestTheLocalReadsAnswerAheadBehindAncestryAndConflicts(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))

	ab := must(m.AheadBehind(ctx, "refs/heads/main", "refs/heads/feature"))
	if !ab.Known() || *ab.Ahead != 1 || *ab.Behind != 1 {
		t.Fatalf("ahead/behind %+v", ab)
	}
	if must(m.AheadBehind(ctx, "refs/heads/main", "refs/heads/nope")).Known() {
		t.Fatal("an unknown branch must be Unknown")
	}
	if must(m.IsAncestor(ctx, "refs/heads/feature", "refs/heads/main")) {
		t.Fatal("feature is not an ancestor of main")
	}
	if !must(m.IsAncestor(ctx, "refs/heads/main", "refs/heads/main")) {
		t.Fatal("main is its own ancestor")
	}
	if !must(m.PreviewMerge(ctx, "refs/heads/main", "refs/heads/feature")).Clean {
		t.Fatal("the preview should be clean")
	}

	// A real conflict, an answer with its file list.
	commitOnBranch(t, bare, "main", "shared.txt", "ours\n", "our edit")
	commitOnBranch(t, bare, "feature", "shared.txt", "theirs\n", "their edit")
	ok(t, m.RefreshNow(ctx))
	preview := must(m.PreviewMerge(ctx, "refs/heads/main", "refs/heads/feature"))
	if preview.Clean || !reflect.DeepEqual(preview.ConflictedPaths, []string{"shared.txt"}) {
		t.Fatalf("preview %+v", preview)
	}
}

// --- writes ---

func TestCreatingAndDeletingABranchAreBothPushes(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))

	if !must(m.CreateBranch(ctx, "task/one", "main")).Accepted {
		t.Fatal("create refused")
	}
	if refIn(t, bare, "main") != refIn(t, bare, "task/one") {
		t.Fatal("the new branch is in the served repository, put there by receive-pack")
	}
	if !must(m.DeleteBranch(ctx, "task/one", refIn(t, bare, "task/one"))).Accepted {
		t.Fatal("delete refused")
	}
	if strings.Contains(refsOf(t, bare), "refs/heads/task/one") {
		t.Fatal("the branch is still there")
	}
}

// A delete holds only at the commit it names, whether git sees the move in the host's ref list or the
// host finds it while deleting (qits-4381).
func TestADeleteIsRefusedWhenTheBranchMoved(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	checked := refIn(t, bare, "feature")
	commitOnBranch(t, bare, "feature", "late.txt", "late\n", "pushed after the check")
	late := refIn(t, bare, "feature")

	out := must(m.DeleteBranch(ctx, "feature", checked))
	if out.Accepted || !out.SaysMoved() || refIn(t, bare, "feature") != late {
		t.Fatalf("a branch that moved before the push: %+v", out)
	}

	// The host's update hook moves the branch after it told git where it is.
	hook := "#!/bin/sh\nexec git update-ref \"$1\" " + checked + "\n"
	ok(t, os.MkdirAll(filepath.Join(bare, "hooks"), 0o755))
	ok(t, os.WriteFile(filepath.Join(bare, "hooks", "update"), []byte(hook), 0o755))
	out = must(m.DeleteBranch(ctx, "feature", late))
	if out.Accepted || !out.SaysMoved() || refIn(t, bare, "feature") != checked {
		t.Fatalf("a branch that moved during the push: %+v", out)
	}
	ok(t, os.Remove(filepath.Join(bare, "hooks", "update")))

	// Gone already is a refusal, and no move.
	if !must(m.DeleteBranch(ctx, "feature", checked)).Accepted {
		t.Fatal("the delete at the branch's own commit was refused")
	}
	if out = must(m.DeleteBranch(ctx, "feature", checked)); out.Accepted {
		t.Fatalf("a branch that is gone: %+v", out)
	}
}

func TestAReleaseIsAWorktreeMergeACommitATagAndOneAtomicPush(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	mainBefore := refIn(t, bare, "main")
	sourceTip := refIn(t, bare, "feature")

	var sha string
	func() {
		wt := must(m.Worktree(ctx, "feature", "refs/heads/main"))
		defer wt.Close()
		if !must(wt.MergeNoCommit(ctx, "refs/heads/feature", qits)).Clean {
			t.Fatal("merge not clean")
		}
		ok(t, os.WriteFile(filepath.Join(wt.Path(), "VERSION"), []byte("2026.801.120000\n"), 0o644))
		ok(t, wt.Stage(ctx, []string{"VERSION"}))
		sha = must(wt.Commit(ctx, "release(2026.801.120000): a fixture release", "body", qits))
		if !must(wt.Tag(ctx, "2026.801.120000", "release(2026.801.120000): a fixture release", qits)).Created {
			t.Fatal("tag not created")
		}
		pushed := must(wt.Push(ctx, Push(Branch("HEAD", "main"), Tag("refs/tags/2026.801.120000", "2026.801.120000")).
			WithOption("qits.release").AsAtomic()))
		if !pushed.Accepted {
			t.Fatal(pushed.Output)
		}
	}()

	if refIn(t, bare, "main") != sha {
		t.Fatal("main is not the release commit")
	}
	parents := strings.Fields(git(t, bare, "rev-list", "--parents", "-n", "1", "main"))
	if !reflect.DeepEqual(parents, []string{sha, mainBefore, sourceTip}) {
		t.Fatalf("one commit, two parents, carrying the merge and the bump: %q", parents)
	}
	if strings.TrimSpace(git(t, bare, "cat-file", "-t", refIn(t, bare, "2026.801.120000"))) != "tag" {
		t.Fatal("not an annotated tag")
	}
	if refIn(t, bare, "2026.801.120000^{commit}") != sha {
		t.Fatal("the tag is not on the release commit")
	}
	if _, err := os.Stat(filepath.Join(mirrors.Root(), "worktrees", repoID, "feature")); !os.IsNotExist(err) {
		t.Fatal("the worktree is gone on every path, because Close removes it")
	}
}

// The version uniqueness check at its cheapest point: the host has the tag,
// the mirror fetched it, and `git tag -a` refuses the name before any push.
func TestATagNameTheHostAlreadyHasIsRefusedInTheMirror(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	git(t, bare, "tag", "2026.801.120000", "main")
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))

	func() {
		wt := must(m.Worktree(ctx, "dup", "refs/heads/main"))
		defer wt.Close()
		if !must(wt.MergeNoCommit(ctx, "refs/heads/feature", qits)).Clean {
			t.Fatal("merge not clean")
		}
		must(wt.Commit(ctx, "release(2026.801.120000): twice", "body", qits))
		tagged := must(wt.Tag(ctx, "2026.801.120000", "subject", qits))
		if tagged.Created || !tagged.AlreadyExists {
			t.Fatalf("tag %+v", tagged)
		}
	}()
	if refIn(t, bare, "main^{commit}") != refIn(t, bare, "2026.801.120000^{commit}") {
		t.Fatal("the host's tag is untouched: the flow refused before it pushed anything")
	}
}

// A refused branch takes the tag down with it: that is why the push is atomic.
func TestAnAtomicPushRefusedOnTheBranchLeavesNoTagOnTheHost(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	// The source forks off main, so the release commit descends from main
	// and not from feature, which diverged earlier: moving main to feature
	// is a real second writer.
	if !must(m.CreateBranch(ctx, "work", "main")).Accepted {
		t.Fatal("create refused")
	}
	commitOnBranch(t, bare, "work", "mine.txt", "mine\n", "my work")
	ok(t, m.RefreshNow(ctx))

	func() {
		wt := must(m.Worktree(ctx, "loser", "refs/heads/main"))
		defer wt.Close()
		if !must(wt.MergeNoCommit(ctx, "refs/heads/work", qits)).Clean {
			t.Fatal("merge not clean")
		}
		must(wt.Commit(ctx, "release(2026.801.130000): the loser", "body", qits))
		if !must(wt.Tag(ctx, "2026.801.130000", "subject", qits)).Created {
			t.Fatal("tag not created")
		}
		// A second writer moves main where this commit cannot fast-forward.
		git(t, bare, "branch", "-f", "main", "feature")

		pushed := must(wt.Push(ctx, Push(Branch("HEAD", "main"), Tag("refs/tags/2026.801.130000", "2026.801.130000")).
			WithOption("qits.release").AsAtomic()))
		if pushed.Accepted || !pushed.SaysNotFastForward() {
			t.Fatalf("push %+v", pushed)
		}
	}()
	if strings.Contains(refsOf(t, bare), "refs/tags/") {
		t.Fatal("without --atomic the tag lands even when the branch is refused")
	}
}

func TestAPlainMergeCommitsInTheWorktreeAndReachesTheHostByPush(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	if !must(m.CreateBranch(ctx, "epic", "main")).Accepted {
		t.Fatal("create refused")
	}
	commitOnBranch(t, bare, "epic", "epic.txt", "epic\n", "epic work")
	ok(t, m.RefreshNow(ctx))

	var sha string
	func() {
		wt := must(m.Worktree(ctx, "feature", "refs/heads/epic"))
		defer wt.Close()
		merged := must(wt.MergeAndCommit(ctx, "refs/heads/feature", "Merge feature into epic", qits))
		if !merged.Clean {
			t.Fatal(merged.Output)
		}
		sha = must(wt.HeadSha(ctx))
		if !must(wt.Push(ctx, Push(Branch("HEAD", "epic")))).Accepted {
			t.Fatal("push refused")
		}
	}()
	if refIn(t, bare, "epic") != sha {
		t.Fatal("epic is not the merge")
	}
}

func TestAConflictedWorktreeMergeIsAnAnswerAndLeavesTheWorktreeRemovable(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	commitOnBranch(t, bare, "main", "shared.txt", "ours\n", "our edit")
	commitOnBranch(t, bare, "feature", "shared.txt", "theirs\n", "their edit")
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	mainBefore := refIn(t, bare, "main")

	wt := must(m.Worktree(ctx, "clash", "refs/heads/main"))
	merged := must(wt.MergeNoCommit(ctx, "refs/heads/feature", qits))
	if merged.Clean || !reflect.DeepEqual(merged.ConflictedPaths, []string{"shared.txt"}) {
		t.Fatalf("merge %+v", merged)
	}
	ok(t, wt.Close())
	if _, err := os.Stat(wt.Path()); !os.IsNotExist(err) {
		t.Fatal("the worktree was not removed")
	}
	if refIn(t, bare, "main") != mainBefore {
		t.Fatal("a conflict pushes nothing")
	}
}

// A crashed run leaves its worktree registered; the prune is what lets the
// next run of the same branch start.
func TestALeftoverWorktreeIsPrunedRatherThanInherited(t *testing.T) {
	ctx := context.Background()
	bare, _, mirrors := setUp(t)
	m := must(mirrors.Of(repoID))
	ok(t, m.RefreshNow(ctx))
	abandoned := must(m.Worktree(ctx, "task/one", "refs/heads/main"))
	if !isDir(abandoned.Path()) {
		t.Fatal("no worktree")
	}
	// No Close: what a crash leaves behind.
	next := must(m.Worktree(ctx, "task/one", "refs/heads/main"))
	defer next.Close()
	if !isDir(next.Path()) || must(next.HeadSha(ctx)) != refIn(t, bare, "main") {
		t.Fatal("the second worktree is not at main")
	}
}

// --- not in Java's suite ---

func TestARepositoryIDThatCouldLeaveTheRootIsRefused(t *testing.T) {
	_, _, mirrors := setUp(t)
	for _, id := range []string{"", "  ", ".", "..", "../x", `a\b`} {
		if _, err := mirrors.Of(id); err == nil {
			t.Fatalf("%q was accepted", id)
		}
	}
	a := must(mirrors.Of(repoID))
	if must(mirrors.Of(repoID)) != a {
		t.Fatal("one mirror per id")
	}
}

func TestAFailedCloneLeavesNoHalfMirrorAndIsAnError(t *testing.T) {
	remotes := newLocalBares()
	remotes.register(repoID, filepath.Join(t.TempDir(), "missing.git"))
	m := must(newMirrors(t, remotes, 0, nil).Of(repoID))
	err := m.RefreshNow(context.Background())
	var mirrorErr *Error
	if err == nil || !errors.As(err, &mirrorErr) || !strings.Contains(err.Error(), "Could not clone the mirror of "+repoID) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(m.GitDir()); !os.IsNotExist(err) {
		t.Fatal("a half-written mirror was left behind")
	}
}
