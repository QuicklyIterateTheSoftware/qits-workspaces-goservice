package transcripthost

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// A transcript only grows, so what its list entry tells (its span, its turns, the subagents its
// calls started) is counted once and carried on: numbers holds it for the lines before Offset, in a
// small file beside the transcript (transcript.kept). Whoever counts further stores it: the ingest
// after a chunk, a request that finds uncounted lines, and Store.CountHeld for the transcripts of a
// time before. Losing the file costs a new count and nothing else.

const (
	// keptAs starts a stored file, before the hash of the rest. A layout or a rule of counting that
	// changes gets another one: the old files are then no numbers, and the transcripts count again.
	keptAs = "qits-transcript-numbers-1 "
	// checked is how much of the counted lines' start and end tells whether it is still their file.
	checked = 512
	// readBlock is how much is read before the context is asked again.
	readBlock = 64 << 10
)

// transcript is one file of the store.
type transcript struct {
	path string
	// id is the session, or the subagent of a sidechain.
	id        string
	sidechain bool
}

func (a Archive) main(sessionID string) transcript {
	return transcript{path: filepath.Join(a.dir, sessionID+jsonl), id: sessionID}
}

func (a Archive) subagent(sessionID, id string) transcript {
	return transcript{path: filepath.Join(a.dir, sessionID, daemonproto.TranscriptSubagents, "agent-"+id+jsonl), id: id, sidechain: true}
}

// kept is where the numbers of t are stored. A session id starts with no dot, so it is no
// transcript's name nor directory.
func (t transcript) kept() string {
	dir, name := filepath.Split(t.path)
	return dir + "." + strings.TrimSuffix(name, jsonl) + numbersFile
}

const numbersFile = ".numbers"

// numbers are what the whole lines of a transcript before Offset tell.
type numbers struct {
	Offset int64 `json:"offset"`
	// Check is checkOf the transcript at Offset.
	Check string `json:"check"`
	// First and Last are the earliest and the latest timestamp.
	First *time.Time `json:"first,omitempty"`
	Last  *time.Time `json:"last,omitempty"`
	Turns int        `json:"turns"`
	// Other tells that a line is no Antigravity step. Agy has read the lines before it.
	Other bool      `json:"other,omitempty"`
	Agy   agyReader `json:"agy"`
}

// take counts one line.
func (n *numbers) take(line string) {
	if blank(line) {
		return
	}
	step, agy := agyStepOf(line)
	if !agy {
		n.Other = true
	} else if !n.Other {
		n.Agy.lines(line)
	}
	var env envelope
	if json.Unmarshal([]byte(line), &env) != nil {
		return
	}
	stamp, turn := env.Timestamp, false
	if agy {
		stamp, turn = env.CreatedAt, step.turn()
	} else {
		turn = env.turn()
	}
	n.span(timestampOf(stamp))
	if turn {
		n.Turns++
	}
}

// span widens the span to at.
func (n *numbers) span(at *time.Time) {
	if at == nil {
		return
	}
	if n.First == nil || at.Before(*n.First) {
		n.First = at
	}
	if n.Last == nil || at.After(*n.Last) {
		n.Last = at
	}
}

// counted is a transcript's numbers as they are now.
type counted struct {
	numbers
	// tail is the last line, while it has no newline yet.
	tail string
	// whole tells that no line is left to count.
	whole bool
	// read is how many bytes this count took.
	read int64
}

