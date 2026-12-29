package transcripthost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// describe writes sessions with the values their pointers point at.
func describe(sessions []Session) string {
	b, _ := json.MarshalIndent(sessions, "", " ")
	return string(b)
}

func grow(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(data); err != nil {
		t.Fatal(err)
	}
}

// randomFile makes the lines of one transcript.
type randomFile struct {
	r    *rand.Rand
	agy  bool
	sub  bool // of a subagent
	step int
	rest string // the start of the last line is in the file
}

func (f *randomFile) line() string {
	line := f.anyLine()
	if f.sub {
		line = strings.Replace(line, `{"type":`, `{"isSidechain":true,"type":`, 1)
	}
	return line
}

func (f *randomFile) anyLine() string {
	r := f.r
	f.step++
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(f.step*1000+r.IntN(5000)) * time.Millisecond).Format(time.RFC3339Nano)
	pad := strings.Repeat("é\\n", r.IntN(200))
	switch r.IntN(20) {
	case 0:
		return ""
	case 1:
		return " \t\r"
	case 2:
		if !f.agy {
			return []string{"no json", "[1]", `{"type":7}`, `{"type":"user","message":{"content":[]}}` + "\r" +
				`{"type":"user","isSidechain":true,"timestamp":"` + at + `","message":{"content":"after a return"}}`}[r.IntN(4)]
		}
	case 3:
		if r.IntN(30) == 0 {
			return textLine("assistant", at, "a line of the other harness")
		}
	}
	if f.agy {
		i := f.step - 1
		switch r.IntN(6) {
		case 0:
			return fmt.Sprintf(`{"step_index":%d,"type":"USER_INPUT","created_at":"%s","content":"<USER_REQUEST>ask %d</USER_REQUEST>"}`, i, at, i)
		case 1:
			return fmt.Sprintf(`{"step_index":%d,"type":"PLANNER_RESPONSE","created_at":"%s","content":"say %d%s"}`, i, at, i, pad)
		case 2:
			return fmt.Sprintf(`{"step_index":%d,"type":"PLANNER_RESPONSE","created_at":"%s","tool_calls":[{"name":"run","args":{"a":"%s"}},{"name":"invoke_subagent","args":{"Role":"\"role %d\"","TypeName":"\"self\""}}]}`, i, at, pad, i)
		case 3, 4:
			return fmt.Sprintf(`{"step_index":%d,"type":"GENERIC","created_at":"%s","content":"{\n \"conversationId\": \"s%d\"}"}`, i, at, r.IntN(4))
		}
		return fmt.Sprintf(`{"step_index":%d,"type":"CHECKPOINT","created_at":"%s"}`, i, at)
	}
	switch r.IntN(7) {
	case 0:
		return textLine("user", at, "ask"+pad)
	case 1:
		return `{"type":"user","timestamp":"` + at + `","message":{"content":"ask in a string"}}`
	case 2:
		return `{"type":"user","isMeta":true,"timestamp":"` + at + `","message":{"content":"a reminder"}}`
	case 3:
		return `{"type":"system","timestamp":"` + at + `"}`
	case 4:
		return textLine("assistant", at, "say"+pad)
	case 5:
		return `{"type":"assistant","isSidechain":true,"timestamp":"` + at + `","message":{"content":"beside"}}`
	}
	return `{"type":"user","timestamp":"` + at + `","message":{"content":[{"type":"tool_result","content":"` + pad + `"}]}}`
}

// more are the bytes that come next: some lines, the last one often cut.
func (f *randomFile) more(lines int) string {
	out := f.rest
	f.rest = ""
	for range lines {
		out += f.line() + "\n"
	}
	if f.r.IntN(2) == 0 {
		last := f.line() + "\n"
		cut := f.r.IntN(len(last))
		out, f.rest = out+last[:cut], last[cut:]
	}
	return out
}

