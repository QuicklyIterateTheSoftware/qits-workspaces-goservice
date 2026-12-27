package transcripthost

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Ported from the Java TranscriptStoreTest.

var (
	agent      = uuid.MustParse("00000000-0000-4000-8000-0000000000a1")
	session    = "11111111-1111-1111-1111-111111111111"
	agentOther = uuid.MustParse("00000000-0000-4000-8000-0000000000a2")
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	root := t.TempDir()
	s, err := NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return s, root
}

func turn(typ, at, text string) string {
	return `{"type":"` + typ + `","timestamp":"` + at + `","message":{"content":"` + text + `"}}` + "\n"
}

func size(s string) int64 { return int64(len(s)) }

func mustAppend(t *testing.T, s *Store, session, file string, offset int64, data string) Appended {
	t.Helper()
	a, err := s.Append(agent, session, file, offset, data)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A chunk that starts where the store ends is appended, at the harness's own layout.
func TestAChunkAtTheHeldSizeIsAppended(t *testing.T) {
	s, root := newStore(t)
	first, second := turn("user", "2026-10-30T10:00:00Z", "go"), turn("assistant", "2026-10-30T10:00:05Z", "gone")
	a := mustAppend(t, s, session, "main", 0, first)
	b := mustAppend(t, s, session, "main", size(first), second)
	if !a.Appended || !b.Appended || b.Size != size(first)+size(second) {
		t.Fatalf("%+v %+v", a, b)
	}
	if got := read(t, filepath.Join(root, agent.String(), session+".jsonl")); got != first+second {
		t.Fatalf("held %q", got)
	}
}

// A duplicate is not appended twice; the answer is the size held.
func TestAChunkBelowTheHeldSizeIsRefusedWithTheSizeToResyncTo(t *testing.T) {
	s, root := newStore(t)
	first := turn("user", "2026-10-30T10:00:00Z", "go")
	mustAppend(t, s, session, "main", 0, first)
	again := mustAppend(t, s, session, "main", 0, first)
	if again.Appended || again.Size != size(first) {
		t.Fatalf("%+v", again)
	}
	if got := read(t, filepath.Join(root, agent.String(), session+".jsonl")); got != first {
		t.Fatalf("held %q", got)
	}
}

// A gap is not papered over: nothing is written.
func TestAChunkBeyondTheHeldSizeIsRefusedAndNothingIsWritten(t *testing.T) {
	s, root := newStore(t)
	gap := mustAppend(t, s, session, "main", 42, turn("user", "2026-10-30T10:00:00Z", "late"))
	if gap.Appended || gap.Size != 0 {
		t.Fatalf("%+v", gap)
	}
	if _, err := os.Stat(filepath.Join(root, agent.String(), session+".jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file was written: %v", err)
	}
}

// Offsets count UTF-8 bytes, not characters.
func TestALineSplitAcrossChunksIsReassembledByByteOffset(t *testing.T) {
	s, root := newStore(t)
	head, tail := `{"type":"user","message":{"content":"größer `, "als ein chunk\"}}\n"
	if !mustAppend(t, s, session, "main", 0, head).Appended {
		t.Fatal("the head was refused")
	}
	if mustAppend(t, s, session, "main", int64(utf8.RuneCountInString(head)), tail).Appended {
		t.Fatal("a character offset was taken for a byte offset")
	}
	if !mustAppend(t, s, session, "main", size(head), tail).Appended {
		t.Fatal("the tail was refused")
	}
	if got := read(t, filepath.Join(root, agent.String(), session+".jsonl")); got != head+tail {
		t.Fatalf("held %q", got)
	}
}

// A sidechain lands under the session's own directory, held on its own.
func TestASidechainHasItsOwnFileAndItsOwnSize(t *testing.T) {
	s, root := newStore(t)
	line := turn("assistant", "2026-10-30T10:00:01Z", "found it")
	mustAppend(t, s, session, "subagents/agent-a1.jsonl", 0, line)
	if got := read(t, filepath.Join(root, agent.String(), session, "subagents", "agent-a1.jsonl")); got != line {
		t.Fatalf("held %q", got)
	}
	if a := mustAppend(t, s, session, "main", 5, "x"); a.Size != 0 {
		t.Fatalf("the main file holds %d", a.Size)
	}
}

// Nothing from the wire becomes a path unchecked.
func TestASessionIDOrFileOutsideTheGrammarIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	s, root := newStore(t)
	for _, bad := range []string{"../escape", "a/b", "..", ".hidden", "", "a\x00b", strings.Repeat("a", 129)} {
		if _, err := s.Append(agent, bad, "main", 0, "x\n"); !errors.Is(err, ErrAddress) {
			t.Errorf("session id %q: %v", bad, err)
		}
	}
	for _, bad := range []string{"../main", "subagents/../../x.jsonl", "subagents/agent-a1.meta.json", "agent-a1.jsonl",
		"/etc/passwd", "", "subagents/agent-a1.jsonl/x"} {
		if _, err := s.Append(agent, session, bad, 0, "x\n"); !errors.Is(err, ErrAddress) {
			t.Errorf("file %q: %v", bad, err)
		}
	}
	if _, err := s.Append(uuid.Nil, session, "main", 0, "x\n"); !errors.Is(err, ErrAddress) {
		t.Errorf("no agent: %v", err)
	}
	if _, err := s.Append(agent, session, "main", -1, "x\n"); !errors.Is(err, ErrAddress) {
		t.Errorf("a negative offset: %v", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("a refused chunk left %v", entries)
	}
}

// A link planted in the store is never followed, for writing or reading.
func TestALinkInTheStoreIsNotFollowed(t *testing.T) {
	s, root := newStore(t)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, agent.String())
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, session+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(agent, session, "main", 7, "more\n"); err == nil {
		t.Fatal("a write went through a link")
	}
	if got := read(t, outside); got != "secret\n" {
		t.Fatalf("the link's target changed: %q", got)
	}
	if _, err := s.Read(agent, session, "main", 0, 64); err == nil {
		t.Fatal("a read went through a link")
	}
	if files, _ := s.Files(agent, session); len(files) != 0 {
		t.Fatalf("a link is held: %v", files)
	}
	if ArchiveOf(dir).Holds(session) || len(sessionsOf(ArchiveOf(dir))) != 0 {
		t.Fatal("the archive lists a link")
	}
}

