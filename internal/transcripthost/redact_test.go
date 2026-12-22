package transcripthost

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
)

// A synthetic token: never a real one in a test.
var fakeToken = redact.Prefix + strings.Repeat("A", redact.BodyLen)

var silent = slog.New(slog.NewTextHandler(io.Discard, nil))

func mainFile(root string) string {
	return filepath.Join(root, agent.String(), session+jsonl)
}

// The daemon cuts a long line into chunks, so a token can be cut too: each part is masked, the
// one already held in place, and the sizes are the source's.
func TestATokenCutAcrossTwoChunksIsMaskedOnBothSides(t *testing.T) {
	for cut := 1; cut < redact.TokenLen; cut++ {
		s, root := newStore(t)
		line := `{"out":"QITS_TOKEN=` + fakeToken + `"}` + "\n"
		at := strings.Index(line, fakeToken) + cut
		first, second := line[:at], line[at:]
		a := mustAppend(t, s, session, "main", 0, redact.Tokens(first))
		b := mustAppend(t, s, session, "main", a.Size, redact.Tokens(second))
		if !b.Appended || b.Size != size(line) {
			t.Fatalf("cut %d: %+v", cut, b)
		}
		if got, want := read(t, mainFile(root)), redact.Tokens(line); got != want {
			t.Fatalf("cut %d: held %q", cut, got)
		}
	}
}

// A chunk shorter than a token can sit inside one: the held bytes before it are what complete it.
func TestATokenCutAcrossThreeChunksIsMasked(t *testing.T) {
	s, root := newStore(t)
	line := "x " + fakeToken + " y\n"
	parts := []string{line[:8], line[8:20], line[20:]}
	var held int64
	for _, p := range parts {
		a := mustAppend(t, s, session, "main", held, redact.Tokens(p))
		if !a.Appended {
			t.Fatalf("%+v", a)
		}
		held = a.Size
	}
	if held != size(line) {
		t.Fatalf("held %d", held)
	}
	if got := read(t, mainFile(root)); got != "x "+redact.Mask+" y\n" {
		t.Fatalf("held %q", got)
	}
}

// Text that only looks like the start of a token is left as it is.
func TestAChunkAfterAPrefixThatIsNoTokenIsLeftAlone(t *testing.T) {
	s, root := newStore(t)
	first, second := "see qits_tok_", "AAAA and more\n"
	a := mustAppend(t, s, session, "main", 0, first)
	mustAppend(t, s, session, "main", a.Size, second)
	if got := read(t, mainFile(root)); got != first+second {
		t.Fatalf("held %q", got)
	}
}

type held struct {
	path string
	data string
}

func seed(t *testing.T, root string) (withTokens []held, clean held) {
	t.Helper()
	dir := filepath.Join(root, agent.String())
	withTokens = []held{
		{filepath.Join(dir, session+jsonl), `{"a":"` + fakeToken + `"}` + "\n" + `{"b":"` + fakeToken + fakeToken + `"}` + "\n"},
		{filepath.Join(dir, session, "subagents", "agent-x1.jsonl"), `{"tool":"Bearer ` + fakeToken + `"}` + "\n"},
		{filepath.Join(root, agentOther.String(), "22222222-2222-2222-2222-222222222222.jsonl"), fakeToken},
	}
	clean = held{filepath.Join(dir, "33333333-3333-3333-3333-333333333333.jsonl"), `{"type":"user","message":"qits_tok_ is only a prefix"}` + "\n"}
	for _, h := range append(withTokens, clean) {
		if err := os.MkdirAll(filepath.Dir(h.path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.path, []byte(h.data), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(clean.path, old, old); err != nil {
		t.Fatal(err)
	}
	return withTokens, clean
}

func TestTheHeldTranscriptsAreMaskedInPlaceOnce(t *testing.T) {
	s, root := newStore(t)
	withTokens, clean := seed(t, root)
	before, err := os.Stat(clean.path)
	if err != nil {
		t.Fatal(err)
	}

	r, err := s.RedactHeld(context.Background(), silent)
	if err != nil {
		t.Fatal(err)
	}
	if r != (Redacted{Examined: 4, Changed: 3, Masked: 5}) {
		t.Fatalf("%+v", r)
	}
	for _, h := range withTokens {
		got := read(t, h.path)
		if got != redact.Tokens(h.data) || strings.Contains(got, fakeToken) {
			t.Fatalf("%s holds %q", h.path, got)
		}
		if len(got) != len(h.data) {
			t.Fatalf("%s changed size: %d to %d", h.path, len(h.data), len(got))
		}
	}
	after, err := os.Stat(clean.path)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, clean.path) != clean.data || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("a file without a token was written")
	}
	if _, err := os.Stat(filepath.Join(root, redactedMarker)); err != nil {
		t.Fatalf("no marker: %v", err)
	}

	if r, err := s.RedactHeld(context.Background(), silent); err != nil || !r.Skipped {
		t.Fatalf("the second start: %+v %v", r, err)
	}
	// Without the marker it runs again, and finds nothing left to mask.
	if err := os.Remove(filepath.Join(root, redactedMarker)); err != nil {
		t.Fatal(err)
	}
	if r, err := s.RedactHeld(context.Background(), silent); err != nil || r != (Redacted{Examined: 4}) {
		t.Fatalf("a rerun: %+v %v", r, err)
	}
}

func TestTheCleanUpFollowsNoLink(t *testing.T) {
	s, root := newStore(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "elsewhere.jsonl")
	if err := os.WriteFile(target, []byte(fakeToken), 0o640); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, agent.String())
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, session+jsonl)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, agentOther.String())); err != nil {
		t.Fatal(err)
	}
	r, err := s.RedactHeld(context.Background(), silent)
	if err != nil {
		t.Fatal(err)
	}
	if r.Examined != 0 || r.Masked != 0 {
		t.Fatalf("%+v", r)
	}
	if read(t, target) != fakeToken {
		t.Fatalf("a link was followed")
	}
}

// A store that was never written to is done at once.
func TestAnEmptyStoreIsMarkedDone(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "never-written"))
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.RedactHeld(context.Background(), silent); err != nil || r != (Redacted{}) {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), redactedMarker)); err != nil {
		t.Fatalf("no marker: %v", err)
	}
}

// A file longer than a read block is read in overlapping blocks: a token across a block's end
// is masked once.
func TestATokenAcrossAReadBlockIsMaskedOnce(t *testing.T) {
	s, root := newStore(t)
	for _, at := range []int{redactBlock - 10, redactBlock - redact.TokenLen, redactBlock - 1, 2*redactBlock - 30} {
		data := bytes.Repeat([]byte("x"), 2*redactBlock+100)
		copy(data[at:], fakeToken)
		path := mainFile(root)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o640); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(root, redactedMarker))
		r, err := s.RedactHeld(context.Background(), silent)
		if err != nil || r.Masked != 1 {
			t.Fatalf("at %d: %+v %v", at, r, err)
		}
		got := read(t, path)
		if len(got) != len(data) || got[at:at+redact.TokenLen] != redact.Mask || strings.Contains(got, redact.Prefix+"A") {
			t.Fatalf("at %d: not masked", at)
		}
	}
}