// The list and the last answer are those of a read of the whole files, while the files grow, for
// both harnesses, and whoever counts on in between.
func TestTheNumbersAreThoseOfTheWholeTranscripts(t *testing.T) {
	seed := uint64(5529)
	if s := os.Getenv("QITS_TRANSCRIPT_SEED"); s != "" {
		_, err := fmt.Sscan(s, &seed)
		must(t, err)
	}
	r := rand.New(rand.NewPCG(seed, 5544))
	for range 15 {
		st, _ := newStore(t)
		agent := uuid.New()
		dir, _ := st.AgentDir(agent)
		files := map[string]*randomFile{}
		for s := range 1 + r.IntN(3) {
			agy := r.IntN(2) == 0
			files["session-"+fmt.Sprint(s)] = &randomFile{r: r, agy: agy}
			for sub := range r.IntN(4) {
				files[fmt.Sprintf("session-%d/subagents/agent-s%d", s, sub)] = &randomFile{r: r, agy: agy, sub: true}
			}
		}
		names := slices.Sorted(maps.Keys(files))
		for range 12 {
			for _, name := range names {
				if r.IntN(3) > 0 {
					grow(t, filepath.Join(dir, name+jsonl), files[name].more(r.IntN(40)))
				}
			}
			switch r.IntN(5) {
			case 0:
				for _, name := range names {
					if session, sub, ok := strings.Cut(name, "/subagents/"); ok {
						_ = st.countNew(t.Context(), agent, session, "subagents/"+sub+jsonl)
					} else {
						_ = st.countNew(t.Context(), agent, name, "main")
					}
				}
			case 1:
				for _, name := range names { // a few lines only
					_, _ = count(t.Context(), transcriptAt(filepath.Join(dir, name+jsonl)), int64(r.IntN(3000)))
				}
			}
			a := ArchiveOf(dir)
			want, got := a.wholeSessions(), sessionsOf(a)
			for i := range min(len(want), len(got)) {
				// The whole read lost every label while the session's last line was half written.
				if f := files[want[i].SessionID]; f != nil && f.rest != "" {
					for j := range min(len(want[i].Subagents), len(got[i].Subagents)) {
						want[i].Subagents[j].AgentType, want[i].Subagents[j].Description = got[i].Subagents[j].AgentType, got[i].Subagents[j].Description
					}
				}
			}
			if describe(got) != describe(want) {
				t.Fatalf("%s\nwant\n%s", describe(got), describe(want))
			}
			for _, name := range names {
				if strings.Contains(name, "/") {
					continue
				}
				wantA, err := a.wholeAnswer(name)
				gotA, err2 := a.LastAnswer(t.Context(), name)
				if err != nil || err2 != nil || !reflect.DeepEqual(wantA, gotA) {
					t.Fatalf("%s: %q (%v), want %q (%v)", name, value(gotA.Text), err2, value(wantA.Text), err)
				}
			}
		}
	}
}

func value(s *string) string {
	if s == nil {
		return "nothing"
	}
	return *s
}

func TestUnterminatedTailWithCarriageReturn(t *testing.T) {
	first := textLine("user", "2026-12-01T00:00:00Z", "first")
	second := textLine("assistant", "2026-12-01T00:00:01Z", "second")
	third := textLine("user", "2026-12-01T00:00:02Z", "third")
	for _, tc := range []struct {
		name      string
		tail      string
		wantCount int32
		wantEnd   time.Time
	}{
		{
			name:      "complete lines separated by carriage return",
			tail:      second + "\r" + third,
			wantCount: 3,
			wantEnd:   at("2026-12-01T00:00:02Z"),
		},
		{
			name:      "complete line followed by carriage return and partial line",
			tail:      second + "\r" + `{"type":"user","timestamp":"2026-12-01T00:00:03Z","message":`,
			wantCount: 2,
			wantEnd:   at("2026-12-01T00:00:01Z"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dir := archiveDir(t)
			path := filepath.Join(dir, "s-1.jsonl")
			grow(t, path, first+"\n"+tc.tail)
			a := ArchiveOf(dir)
			got, want := sessionsOf(a), a.wholeSessions()
			if describe(got) != describe(want) {
				t.Fatalf("%s\nwant\n%s", describe(got), describe(want))
			}
			if len(got) != 1 || got[0].MessageCount != tc.wantCount || got[0].EndedAt == nil || !got[0].EndedAt.Equal(tc.wantEnd) {
				t.Fatalf("got %+v, want count=%d end=%v", got, tc.wantCount, tc.wantEnd)
			}
		})
	}
}

