package transcripthost

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/redact"
)

// Stored transcripts keep no platform token (qits-4720). A tool's output is a transcript line,
// and a transcript is readable by more accounts than the one whose token a tool printed, so the
// ingest masks every token in a chunk before it is stored (redact.Tokens, the same length, so
// the daemon's source byte offsets still hold), Append masks one that straddles two chunks, and
// RedactHeld masks what was stored before.

// maskStraddle masks a token that starts in the bytes already held and ends in data: the daemon
// cuts a line longer than its chunk into several chunks, so a token can be cut too. It is done
// here, under Append's locks, rather than left to a later RedactHeld pass, because that pass
// runs once per store (redactedMarker) and would never see a token cut after it ran.
//
// At most TokenLen-1 bytes before offset can hold a token's start that data ends, and at most
// TokenLen-1 bytes of data its end, so only those are read; no token fits wholly in either, so
// every match there straddles. The held part is masked on disk first, then data's part in the
// returned data. A token inside data is already masked by the ingest.
func maskStraddle(f *os.File, offset int64, data string) (string, error) {
	back := min(offset, int64(redact.TokenLen-1))
	if back == 0 || data == "" {
		return data, nil
	}
	head := data[:min(len(data), redact.TokenLen-1)]
	window := make([]byte, int(back)+len(head))
	if _, err := f.ReadAt(window[:back], offset-back); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	copy(window[back:], head)
	matches := redact.Matches(window)
	if len(matches) == 0 {
		return data, nil
	}
	m := matches[0]
	inHeld := int(back) - m[0]
	if _, err := f.WriteAt([]byte(redact.Mask[:inHeld]), offset-back+int64(m[0])); err != nil {
		return "", err
	}
	return redact.Mask[inHeld:] + data[m[1]-int(back):], nil
}

// redactedMarker in the store's root records that RedactHeld went through every file once.
const redactedMarker = ".qits-4720-redacted"

// redactBlock is how much of a file RedactHeld reads at a time.
const redactBlock = 1 << 20

// Redacted is what RedactHeld did. It holds counts only, never what was masked.
type Redacted struct {
	Skipped  bool
	Examined int
	Changed  int
	Masked   int
}

// RedactHeld masks, in place and at the same length, every platform token in every transcript
// the store holds (*.jsonl under the root), and leaves a marker in the root when it got through
// every file, so a later start skips it. It is idempotent: a masked token is no longer one. Each
// file is rewritten under the locks Append takes, so it never races an append, and no link is
// followed. A file without a token is not written. Only counts are logged.
func (s *Store) RedactHeld(ctx context.Context, log *slog.Logger) (Redacted, error) {
	if log == nil {
		log = slog.Default()
	}
	marker := filepath.Join(s.root, redactedMarker)
	if _, err := os.Lstat(marker); err == nil {
		return Redacted{Skipped: true}, nil
	}
	var r Redacted
	failed := 0
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && path == s.root {
				return fs.SkipAll
			}
			failed++
			log.Debug("could not read a directory of the transcript store", "path", path, "error", err)
			return nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), jsonl) {
			return nil
		}
		r.Examined++
		n, err := s.redactFile(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed++
			log.Debug("could not mask the tokens in a transcript", "path", path, "error", err)
			return nil
		}
		if n > 0 {
			r.Changed++
			r.Masked += n
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	if failed > 0 {
		log.Warn("masked the platform tokens in the stored transcripts, but not in every file; retried at the next start",
			"examined", r.Examined, "changed", r.Changed, "masked", r.Masked, "failed", failed)
		return r, nil
	}
	if err := os.MkdirAll(s.root, 0o750); err != nil {
		return r, err
	}
	if err := os.WriteFile(marker, []byte("platform tokens masked in every stored transcript (qits-4720)\n"), 0o640); err != nil {
		return r, err
	}
	log.Info("masked the platform tokens in the stored transcripts",
		"examined", r.Examined, "changed", r.Changed, "masked", r.Masked)
	return r, nil
}

// redactFile masks every token in one file in place and answers how many it masked.
func (s *Store) redactFile(ctx context.Context, path string) (int, error) {
	m := &s.stripes[stripe(path)]
	m.Lock()
	defer m.Unlock()
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	size := info.Size()
	buf := make([]byte, redactBlock)
	masked := 0
	// Blocks overlap by TokenLen-1 bytes, so a token cut by one block's end is whole in the
	// next. A token masked in one block reads back masked in the next, so none counts twice.
	for pos := int64(0); pos < size; {
		if err := ctx.Err(); err != nil {
			return masked, err
		}
		block := buf[:min(int64(len(buf)), size-pos)]
		if _, err := io.ReadFull(io.NewSectionReader(f, pos, int64(len(block))), block); err != nil {
			return masked, err
		}
		for _, at := range redact.Matches(block) {
			if _, err := f.WriteAt([]byte(redact.Mask), pos+int64(at[0])); err != nil {
				return masked, err
			}
			masked++
		}
		if pos+int64(len(block)) >= size {
			break
		}
		pos += int64(len(block) - (redact.TokenLen - 1))
	}
	return masked, nil
}
