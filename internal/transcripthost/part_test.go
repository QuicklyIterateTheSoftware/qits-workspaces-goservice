package transcripthost

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// usual is what the API asks for without options.
var usual = Wanted{Lines: 200, Bytes: 256 << 10}

func partOf(t *testing.T, a Archive, w Wanted) Part {
	t.Helper()
	p, err := a.Part(t.Context(), session, w)
	if err != nil {
		t.Fatal(err)
	}
	if n := written(p.Lines); n > w.Bytes+16<<10 {
		t.Fatalf("a part of %d bytes, asked for %d", n, w.Bytes)
	}
	return p
}

// everyPart reads part by part to the start; between runs after each part. It answers all lines, oldest
// first, and how many parts there were.
func everyPart(t *testing.T, a Archive, w Wanted, between func()) ([]string, int) {
	t.Helper()
	var parts [][]string
	for {
		p := partOf(t, a, w)
		parts = append(parts, p.Lines)
		if p.Older == nil {
			break
		}
		if w.Before != nil && *p.Older >= *w.Before {
			t.Fatalf("no way on: %d after %d", *p.Older, *w.Before)
		}
		w.Before = p.Older
		if between != nil {
			between()
		}
	}
	slices.Reverse(parts)
	return slices.Concat(parts...), len(parts)
}

func same(t *testing.T, got, want []string) {
	t.Helper()
	if slices.Equal(got, want) {
		return
	}
	for i := range min(len(got), len(want)) {
		if got[i] != want[i] {
			t.Fatalf("line %d of %d is %.300q, want %.300q", i, len(got), got[i], want[i])
		}
	}
	t.Fatalf("%d lines, want %d", len(got), len(want))
}

func numbered(i int) string {
	return fmt.Sprintf(`{"type":"user","n":%d,"message":{"content":"%s"}}`, i, strings.Repeat("x", i%700))
}

func TestThePartsHoldEveryLineOnceInOrder(t *testing.T) {
	_, dir := archiveDir(t)
	var all, file []string
	for i := range 3000 {
		line := numbered(i)
		all, file = append(all, line), append(file, line)
		if i%500 == 0 {
			file = append(file, "", "  ")
		}
	}
	writeSession(t, dir, session, file...)
	a := ArchiveOf(dir)
	if whole, err := transcriptOf(a, session); err != nil || !slices.Equal(whole, all) {
		t.Fatal("the lines themselves", err)
	}
	for _, w := range []Wanted{usual, {Lines: 1, Bytes: 16 << 10}, {Lines: 7, Bytes: 16 << 10}, {Lines: 2000, Bytes: 16 << 10}, {Lines: 5000, Bytes: 3 << 20}} {
		got, n := everyPart(t, a, w, nil)
		same(t, got, all)
		if w.Lines == 5000 != (n == 1) {
			t.Errorf("%+v: %d parts", w, n)
		}
	}
	newest := partOf(t, a, usual)
	if len(newest.Lines) != 200 || newest.Lines[199] != all[2999] {
		t.Errorf("the newest part has %d lines", len(newest.Lines))
	}
}

// New lines change nothing of the older parts, and a line that is still on its way is no line yet.
func TestPartsStayTheSameWhileTheSessionGrows(t *testing.T) {
	s, _ := newStore(t)
	var held int64
	add := func(data string) {
		t.Helper()
		held = mustAppend(t, s, session, "main", held, data).Size
	}
	var all []string
	for i := range 500 {
		all = append(all, numbered(i))
	}
	add(strings.Join(all, "\n") + "\n" + `{"type":"assistant","mess`)
	dir, err := s.AgentDir(agent)
	if err != nil {
		t.Fatal(err)
	}
	later := 0
	got, n := everyPart(t, ArchiveOf(dir), Wanted{Lines: 50, Bytes: 256 << 10}, func() {
		if later++; later == 1 {
			add(`age":{}}` + "\n")
		}
		add(numbered(1000+later) + "\n")
	})
	same(t, got, all)
	if n < 10 || later != n-1 {
		t.Errorf("%d parts, %d lines came", n, later)
	}
	newest := partOf(t, ArchiveOf(dir), Wanted{Lines: later + 2, Bytes: 256 << 10})
	if newest.Lines[0] != all[499] || newest.Lines[1] != `{"type":"assistant","message":{}}` || newest.Lines[2] != numbered(1001) {
		t.Errorf("%q", newest.Lines[:3])
	}
	// The last line of a harness that ended without a newline is whole.
	add(`{"type":"result"}`)
	if last := partOf(t, ArchiveOf(dir), Wanted{Lines: 1, Bytes: 16 << 10}); !slices.Equal(last.Lines, []string{`{"type":"result"}`}) {
		t.Errorf("%q", last.Lines)
	}
}