// Every held file is listed for a restore: sidechains by name, the main file last.
func TestAHeldSessionListsItsSidechainsAndThenItsMainFile(t *testing.T) {
	s, _ := newStore(t)
	mustAppend(t, s, session, "subagents/agent-b.jsonl", 0, "{}\n")
	mustAppend(t, s, session, "main", 0, "{}\n")
	mustAppend(t, s, session, "subagents/agent-a.jsonl", 0, "{}\n")
	files, err := s.Files(agent, session)
	if err != nil || !slices.Equal(files, []string{"subagents/agent-a.jsonl", "subagents/agent-b.jsonl", "main"}) {
		t.Fatalf("%v %v", files, err)
	}
}

func TestASessionWithNoMainFileIsNothingToRestore(t *testing.T) {
	s, _ := newStore(t)
	mustAppend(t, s, session, "subagents/agent-a.jsonl", 0, "{}\n")
	if files, err := s.Files(agent, session); err != nil || len(files) != 0 {
		t.Fatalf("%v %v", files, err)
	}
	if files, err := s.Files(agent, "22222222-2222-2222-2222-222222222222"); err != nil || len(files) != 0 {
		t.Fatalf("%v %v", files, err)
	}
	if _, err := s.Files(agent, "../x"); !errors.Is(err, ErrAddress) {
		t.Fatalf("a bad id: %v", err)
	}
}

