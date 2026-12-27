package transcripthost

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
)

const (
	// newLeast is how much of a transcript the ingest lets come before it counts on: a list reads
	// less than that of each. It spares a write for every chunk.
	newLeast = 64 << 10
	// newMost is how much the ingest counts after one chunk. It is more than a chunk has, so it
	// also gets through what was not counted before, without holding up the other daemons.
	newMost = 1 << 20

	// heldStep is how much CountHeld counts between two pauses, and stores: a stop loses no more.
	heldStep = 4 << 20
	// heldLeast is what a file that is counted already weighs in the pauses.
	heldLeast = 32 << 10
	// leftOver is how old an unfinished stored file is that nobody finishes any more.
	leftOver = time.Hour
)

// heldRate is how many bytes a second CountHeld reads. It has no hurry: the ingest and the lists
// do without it. A variable only so tests need not wait.
var heldRate int64 = 16 << 20

// countNew counts what was appended to a transcript, once it is worth storing.
func (s *Store) countNew(ctx context.Context, agent uuid.UUID, session, file string) error {
	path, err := s.fileOf(agent, session, file)
	if err != nil {
		return err
	}
	t := transcriptAt(path)
	f, err := openRead(path)
	if err != nil {
		return err
	}
	defer f.Close()
	n, err := t.stored(f)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || info.Size()-n.Offset < newLeast {
		return err
	}
	_, err = count(ctx, t, newMost)
	return err
}

// transcriptAt is the transcript whose file is path.
func transcriptAt(path string) transcript {
	id := strings.TrimSuffix(filepath.Base(path), jsonl)
	if filepath.Base(filepath.Dir(path)) == daemonproto.TranscriptSubagents {
		return transcript{path: path, id: strings.TrimPrefix(id, "agent-"), sidechain: true}
	}
	return transcript{path: path, id: id}
}

// CountHeld counts every transcript the store holds that is not counted to its end: those stored
// before there were numbers, and what a version of this service that knows none has added. It goes
// one file after the other, the last changed first, at heldRate, and stores as it goes, so a stop
// and a new start go on where it was. It also removes the numbers of a transcript that is gone.
func (s *Store) CountHeld(ctx context.Context, log *slog.Logger) error {
	type held struct {
		path    string
		changed time.Time
	}
	var files []held
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !d.Type().IsRegular() {
			return nil // what cannot be read has no numbers
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.HasSuffix(d.Name(), jsonl) {
			files = append(files, held{path, info.ModTime()})
		} else if goneOrLeft(path, info) {
			_ = os.Remove(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortStableFunc(files, func(a, b held) int { return cmp.Compare(b.changed.UnixNano(), a.changed.UnixNano()) })
	began, failed, bytes := time.Now(), 0, int64(0)
	for _, file := range files {
		for whole := false; !whole; {
			c, err := count(ctx, transcriptAt(file.path), heldStep)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					failed++
					log.Warn("could not count a transcript", "path", file.path, "error", err)
				}
				break
			}
			whole = c.whole
			bytes += c.read
			pause := time.Duration(float64(max(c.read, heldLeast)) / float64(heldRate) * float64(time.Second))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
			}
		}
	}
	log.Info("counted the stored transcripts", "transcripts", len(files), "bytes", bytes, "failed", failed,
		"took", time.Since(began).Round(time.Second))
	return nil
}

// goneOrLeft tells whether path holds numbers nobody reads: their transcript is gone, or they were
// never finished.
func goneOrLeft(path string, info fs.FileInfo) bool {
	name, after, ok := strings.Cut(info.Name(), numbersFile)
	if !ok || !strings.HasPrefix(name, ".") {
		return false
	}
	if after != "" {
		return strings.HasPrefix(after, ".") && time.Since(info.ModTime()) > leftOver
	}
	_, err := os.Lstat(filepath.Join(filepath.Dir(path), strings.TrimPrefix(name, ".")+jsonl))
	return errors.Is(err, fs.ErrNotExist)
}