func TestALineThatDoesNotFitIsCut(t *testing.T) {
	_, dir := archiveDir(t)
	huge := `{"type":"user","image":"` + strings.Repeat("é", 2<<20) + `"}`
	control := `{"type":"user","text":"` + strings.Repeat("<", 10<<10) + `"}` // six bytes each in an answer
	lines := []string{numbered(1), huge, numbered(2), control, numbered(3), strings.Repeat(`"`, 20<<10), huge, numbered(4)}
	writeSession(t, dir, session, lines...)
	a := ArchiveOf(dir)
	for _, w := range []Wanted{{Lines: 200, Bytes: 16 << 10}, {Lines: 1, Bytes: 16 << 10}} {
		got, _ := everyPart(t, a, w, nil)
		if len(got) != len(lines) {
			t.Fatalf("%d lines", len(got))
		}
		for i, line := range lines {
			if len(line) < 10<<10 {
				same(t, got[i:i+1], lines[i:i+1])
				continue
			}
			var cut struct {
				Type, Start string
				Bytes       int
			}
			if err := json.Unmarshal([]byte(got[i]), &cut); err != nil || cut.Type != LineCutType || cut.Bytes != len(line) ||
				len(cut.Start) < cutStart-4 || !strings.HasPrefix(line, cut.Start) {
				t.Errorf("line %d: %.200q %v", i, got[i], err)
			}
		}
	}
	// With more room the smaller ones are whole.
	got, _ := everyPart(t, a, usual, nil)
	if got[3] != control || got[5] != lines[5] || !strings.Contains(got[1], LineCutType) {
		t.Error("a line that fits was cut")
	}
}

func TestPartsOfAnEmptyOrUnknownSession(t *testing.T) {
	_, dir := archiveDir(t)
	for _, content := range []string{"", "\n\n", `{"type":"us`} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, session+jsonl), []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
		if p := partOf(t, ArchiveOf(dir), usual); p.Lines == nil || len(p.Lines) != 0 || p.Older != nil || p.Size != int64(len(content)) {
			t.Errorf("%q: %+v", content, p)
		}
	}
	if _, err := ArchiveOf(dir).Part(t.Context(), "../"+session, usual); !errors.Is(err, ErrNoSession) {
		t.Error(err)
	}
}

func TestAnOffsetAtWhichNoLineEndsIsRefused(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, session, numbered(1), numbered(2))
	end := size(numbered(1) + "\n" + numbered(2) + "\n")
	for _, at := range []int64{-1, 0, 1, end - 1, end + 1, 1 << 60} {
		w := usual
		w.Before = &at
		if _, err := ArchiveOf(dir).Part(t.Context(), session, w); !errors.Is(err, ErrBefore) {
			t.Errorf("%d: %v", at, err)
		}
	}
}

// A subagent's transcript is read on its own, below its marker line.
func TestThePartsOfASubagent(t *testing.T) {
	_, dir := archiveDir(t)
	writeSession(t, dir, session, numbered(0))
	var all []string
	for i := range 300 {
		all = append(all, numbered(i))
	}
	writeSidechain(t, dir, session, "a1", `{"agentType":"Explore","toolUseId":"`+strings.Repeat("t", 300)+`"}`, all...)
	w := usual
	w.Subagent = "a1"
	got, _ := everyPart(t, ArchiveOf(dir), w, nil)
	same(t, got, append([]string{`{"type":"qits_agent_meta","agentId":"a1","agentType":"Explore"}`}, all...))
	if got, _ := everyPart(t, ArchiveOf(dir), usual, nil); !slices.Equal(got, []string{numbered(0)}) {
		t.Errorf("the session's own: %q", got)
	}
	for _, unknown := range []string{"a2", "../a1", "a1/../a1", strings.Repeat("a", 300)} {
		w.Subagent = unknown
		if _, err := ArchiveOf(dir).Part(t.Context(), session, w); !errors.Is(err, ErrNoSubagent) {
			t.Errorf("%s: %v", unknown, err)
		}
	}
}