func one(t *testing.T, dir string) Session {
	t.Helper()
	s := sessionsOf(ArchiveOf(dir))
	if len(s) != 1 {
		t.Fatalf("%+v", s)
	}
	return s[0]
}

// Whatever is wrong with the stored numbers or the file, the list is right.
func TestNumbersThatAreNotThoseOfTheFileAreCountedAgain(t *testing.T) {
	var lines []string
	for i := range 300 {
		lines = append(lines, textLine("user", at("2026-12-01T00:00:00Z").Add(time.Duration(i)*time.Second).Format(time.RFC3339), fmt.Sprint("line ", i)))
	}
	all := strings.Join(lines, "\n") + "\n"
	for name, change := range map[string]func(t *testing.T, path, kept string){
		"gone":  func(t *testing.T, _, kept string) { must(t, os.Remove(kept)) },
		"empty": func(t *testing.T, _, kept string) { must(t, os.WriteFile(kept, nil, 0o640)) },
		"half":  func(t *testing.T, _, kept string) { must(t, os.Truncate(kept, 90)) },
		"zeros": func(t *testing.T, _, kept string) { must(t, os.WriteFile(kept, make([]byte, 400), 0o640)) },
		"one digit": func(t *testing.T, _, kept string) {
			b, err := os.ReadFile(kept)
			must(t, err)
			must(t, os.WriteFile(kept, []byte(strings.Replace(string(b), `"turns":300`, `"turns":301`, 1)), 0o640))
		},
		"another layout": func(t *testing.T, _, kept string) {
			b, err := os.ReadFile(kept)
			must(t, err)
			must(t, os.WriteFile(kept, []byte(strings.Replace(string(b), "numbers-1", "numbers-0", 1)), 0o640))
		},
		"a shorter file": func(t *testing.T, path, _ string) { must(t, os.Truncate(path, int64(len(all)/2))) },
		"an empty file":  func(t *testing.T, path, _ string) { must(t, os.Truncate(path, 0)) },
		"another, longer file": func(t *testing.T, path, _ string) {
			must(t, os.WriteFile(path, []byte(strings.Repeat(textLine("user", "2026-11-01T00:00:00Z", "x")+"\n", 900)), 0o640))
		},
		"another end": func(t *testing.T, path, _ string) {
			must(t, os.Truncate(path, int64(len(all)-3*len(lines[0]))))
			grow(t, path, "\n"+strings.Repeat(textLine("assistant", "2027-01-01T00:00:00Z", "y")+"\n", 9))
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, dir := archiveDir(t)
			path, kept := filepath.Join(dir, "s-1.jsonl"), filepath.Join(dir, ".s-1.numbers")
			must(t, os.WriteFile(path, []byte(all), 0o640))
			if s := one(t, dir); s.MessageCount != 300 {
				t.Fatalf("%+v", s)
			}
			if !regular(kept) {
				t.Fatal("nothing was stored")
			}
			change(t, path, kept)
			for range 2 {
				if got, want := describe(sessionsOf(ArchiveOf(dir))), describe(ArchiveOf(dir).wholeSessions()); got != want {
					t.Fatalf("%s, want %s", got, want)
				}
			}
			if n := storedAt(t, path); n.Offset != sizeAt(t, path) && name != "another end" && name != "a shorter file" {
				t.Fatalf("counted to %d of %d", n.Offset, sizeAt(t, path))
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sizeAt(t *testing.T, path string) int64 {
	t.Helper()
	size, err := sizeOf(path)
	must(t, err)
	return size
}

func storedAt(t *testing.T, path string) numbers {
	t.Helper()
	f, err := openRead(path)
	must(t, err)
	defer f.Close()
	n, err := transcriptAt(path).stored(f)
	must(t, err)
	return n
}

// Numbers that go less far, of a slower reader, do not replace better ones.
func TestTheStoredNumbersOnlyGoOn(t *testing.T) {
	_, dir := archiveDir(t)
	path := filepath.Join(dir, "s-1.jsonl")
	grow(t, path, strings.Repeat(textLine("user", "2026-12-01T00:00:00Z", "x")+"\n", 100))
	f, err := openRead(path)
	must(t, err)
	defer f.Close()
	early, err := count(t.Context(), transcriptAt(path), 1)
	must(t, err)
	_, err = count(t.Context(), transcriptAt(path), 1<<20)
	must(t, err)
	must(t, transcriptAt(path).store(f, early.numbers))
	if n := storedAt(t, path); n.Turns != 100 || early.Turns != 1 {
		t.Fatalf("%d turns, the early ones %d", n.Turns, early.Turns)
	}
}

func TestReadersAndTheIngestCountAtTheSameTime(t *testing.T) {
	st, _ := newStore(t)
	agent := uuid.New()
	dir, _ := st.AgentDir(agent)
	line := textLine("user", "2026-12-01T00:00:00Z", strings.Repeat("x", 3000)) + "\n"
	chunk := strings.Repeat(line, 30)
	const chunks = 40
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range chunks {
			if _, err := st.Append(agent, "s-1", "main", int64(i*len(chunk)), chunk); err != nil {
				t.Error(err)
			}
			if err := st.countNew(t.Context(), agent, "s-1", "main"); err != nil {
				t.Error(err)
			}
		}
	})
	for range 3 {
		wg.Go(func() {
			seen := int32(0)
			for range chunks {
				s := sessionsOf(ArchiveOf(dir))
				if len(s) == 1 {
					if s[0].MessageCount < seen {
						t.Errorf("%d messages after %d", s[0].MessageCount, seen)
					}
					seen = s[0].MessageCount
				}
			}
		})
	}
	wg.Wait()
	if s := one(t, dir); s.MessageCount != 30*chunks {
		t.Fatalf("%+v", s)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("left over: %v", entries)
	}
}

// ended is a context that ends after its Err was asked so many times.
type ended struct {
	context.Context
	left int
}

func (c *ended) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestAReadStopsWithItsContext(t *testing.T) {
	_, dir := archiveDir(t)
	path := filepath.Join(dir, "s-1.jsonl")
	grow(t, path, textLine("user", "2026-12-01T00:00:00Z", "go")+"\n"+strings.Repeat(`{"type":"user","message":{"content":[{"type":"tool_result","content":"`+strings.Repeat("x", 1000)+`"}]}}`+"\n", 5000))
	if _, err := ArchiveOf(dir).Sessions(&ended{t.Context(), 1000}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	n := storedAt(t, path)
	if n.Offset == 0 || n.Offset > 1100*1100 {
		t.Fatalf("counted to %d", n.Offset)
	}
	if _, err := ArchiveOf(dir).LastAnswer(&ended{t.Context(), 1000}, "s-1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := ArchiveOf(dir).Part(&ended{t.Context(), 10}, "s-1", usual); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// The next one goes on from there.
	if got, want := describe(sessionsOf(ArchiveOf(dir))), describe(ArchiveOf(dir).wholeSessions()); got != want {
		t.Fatalf("%s, want %s", got, want)
	}
}

func quickHeld(t *testing.T) {
	rate := heldRate
	heldRate = 1 << 40
	t.Cleanup(func() { heldRate = rate })
}

var quietLog = slog.New(slog.DiscardHandler)

func TestTheHeldTranscriptsAreCountedOnceAndStrayNumbersRemoved(t *testing.T) {
	quickHeld(t)
	st, root := newStore(t)
	must(t, st.CountHeld(t.Context(), quietLog)) // an empty store
	agent := uuid.New()
	dir, _ := st.AgentDir(agent)
	main, sub := filepath.Join(dir, "s-1.jsonl"), filepath.Join(dir, "s-1", "subagents", "agent-a1.jsonl")
	line := textLine("user", "2026-12-01T00:00:00Z", strings.Repeat("x", 9000)) + "\n"
	grow(t, main, strings.Repeat(line, 1500)) // several steps
	grow(t, sub, line+line)
	gone, old, fresh := filepath.Join(dir, ".s-2.numbers"), filepath.Join(dir, ".s-1.numbers.123"), filepath.Join(dir, ".s-1.numbers.456")
	for _, p := range []string{gone, old, fresh, filepath.Join(root, redactedMarker)} {
		grow(t, p, "x")
	}
	must(t, os.Chtimes(old, time.Time{}, time.Now().Add(-2*leftOver)))
	must(t, st.CountHeld(t.Context(), quietLog))
	if n := storedAt(t, main); n.Turns != 1500 || n.Offset != sizeAt(t, main) {
		t.Fatalf("%+v", n)
	}
	if n := storedAt(t, sub); n.Turns != 2 {
		t.Fatalf("%+v", n)
	}
	if regular(gone) || regular(old) || !regular(fresh) || !regular(filepath.Join(root, redactedMarker)) {
		t.Fatal("removed the wrong files")
	}
	// A version without numbers has run and added lines; the next start counts them.
	grow(t, sub, line)
	must(t, st.CountHeld(t.Context(), quietLog))
	if n := storedAt(t, sub); n.Turns != 3 {
		t.Fatalf("%+v", n)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := st.CountHeld(ctx, quietLog); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// A long session nobody counted yet is listed at once, with its span, and each list counts on.
func TestALongSessionThatIsNotCountedYetIsListed(t *testing.T) {
	_, dir := archiveDir(t)
	path := filepath.Join(dir, "s-1.jsonl")
	first, last := textLine("user", "2026-12-01T00:00:00Z", "first"), textLine("assistant", "2026-12-09T00:00:00Z", "last")
	middle := textLine("assistant", "2026-12-05T00:00:00Z", strings.Repeat("x", 100<<10)) + "\n"
	grow(t, path, first+"\n"+strings.Repeat(middle, 700)+last+"\n")
	seen := int32(0)
	for i := 0; ; i++ {
		s := one(t, dir)
		if !s.StartedAt.Equal(at("2026-12-01T00:00:00Z")) || !s.EndedAt.Equal(at("2026-12-09T00:00:00Z")) || s.MessageCount <= seen {
			t.Fatalf("%+v after %d", s, seen)
		}
		if seen = s.MessageCount; seen == 702 {
			if i != 2 {
				t.Fatalf("%d lists", i+1)
			}
			break
		}
	}
}

func TestAnAnswerWhoseStartIsFarBackIsCut(t *testing.T) {
	_, dir := archiveDir(t)
	path := filepath.Join(dir, "s-1.jsonl")
	tool := `{"type":"user","message":{"content":[{"type":"tool_result","content":"` + strings.Repeat("x", 1<<20) + `"}]}}` + "\n"
	grow(t, path, textLine("user", "T0", "go")+"\n"+textLine("assistant", "T1", "early")+"\n")
	for range 110 {
		grow(t, path, tool)
	}
	answer := func() string {
		a, err := ArchiveOf(dir).LastAnswer(t.Context(), "s-1")
		must(t, err)
		return value(a.Text)
	}
	if got := answer(); got != "early" { // the only text is found however far back it is
		t.Fatalf("%.200q", got)
	}
	grow(t, path, textLine("assistant", "T2", "late")+"\n")
	if got := answer(); got != answerCut+"\n\nlate" {
		t.Fatalf("%.200q", got)
	}
	grow(t, path, textLine("user", "T3", "again")+"\n"+textLine("assistant", "T4", "short")+"\n")
	if got := answer(); got != "short" {
		t.Fatalf("%.200q", got)
	}
}

// Times and memory of a long session, whose lines are like those of an agent at work: results and a
// text now and then. QITS_LONG_SESSION_MIB=1200 makes it one of more than a gigabyte.
func TestALongSessionCostsWhatAShortOneDoes(t *testing.T) {
	size := int64(64 << 20)
	if s := os.Getenv("QITS_LONG_SESSION_MIB"); s != "" {
		_, err := fmt.Sscan(s, &size)
		must(t, err)
		size <<= 20
	}
	st, _ := newStore(t)
	agent := uuid.New()
	dir, _ := st.AgentDir(agent)
	path := filepath.Join(dir, "s-1.jsonl")
	must(t, os.MkdirAll(dir, 0o750))
	f, err := os.Create(path)
	must(t, err)
	defer f.Close()
	i, turns := 0, 0
	for at := int64(0); at < size; {
		var b strings.Builder
		for b.Len() < 4<<20 {
			i++
			switch {
			case i%500 == 1:
				b.WriteString(textLine("user", "2026-12-01T00:00:00Z", fmt.Sprint("ask ", i)))
				turns++
			case i%9 == 0:
				b.WriteString(textLine("assistant", "2026-12-02T00:00:00Z", fmt.Sprint("say ", i)))
				turns++
			default:
				b.WriteString(`{"type":"user","timestamp":"2026-12-01T12:00:00Z","message":{"content":[{"type":"tool_result","content":"` + strings.Repeat("output ", i%900) + `"}]}}`)
			}
			b.WriteByte('\n')
		}
		n, err := f.WriteString(b.String())
		must(t, err)
		at += int64(n)
	}
	took := func(what string, f func()) time.Duration {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		began := time.Now()
		f()
		d := time.Since(began)
		runtime.ReadMemStats(&after)
		t.Logf("%-28s %12v, %8.1f MiB allocated", what, d.Round(10*time.Microsecond), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
		return d
	}
	t.Logf("%d MiB, %d lines", sizeAt(t, path)>>20, i)
	a := ArchiveOf(dir)
	var want []Session
	var wantAnswer Answer
	whole := took("list, whole file", func() { want = a.wholeSessions() })
	took("last answer, whole file", func() { wantAnswer, _ = a.wholeAnswer("s-1") })
	took("list, not counted yet", func() { sessionsOf(a) })
	quickHeld(t)
	took("the count once", func() { must(t, st.CountHeld(t.Context(), quietLog)) })
	var got []Session
	listed := took("list", func() { got = sessionsOf(a) })
	if describe(got) != describe(want) || got[0].MessageCount != int32(turns) {
		t.Fatalf("%s, want %s", describe(got), describe(want))
	}
	var answer Answer
	answered := took("last answer", func() { answer, err = a.LastAnswer(t.Context(), "s-1") })
	if err != nil || !reflect.DeepEqual(answer, wantAnswer) {
		t.Fatalf("%s (%v), want %s", value(answer.Text), err, value(wantAnswer.Text))
	}
	// A chunk of the daemon, as the ingest counts it.
	chunk := strings.Repeat(textLine("assistant", "2026-12-03T00:00:00Z", strings.Repeat("y", 1000))+"\n", 100)
	took("the ingest counts a chunk", func() {
		if _, err := st.Append(agent, "s-1", "main", sizeAt(t, path), chunk); err != nil {
			t.Fatal(err)
		}
		must(t, st.countNew(t.Context(), agent, "s-1", "main"))
	})
	// Far from any limit of a slow machine, and still far below what a whole read takes.
	if listed > whole/10 || answered > whole/4 {
		t.Fatalf("the list took %v and the answer %v; the whole file takes %v", listed, answered, whole)
	}
}
