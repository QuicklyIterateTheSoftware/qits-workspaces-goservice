package transcripthost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// LineCutType is the line that stands for one that does not fit in an answer.
const LineCutType = "qits_line_cut"

const (
	// cutStart is how much of such a line its stand-in shows.
	cutStart = 512
	// scanMost ends a part early, once so many bytes are behind it: only a part of many lines
	// that are cut reads more than it answers.
	scanMost = 64 << 20
	// agyWarmUp is how much before a part is read for the tool calls whose results are in it. An
	// Antigravity result names no call. Calls and results alternate, so the last ones suffice.
	agyWarmUp = 8 << 20
	// anchorMax bounds a sidechain's anchor in a part. A longer one is no tool_use id.
	anchorMax = 255
)

var (
	// ErrNoSubagent is a subagent the session does not have.
	ErrNoSubagent = errors.New("transcripthost: no such subagent")
	// ErrBefore is an offset at which no line ends.
	ErrBefore = errors.New("transcripthost: not an offset of a part")
)

// Wanted is which part of a transcript to read.
type Wanted struct {
	// Subagent is the sidechain to read; "" is the session's own transcript.
	Subagent string
	// Before is where the part ends, the Older of the one after it; nil is the newest part.
	Before *int64
	// Lines is the most stored lines to read, blank ones too.
	Lines int
	// Bytes is the most bytes the lines take, written as JSON strings with a comma after each.
	Bytes int
}

// Part is some lines of a transcript that follow each other, in their order.
type Part struct {
	Lines []string
	// Older is where the part starts, in bytes; nil when that is the transcript's start.
	Older *int64
	// Size is how long the transcript is now.
	Size int64
}

// stored is one line of the file, and what it reads as.
type stored struct {
	start int64
	text  string
	cut   bool // text is a stand-in
	lines []string
}

// Part reads backwards from the end of the transcript, or from w.Before, and holds no more than
// the part: a transcript of gigabytes costs what a short one does. An offset stays the start of
// its line, because a transcript only grows. An Antigravity step
// reads as the envelopes agyReader makes of it, any other line as it is stored; a line that does
// not fit in w.Bytes is a LineCutType line. The last line counts only once it is whole.
func (a Archive) Part(ctx context.Context, sessionID string, w Wanted) (Part, error) {
	if !a.Holds(sessionID) {
		return Part{}, ErrNoSession
	}
	t := a.main(sessionID)
	if w.Subagent != "" {
		t = a.subagent(sessionID, w.Subagent)
		if !daemonproto.ValidTranscriptFile(daemonproto.TranscriptSubagents+"/agent-"+w.Subagent+jsonl) || !regular(t.path) {
			return Part{}, ErrNoSubagent
		}
	}
	reader := &agyReader{id: t.id, sidechain: t.sidechain}
	f, err := openRead(t.path)
	if err != nil {
		return Part{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Part{}, err
	}
	size := info.Size()
	found, start, err := readBack(ctx, f, size, w)
	if err != nil {
		return Part{}, err
	}
	if err := readAs(ctx, f, reader, found); err != nil {
		return Part{}, err
	}
	kept, start := fitting(found, start, w.Bytes)
	out := Part{Lines: []string{}, Size: size}
	if start > 0 {
		out.Older = &start
	} else if w.Subagent != "" {
		out.Lines = append(out.Lines, a.metaOf(ctx, sessionID, w.Subagent))
	}
	for _, s := range kept {
		out.Lines = append(out.Lines, s.lines...)
	}
	return out, nil
}

// readBack finds the lines before w.Before, oldest first, and where they start.
func readBack(ctx context.Context, f *os.File, size int64, w Wanted) (found []stored, pos int64, err error) {
	pos = size
	if w.Before != nil {
		if pos = *w.Before; pos <= 0 || pos > size {
			return nil, 0, ErrBefore
		}
		if at, err := lineEnds(f, pos); err != nil {
			return nil, 0, err
		} else if !at {
			return nil, 0, ErrBefore
		}
	}
	from, held := pos, 0
	for lines := 0; pos > 0 && lines < w.Lines && from-pos < scanMost; lines++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		whole, err := lineEnds(f, pos)
		if err != nil {
			return nil, 0, err
		}
		end := pos
		if whole {
			end--
		}
		newline, err := lastNewline(f, 0, end)
		if err != nil {
			return nil, 0, err
		}
		s := stored{start: newline + 1}
		length := end - s.start
		s.cut = length > int64(w.Bytes)
		read := length
		if s.cut {
			read = cutStart
		} else if held += int(length); held > w.Bytes {
			break // the next part starts with it
		}
		pos = s.start
		if s.cut && !whole {
			continue
		}
		raw := make([]byte, read)
		if _, err := io.ReadFull(io.NewSectionReader(f, s.start, read), raw); err != nil {
			return nil, 0, err
		}
		if !whole && !json.Valid(raw) {
			continue // the daemon is still sending it
		}
		s.text = strings.TrimSuffix(string(raw), "\r")
		if s.cut {
			s.text = cutLine(s.text, length)
		} else if blank(s.text) {
			continue
		}
		found = append(found, s)
	}
	slices.Reverse(found)
	return found, pos, nil
}