// A result finds its call in the part before.
func TestThePartsOfAnAntigravitySession(t *testing.T) {
	_, dir := archiveDir(t)
	var file []string
	for range 20 {
		file = append(file, agyTranscript...)
	}
	writeSession(t, dir, session, file...)
	whole, err := transcriptOf(ArchiveOf(dir), session)
	if err != nil {
		t.Fatal(err)
	}
	for _, lines := range []int{1, 3, 200} {
		got, _ := everyPart(t, ArchiveOf(dir), Wanted{Lines: lines, Bytes: 16 << 10}, nil)
		same(t, got, whole)
	}
}

// long writes a session of at least most bytes with lines as a harness writes them, some of them large.
func long(t *testing.T, most int) (Archive, int) {
	t.Helper()
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, session+jsonl))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := bufio.NewWriterSize(f, 1<<20)
	text, n := strings.Repeat("some output ", 200<<10/12), 0
	for held := 0; held < most; n++ {
		length := 1000
		if n%100 == 0 {
			length = len(text)
		}
		wrote, err := fmt.Fprintf(w, "{\"n\":%d,\"text\":\"%s\"}\n", n, text[:length])
		if err != nil {
			t.Fatal(err)
		}
		held += wrote
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return ArchiveOf(dir), n
}

// allocated is all memory that f took, also what was given back since.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// The memory of a part is some times that of its lines, in a session a hundred times as long. All that a part
// allocates is counted, so nothing hides behind the garbage collector.
func TestTheMemoryOfAPartOfALongSession(t *testing.T) {
	const most = 300 << 20
	a, n := long(t, most)
	for _, w := range []Wanted{usual, {Lines: 2000, Bytes: 3 << 20}} {
		var p Part
		of := allocated(func() { p = partOf(t, a, w) })
		t.Logf("%d lines, %d bytes: %d KiB allocated", len(p.Lines), written(p.Lines), of>>10)
		if of > uint64(12*w.Bytes) {
			t.Errorf("%+v allocates %d bytes", w, of)
		}
		if p.Size < most || p.Older == nil {
			t.Errorf("size %d", p.Size)
		}
	}
	next, parts := n-1, 0
	for w := (Wanted{Lines: 2000, Bytes: 3 << 20}); ; parts++ {
		p := partOf(t, a, w)
		for _, line := range slices.Backward(p.Lines) {
			var number int
			if _, err := fmt.Sscanf(line, `{"n":%d,`, &number); err != nil || number != next {
				t.Fatalf("line %d is %.60q", next, line)
			}
			next--
		}
		if w.Before = p.Older; w.Before == nil {
			break
		}
	}
	if next != -1 {
		t.Errorf("%d lines are missing", next+1)
	}
	t.Logf("%d lines in %d parts", n, parts+1)
}

// One line of a gigabyte is passed over without being read into memory.
func TestALineOfAGigabyte(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, session+jsonl)
	if err := os.WriteFile(path, []byte(numbered(1)+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A hole: it reads as zeros and takes no room on the disk.
	if _, err := f.WriteAt([]byte("\n"+numbered(2)+"\n"), 1<<30); err != nil {
		t.Fatal(err)
	}
	var p Part
	of := allocated(func() { p = partOf(t, ArchiveOf(dir), usual) })
	if len(p.Lines) != 2 || !strings.Contains(p.Lines[0], LineCutType) || p.Lines[1] != numbered(2) || of > 1<<20 {
		t.Fatalf("%d lines, %d bytes allocated", len(p.Lines), of)
	}
	w := usual
	w.Before = p.Older
	if p := partOf(t, ArchiveOf(dir), w); !slices.Equal(p.Lines, []string{numbered(1)}) || p.Older != nil {
		t.Errorf("%+v", p)
	}
}