// count counts t on from the stored numbers, and stores what it got to: at most the lines that
// begin in the next most bytes. It stops with ctx.
func count(ctx context.Context, t transcript, most int64) (counted, error) {
	f, err := openRead(t.path)
	if err != nil {
		return counted{}, err
	}
	defer f.Close()
	n, err := t.stored(f)
	if err != nil {
		return counted{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return counted{}, err
	}
	c, from := counted{numbers: n}, n.Offset
	c.tail, c.whole, err = c.advance(ctx, f, info.Size(), most)
	c.read = c.Offset - from
	if c.Offset > from {
		// What is counted stays, also when ctx ended or the read failed further on.
		err = errors.Join(err, t.store(f, c.numbers))
	}
	return c, err
}

// advance counts the whole lines that begin in the next most bytes of f, whose size is size. whole
// tells that it got to the last one; tail is what follows that, "" when it is over maxLine.
func (n *numbers) advance(ctx context.Context, f io.ReaderAt, size, most int64) (tail string, whole bool, err error) {
	from := n.Offset
	r := bufio.NewReaderSize(io.NewSectionReader(f, from, size-from), readBlock)
	var line []byte
	var length int64
	for n.Offset < size && n.Offset-from < most {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		part, err := r.ReadSlice('\n')
		length += int64(len(part))
		fits := length <= int64(maxLine)+2 // its line end
		if fits {
			line = append(line, part...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if !fits {
				line = nil
			}
			return string(line), true, nil
		case err != nil:
			return "", false, err
		}
		if fits {
			n.takeLine(line)
		}
		n.Offset += length
		line, length = line[:0], 0
	}
	return "", n.Offset >= size, nil
}

// takeLine counts a line with its newline. A carriage return ends a line too (eachLine).
func (n *numbers) takeLine(line []byte) {
	text := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
	if bytes.IndexByte(text, '\r') < 0 {
		if len(text) <= maxLine {
			n.take(string(text))
		}
		return
	}
	_ = eachLine(bytes.NewReader(text), func(l string) bool { n.take(l); return true })
}

// stored are the numbers kept for t, whose open file is f. They are those of an uncounted
// transcript when there are none, when they are damaged or of another layout, and when f is not the
// file they were counted in: shorter, or with other bytes before their offset.
func (t transcript) stored(f *os.File) (numbers, error) {
	none := numbers{Agy: agyReader{id: t.id, sidechain: t.sidechain}}
	raw, err := readKept(t.kept())
	if err != nil {
		return none, nil
	}
	sum, body, _ := bytes.Cut(bytes.TrimPrefix(raw, []byte(keptAs)), []byte("\n"))
	n := none
	if !bytes.HasPrefix(raw, []byte(keptAs)) || string(sum) != hashOf(body) || json.Unmarshal(body, &n) != nil {
		return none, nil
	}
	info, err := f.Stat()
	if err != nil {
		return none, err
	}
	if n.Offset <= 0 || n.Offset > info.Size() {
		return none, nil
	}
	check, err := checkOf(f, n.Offset)
	if err != nil {
		return none, err
	}
	if check != n.Check {
		return none, nil
	}
	return n, nil
}

func readKept(path string) ([]byte, error) {
	f, err := openRead(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// keeping lets one goroutine at a time compare and replace stored numbers.
var keeping sync.Mutex

// store keeps n for t, whose open file is f, unless numbers that go further are kept. The file is
// replaced in one step. A second process, during a deploy, can put back older numbers, which are
// right too and only count again.
func (t transcript) store(f *os.File, n numbers) error {
	var err error
	if n.Check, err = checkOf(f, n.Offset); err != nil {
		return err
	}
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	keeping.Lock()
	defer keeping.Unlock()
	if held, err := t.stored(f); err != nil || held.Offset >= n.Offset {
		return err
	}
	next, err := os.CreateTemp(filepath.Dir(t.path), filepath.Base(t.kept())+".*")
	if err != nil {
		return err
	}
	_, err = next.WriteString(keptAs + hashOf(body) + "\n" + string(body))
	if err = errors.Join(err, next.Close()); err == nil {
		err = os.Rename(next.Name(), t.kept())
	}
	if err != nil {
		_ = os.Remove(next.Name())
	}
	return err
}

// checkOf tells the lines of f before offset from others: their first and last bytes, hashed. The
// last ones hold a time and an id, and what precedes them was counted when they came.
func checkOf(f io.ReaderAt, offset int64) (string, error) {
	n := min(offset, checked)
	b := make([]byte, 2*n)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, n), b[:n]); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(io.NewSectionReader(f, offset-n, n), b[n:]); err != nil {
		return "", err
	}
	return hashOf(b), nil
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
