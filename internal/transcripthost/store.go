// Package transcripthost keeps the agent transcripts workspace daemons ship over the control
// socket (Java transcripthost and daemonhost.TranscriptIngest, qits-1752): the store on this
// service's own volume, the read side the session APIs answer from, the usage each new line
// records (AgentUsageRecorded, qits-2675), and the restore of a held session to a daemon
// (qits-2088).
//
// Nothing from the wire becomes a path unchecked: the agent is a UUID, and a session id or file
// name must match the protocol's grammar (daemonproto.ValidSessionID, ValidTranscriptFile)
// before a path is built from it, and the path must stay under the agent's directory. Files are
// opened without following symbolic links.
package transcripthost

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

// ErrAddress is an agent, session id, file or range outside the grammar. Nothing was written.
var ErrAddress = errors.New("transcripthost: not a transcript address")

const (
	jsonl   = ".jsonl"
	stripes = 64
)

// maxLine bounds one transcript line this service reads into memory. A longer line is skipped: a
// daemon cannot make the service hold an unbounded line. A variable only so tests can lower it.
var maxLine = 32 << 20

// Store is the transcripts on disk (TranscriptStore). The layout is the harness's own, one
// directory per agent: <root>/<agentId>/<sessionId>.jsonl and
// <root>/<agentId>/<sessionId>/subagents/agent-<id>.jsonl.
//
// A chunk is appended only at the size held for its file; anything else answers the held size,
// which the daemon is resynced to. Appends to one file are serialized by a lock striped on its
// path, and by an advisory file lock, so two processes during a deploy cannot interleave.
type Store struct {
	root    string
	stripes [stripes]sync.Mutex
}

// NewStore is the store under root. The root is created on the first append.
func NewStore(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("transcripthost: the transcript store has no root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	return &Store{root: filepath.Clean(abs)}, nil
}

// Root is the store's directory.
func (s *Store) Root() string { return s.root }

// AgentDir is <root>/<agentId>: every session the agent's daemon shipped.
func (s *Store) AgentDir(agent uuid.UUID) (string, error) {
	if agent == uuid.Nil {
		return "", fmt.Errorf("%w: a transcript belongs to an agent", ErrAddress)
	}
	return filepath.Join(s.root, agent.String()), nil
}

// fileOf is the path a checked (agent, session, file) address names.
func (s *Store) fileOf(agent uuid.UUID, session, file string) (string, error) {
	if !daemonproto.ValidSessionID(session) {
		return "", fmt.Errorf("%w: session id %q", ErrAddress, cut(session))
	}
	if !daemonproto.ValidTranscriptFile(file) {
		return "", fmt.Errorf("%w: file %q", ErrAddress, cut(file))
	}
	dir, err := s.AgentDir(agent)
	if err != nil {
		return "", err
	}
	var target string
	if file == daemonproto.TranscriptMain {
		target = filepath.Join(dir, session+jsonl)
	} else {
		target = filepath.Join(dir, session, daemonproto.TranscriptSubagents,
			strings.TrimPrefix(file, daemonproto.TranscriptSubagents+"/"))
	}
	if !strings.HasPrefix(target, dir+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q leaves its agent", ErrAddress, cut(file))
	}
	return target, nil
}

// Appended is what Append did: whether it wrote, and the bytes held afterwards (the size to
// resync the daemon to when it did not write).
type Appended struct {
	Appended bool
	Size     int64
}

// Append writes data at offset to one of an agent session's files, when offset is the size held.
// file is "main" or "subagents/agent-<id>.jsonl". An address outside the grammar is ErrAddress.
func (s *Store) Append(agent uuid.UUID, session, file string, offset int64, data string) (Appended, error) {
	if offset < 0 {
		return Appended{}, fmt.Errorf("%w: offset %d is negative", ErrAddress, offset)
	}
	target, err := s.fileOf(agent, session, file)
	if err != nil {
		return Appended{}, err
	}
	m := &s.stripes[stripe(target)]
	m.Lock()
	defer m.Unlock()
	held, err := sizeOf(target)
	if err != nil {
		return Appended{}, err
	}
	if offset != held {
		return Appended{Size: held}, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return Appended{}, err
	}
	// Read-write and not O_APPEND: a token straddling the end held is masked in place
	// (maskStraddle), and Linux appends every pwrite on an O_APPEND file.
	f, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o640)
	if err != nil {
		return Appended{}, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return Appended{}, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	info, err := f.Stat()
	if err != nil {
		return Appended{}, err
	}
	if info.Size() != offset {
		return Appended{Size: info.Size()}, nil
	}
	data, err = maskStraddle(f, offset, data)
	if err != nil {
		return Appended{}, err
	}
	n, err := f.WriteAt([]byte(data), offset)
	if err != nil {
		return Appended{}, err
	}
	return Appended{Appended: true, Size: held + int64(n)}, nil
}

// Files are the files held for one of an agent's sessions: every sidechain by name, then "main"
// last, so a restore that stops part way never leaves the main file without them. Empty when the
// main file is not held.
func (s *Store) Files(agent uuid.UUID, session string) ([]string, error) {
	main, err := s.fileOf(agent, session, daemonproto.TranscriptMain)
	if err != nil {
		return nil, err
	}
	if !regular(main) {
		return nil, nil
	}
	var files []string
	entries, err := os.ReadDir(filepath.Join(filepath.Dir(main), session, daemonproto.TranscriptSubagents))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		file := daemonproto.TranscriptSubagents + "/" + e.Name()
		if e.Type().IsRegular() && daemonproto.ValidTranscriptFile(file) {
			files = append(files, file)
		}
	}
	slices.Sort(files)
	return append(files, daemonproto.TranscriptMain), nil
}

