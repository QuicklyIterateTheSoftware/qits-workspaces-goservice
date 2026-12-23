package gitmirror

import (
	"context"
	"crypto/rand"
	"fmt"
	"testing"
)

func randomUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func TestACauseBecomesTheExtraHeaderGitSendsWithTheRequest(t *testing.T) {
	cause := randomUUID()
	if got := causeHeaderFor("https://h/", cause); got != "http.https://h/.extraHeader=X-Qits-Causation-Id: "+cause {
		t.Fatalf("got %q", got)
	}
}

func TestNoCauseIsNoHeaderRatherThanAnEmptyOne(t *testing.T) {
	for _, c := range []string{"", "   "} {
		if got := causeHeaderFor("https://h/", c); got != "" {
			t.Fatalf("%q gave %q", c, got)
		}
	}
}

// The value goes into an HTTP header, so what is not an id is dropped, not
// sent. The line break case would be header injection.
func TestAnIDThatIsNotAUUIDIsDroppedRatherThanInterpolated(t *testing.T) {
	for _, c := range []string{"not-an-id", "00000000-0000-0000-0000-000000000000\r\nX: y"} {
		if got := causeHeaderFor("https://h/", c); got != "" {
			t.Fatalf("%q gave %q", c, got)
		}
	}
}

func TestAPushUnderACauseStillReachesTheHost(t *testing.T) {
	ctx := context.Background()
	bare := newBare(t, t.TempDir(), "origin")
	remotes := newLocalBares()
	remotes.register("caused-repo", bare)
	mirrors := newMirrors(t, remotes, 0, func(context.Context) string { return randomUUID() })
	m := must(mirrors.Of("caused-repo"))
	ok(t, m.RefreshNow(ctx))
	outcome := must(m.CreateBranch(ctx, "caused", "main"))
	if !outcome.Accepted {
		t.Fatal(outcome.Output)
	}
	if refIn(t, bare, "main") != refIn(t, bare, "caused") {
		t.Fatal("the branch is not at main")
	}
}

func TestAPushOutcomeIsReadForWhichRefusalItWas(t *testing.T) {
	hook := PushOutcome{Output: "To x\n!\trefs/heads/main:refs/heads/main\t[remote rejected] (protected branch)\nDone"}
	if hook.RemoteRefusal() != "protected branch" || hook.SaysNotFastForward() {
		t.Fatalf("hook: %q", hook.RemoteRefusal())
	}
	bare := PushOutcome{Output: "!\trefs/tags/v1:refs/tags/v1\t[remote failure]"}
	if bare.RemoteRefusal() != "!\trefs/tags/v1:refs/tags/v1\t[remote failure]" {
		t.Fatalf("no reason: %q", bare.RemoteRefusal())
	}
	race := PushOutcome{Output: "!\tHEAD:refs/heads/main\t[rejected] (fetch first)"}
	if !race.SaysNotFastForward() || race.RemoteRefusal() != "" {
		t.Fatal("race")
	}
	taken := PushOutcome{Output: "! [rejected] v1 -> v1 (already exists)"}
	if !taken.SaysAlreadyExists() {
		t.Fatal("taken")
	}
	spec := Push(Branch("HEAD", "main"))
	with := spec.WithOption("qits.release").AsAtomic()
	if len(spec.Options) != 0 || spec.Atomic || !with.Atomic || with.Options[0] != "qits.release" ||
		Update("a", "refs/x").refspec() != "a:refs/x" || DeleteBranch("b", "").refspec() != ":refs/heads/b" {
		t.Fatal("the spec builders changed what they were given")
	}
	if !InStep().Known() || *InStep().Ahead != 0 || Unknown().Known() {
		t.Fatal("ahead/behind")
	}
}