// A file reads back in chunks that never split a character.
func TestAFileIsReadBackInChunksThatNeverSplitACharacter(t *testing.T) {
	s, _ := newStore(t)
	held := "{\"t\":\"héllo €uro\"}\n" + turn("user", "2026-10-30T10:00:00Z", "zwei €")
	mustAppend(t, s, session, "main", 0, held)
	var back strings.Builder
	offset, chunks := int64(0), 0
	for last := false; !last; chunks++ {
		c, err := s.Read(agent, session, "main", offset, 4)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Data) > 4 || !utf8.ValidString(c.Data) || c.Next != offset+size(c.Data) {
			t.Fatalf("chunk %+v at %d", c, offset)
		}
		back.WriteString(c.Data)
		offset, last = c.Next, c.Last
	}
	if back.String() != held || offset != size(held) || chunks < 2 {
		t.Fatalf("%q at %d in %d chunks", back.String(), offset, chunks)
	}
	whole, err := s.Read(agent, session, "main", 0, 1<<20)
	if err != nil || whole.Data != held || !whole.Last {
		t.Fatalf("%+v %v", whole, err)
	}
	if _, err := s.Read(agent, session, "main", 0, 3); !errors.Is(err, ErrAddress) {
		t.Fatalf("a chunk smaller than a character: %v", err)
	}
}

// The lines a chunk newly ended are read whole; a chunk that ends no line reads none.
func TestTheCompleteLinesAChunkEndedAreReadWhole(t *testing.T) {
	s, _ := newStore(t)
	completed := func(file string, from, to int64) []string {
		t.Helper()
		var lines []string
		if err := s.CompleteLines(agent, session, file, from, to, func(l string) { lines = append(lines, l) }); err != nil {
			t.Fatal(err)
		}
		return lines
	}
	one := "{\"n\":1,\"text\":\"été\"}\n"
	two := "{\"n\":2,\"long\":\"" + strings.Repeat("x", 20000) + "\"}\n"
	head, rest, partial := two[:9000], two[9000:], `{"n":3`

	mustAppend(t, s, session, "main", 0, one)
	if got := completed("main", 0, size(one)); !slices.Equal(got, []string{strings.TrimSpace(one)}) {
		t.Fatalf("%q", got)
	}
	afterOne := size(one)
	mustAppend(t, s, session, "main", afterOne, head)
	if got := completed("main", afterOne, afterOne+size(head)); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	afterHead := afterOne + size(head)
	mustAppend(t, s, session, "main", afterHead, rest+partial)
	if got := completed("main", afterHead, afterHead+size(rest+partial)); !slices.Equal(got, []string{strings.TrimSpace(two)}) {
		t.Fatalf("%d lines", len(got))
	}
	if got := completed("main", 0, math.MaxInt64); len(got) != 2 {
		t.Fatalf("the whole file: %d lines", len(got))
	}
	side := "subagents/agent-a1b2c3.jsonl"
	mustAppend(t, s, session, side, 0, one)
	if got := completed(side, 0, size(one)); !slices.Equal(got, []string{strings.TrimSpace(one)}) {
		t.Fatalf("%q", got)
	}
	if ids, err := s.SessionIDs(agent); err != nil || !slices.Equal(ids, []string{session}) {
		t.Fatalf("%v %v", ids, err)
	}
	if err := s.CompleteLines(agent, session, "main", 5, 2, func(string) {}); !errors.Is(err, ErrAddress) {
		t.Fatalf("a reversed range: %v", err)
	}
}

// Lines split on \n, \r\n and \r, as Java's readLine does; an overlong line is skipped.
func TestEachLineSplitsAsJavaReadsLines(t *testing.T) {
	var got []string
	err := eachLine(strings.NewReader("a\r\nb\rc\n\nd"), func(l string) bool { got = append(got, l); return true })
	if err != nil || !slices.Equal(got, []string{"a", "b", "c", "", "d"}) {
		t.Fatalf("%q %v", got, err)
	}
	got = nil
	defer func(was int) { maxLine = was }(maxLine)
	maxLine = 16
	long := strings.Repeat("y", maxLine+1)
	if err := eachLine(strings.NewReader("x\n"+long+"\nz\n"), func(l string) bool { got = append(got, l); return true }); err != nil ||
		!slices.Equal(got, []string{"x", "z"}) {
		t.Fatalf("%d lines %v", len(got), err)
	}
	got = nil
	_ = eachLine(strings.NewReader("1\n2\n3\n"), func(l string) bool { got = append(got, l); return l != "2" })
	if !slices.Equal(got, []string{"1", "2"}) {
		t.Fatalf("did not stop: %q", got)
	}
}