// Chunk is what Read found: the bytes from the offset as text, never a split UTF-8 character;
// the offset after them; and whether they reach the end of the file.
type Chunk struct {
	Data string
	Next int64
	Last bool
}

// Read reads up to max bytes of one held file from offset, cut back to a UTF-8 character
// boundary. Offsets count bytes on disk, as Append's do.
func (s *Store) Read(agent uuid.UUID, session, file string, offset int64, max int) (Chunk, error) {
	if offset < 0 {
		return Chunk{}, fmt.Errorf("%w: offset %d is negative", ErrAddress, offset)
	}
	if max < utf8.UTFMax {
		return Chunk{}, fmt.Errorf("%w: a chunk must hold at least one character", ErrAddress)
	}
	target, err := s.fileOf(agent, session, file)
	if err != nil {
		return Chunk{}, err
	}
	f, err := openRead(target)
	if err != nil {
		return Chunk{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Chunk{}, err
	}
	size := info.Size()
	from := min(offset, size)
	// One byte past the cap, to see whether the cap cuts through a character.
	buf := make([]byte, min(int64(max)+1, size-from))
	read, err := io.ReadFull(io.NewSectionReader(f, from, int64(len(buf))), buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return Chunk{}, err
	}
	length := min(read, max)
	last := from+int64(length) >= size
	if !last && read > length {
		cut := length
		for cut > 0 && buf[cut]&0xC0 == 0x80 {
			cut--
		}
		if cut > 0 {
			length = cut
		}
	}
	return Chunk{Data: string(buf[:length]), Next: from + int64(length), Last: last}, nil
}

// SessionIDs are the sessions held for an agent: every <sessionId>.jsonl in its directory whose
// name is a session id, sorted. Empty when it shipped none.
func (s *Store) SessionIDs(agent uuid.UUID) ([]string, error) {
	dir, err := s.AgentDir(agent)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), jsonl)
		if ok && e.Type().IsRegular() && daemonproto.ValidSessionID(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// CompleteLines calls line with every complete line of one held file that ends in the bytes
// [from, to), without its line end, in order (qits-2675: usage is read from what a chunk newly
// appended). A line that started before from is read whole from its start; a line not ended by
// a newline before to is not read: the chunk that ends it reads it.
func (s *Store) CompleteLines(agent uuid.UUID, session, file string, from, to int64, line func(string)) error {
	if from < 0 || to < from {
		return fmt.Errorf("%w: not a byte range: %d..%d", ErrAddress, from, to)
	}
	target, err := s.fileOf(agent, session, file)
	if err != nil {
		return err
	}
	f, err := openRead(target)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	until := min(to, info.Size())
	end, err := lastNewline(f, from, until)
	if err != nil || end < 0 {
		return err
	}
	before, err := lastNewline(f, 0, from)
	if err != nil {
		return err
	}
	start := before + 1
	return eachLine(io.NewSectionReader(f, start, end+1-start), func(l string) bool { line(l); return true })
}

// lastNewline is the position of the last '\n' in [from, until), or -1.
func lastNewline(r io.ReaderAt, from, until int64) (int64, error) {
	buf := make([]byte, 8192)
	for pos := until; pos > from; {
		blockStart := max(from, pos-int64(len(buf)))
		block := buf[:pos-blockStart]
		if _, err := r.ReadAt(block, blockStart); err != nil && !errors.Is(err, io.EOF) {
			return -1, err
		}
		if i := bytes.LastIndexByte(block, '\n'); i >= 0 {
			return blockStart + int64(i), nil
		}
		pos = blockStart
	}
	return -1, nil
}

// eachLine calls line with every line of r, as Java's readLine splits them: on "\n", "\r\n" or
// "\r", until line answers false. A line longer than maxLine is skipped.
func eachLine(r io.Reader, line func(string) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var b strings.Builder
	long := false
	pendingCR := false
	more := true
	flush := func() {
		if !long {
			more = line(b.String())
		}
		b.Reset()
		long = false
	}
	for {
		chunk, err := br.ReadSlice('\n')
		for _, c := range chunk {
			switch {
			case pendingCR && c == '\n':
				pendingCR = false
				continue
			case c == '\r':
				flush()
				pendingCR = true
			case c == '\n':
				flush()
				pendingCR = false
			}
			if !more {
				return nil
			}
			if c == '\r' || c == '\n' {
				continue
			}
			pendingCR = false
			if b.Len() >= maxLine {
				long = true
				continue
			}
			b.WriteByte(c)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if b.Len() > 0 || long {
				flush()
			}
			return nil
		case err != nil:
			return err
		}
	}
}

// sizeOf is the bytes held in path: 0 when it does not exist. A link or a directory is refused.
func sizeOf(path string) (int64, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: %s is not a file", ErrAddress, filepath.Base(path))
	}
	return info.Size(), nil
}

// regular tells whether path is a regular file, not following a link.
func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// openRead opens a regular file for reading, never through a link.
func openRead(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}

func stripe(path string) int {
	h := uint32(2166136261)
	for i := 0; i < len(path); i++ {
		h = (h ^ uint32(path[i])) * 16777619
	}
	return int(h % stripes)
}

// cut bounds untrusted text in an error message.
func cut(s string) string {
	if len(s) > 64 {
		return s[:64] + "…"
	}
	return s
}