// lineEnds tells whether pos is just after a newline.
func lineEnds(f io.ReaderAt, pos int64) (bool, error) {
	var b [1]byte
	_, err := f.ReadAt(b[:], pos-1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return b[0] == '\n', err
}

// cutLine is the stand-in of a line of length bytes that begins with start.
func cutLine(start string, length int64) string {
	return encodeLine(struct {
		Type  string `json:"type"`
		Bytes int64  `json:"bytes"`
		Start string `json:"start"`
	}{LineCutType, length, strings.ToValidUTF8(start[:min(len(start), cutStart)], "")})
}

// readAs sets what each line reads as.
func readAs(ctx context.Context, f io.ReaderAt, r *agyReader, found []stored) error {
	if slices.ContainsFunc(found, func(s stored) bool { _, agy := agyStepOf(s.text); return agy }) {
		if err := warmUp(ctx, f, r, found[0].start); err != nil {
			return err
		}
	}
	for i := range found {
		found[i].lines = r.lines(found[i].text)
	}
	return nil
}

// warmUp shows r the lines before the offset end.
func warmUp(ctx context.Context, f io.ReaderAt, r *agyReader, end int64) error {
	from := max(0, end-agyWarmUp)
	part := io.NewSectionReader(f, from, end-from)
	whole := from == 0
	err := eachLine(part, func(line string) bool {
		if whole {
			r.lines(line)
		}
		whole = true // the first line may lack its start
		return ctx.Err() == nil
	})
	return errors.Join(err, ctx.Err())
}

// fitting are the newest of found that take at most most bytes, and where they start. A line that
// does not fit on its own is cut.
func fitting(found []stored, start int64, most int) ([]stored, int64) {
	left := most
	for i := len(found) - 1; i >= 0; i-- {
		s := &found[i]
		n := written(s.lines)
		if n > most {
			s.lines = []string{cutLine(s.text, int64(len(s.text)))}
			n = written(s.lines)
		}
		if n > left {
			return found[i+1:], found[i+1].start
		}
		left -= n
	}
	return found, start
}

// written is how many bytes the lines take in an answer.
func written(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(encodeLine(l)) + 1
	}
	return n
}

// metaOf is the marker line of a subagent. Only of an Antigravity one the other transcripts of the
// session are asked, for its call.
func (a Archive) metaOf(ctx context.Context, sessionID, id string) string {
	var spawned map[string]marker
	var none int64
	if main, ok := numbersOf(ctx, a.main(sessionID), 1, &none); ok && !main.Other {
		left := int64(countMost)
		main, _ = numbersOf(ctx, a.main(sessionID), 0, &left)
		_, spawned = a.countSubagents(ctx, sessionID, a.subagentIDs(sessionID), main, &left)
	}
	m := a.markerOf(sessionID, id, spawned)
	if m.ToolUseID != nil && len(*m.ToolUseID) > anchorMax {
		m.ToolUseID = nil
	}
	return metaLine(m)
}

// OlderLeftOut is the line that tells a reader which does not know of parts that p is one. It
// prints a result line as text.
func (p Part) OlderLeftOut() string {
	return encodeLine(agyError{Type: "result", Subtype: "qits_older_lines",
		Result: fmt.Sprintf("These are only the newest lines of this session: %d of its %d bytes. `qits update` gets the version of qits that reads the older ones too.",
			p.Size-*p.Older, p.Size)})
}
