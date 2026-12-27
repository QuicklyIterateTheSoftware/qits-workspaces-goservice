// Package projectmemory keeps the Claude Code memory files of each project and syncs them with the
// sessions volumes of its workspaces (qits-5408). A project has one sessions volume per node, so an agent
// whose workspace moves to another machine finds another, empty one; the sync, before each start of an
// agent, fills it.
//
// A memory file is .claude/projects/<folder>/memory/<file>; its path here is <folder>/<file>. decide is
// the table that says what happens to a path. "Here" is the volume, "held" is the platform's copy.
package projectmemory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

const (
	// maxAgain is how often a path is decided again because an agent wrote it meanwhile.
	maxAgain = 3
	// keepVersions is how many lost contents a file keeps.
	keepVersions = 5
	// unlockWait bounds giving the database's lock back.
	unlockWait = 5 * time.Second
)

// Service syncs the projects' memory files. Make it with New.
type Service struct {
	DB           *db.Pool
	Daemon       Daemon
	Repositories lifecycle.Repositories
	Log          *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	mu sync.Mutex
	// locks has one entry per project synced since the start: a channel that holds one value while a sync
	// of the project runs.
	locks map[uuid.UUID]chan struct{}
}

// New makes s ready.
func New(s *Service) *Service {
	s.locks = map[uuid.UUID]chan struct{}{}
	return s
}

// Sync syncs the memory files of the workspace's project with its volume, both ways. It does nothing for an
// ad-hoc workspace and for one without a project, whose .claude/projects is shared with others, and with a daemon from before
// the memory files. A file that could not be synced does not stop the others; the error then says how
// many there are. Bound it with ctx: what it did not get to, a later one does.
func (s *Service) Sync(ctx context.Context, workspaceID int64) error {
	project, folder, ok, err := s.projectOf(ctx, workspaceID)
	if err != nil || !ok {
		return err
	}
	// First the lock of this process, so that the syncs that wait hold no database connection.
	release, err := s.lock(ctx, project)
	if err != nil {
		return err
	}
	defer release()
	conn, unlock, err := s.lockDatabase(ctx, project)
	if err != nil {
		return err
	}
	defer unlock()
	r := &run{Service: s, project: project, folder: folder, volume: Volume{s.Daemon, workspaceID}, conn: conn, q: store.New(conn)}
	err = r.sync(ctx)
	if errors.Is(err, ErrNoDoors) {
		s.log().Debug("a workspace's daemon does not know the memory files; they are not synced", "workspace", workspaceID)
		return nil
	}
	if r.stored+r.written+r.deleted > 0 {
		s.log().Info("synced a project's memory files", "workspace", workspaceID, "project", project,
			"stored", r.stored, "written", r.written, "deleted", r.deleted)
	}
	return err
}

// projectOf is the project of the workspace's repository. folder is the only one to sync when the workspace
// may share its sessions volume with other projects (lifecycle.SharesSessions), "" for all. A container from
// before the sharing has its project's own volume and is not told apart: its agents use that folder too.
//
// The daemon is never asked. An ad-hoc workspace has none here: its
// container, on a person's machine, gets no sessions volume of the project, so its .claude/projects may
// hold the sessions and memory of other projects.
func (s *Service) projectOf(ctx context.Context, workspaceID int64) (none uuid.UUID, folder string, _ bool, _ error) {
	row, err := store.New(s.DB).FindActiveWorkspace(ctx, workspaceID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.Adhoc {
		return none, "", false, nil
	}
	if err != nil {
		return none, "", false, fmt.Errorf("the workspace could not be read: %w", err)
	}
	repo, found, err := s.Repositories.FindWithProject(ctx, row.Repository().Key())
	if err != nil {
		return none, "", false, fmt.Errorf("the workspace's project could not be looked up: %w", err)
	}
	if !found {
		return none, "", false, nil
	}
	id, err := uuid.Parse(strings.TrimSpace(repo.ProjectID))
	if err != nil || id == uuid.Nil {
		return none, "", false, nil
	}
	// Its row is written before the container is requested, and outlives it.
	filled, err := store.New(s.DB).WasWorkspaceFilled(ctx, workspaceID)
	if err != nil {
		return none, "", false, fmt.Errorf("the workspace's directory could not be read: %w", err)
	}
	if lifecycle.SharesSessions(row, repo.ProjectSlug, filled) {
		folder = lifecycle.ClaudeFolder(repo.ProjectSlug)
	}
	return id, folder, true, nil
}

// lock waits for the project's turn in this process.
func (s *Service) lock(ctx context.Context, project uuid.UUID) (func(), error) {
	s.mu.Lock()
	l := s.locks[project]
	if l == nil {
		l = make(chan struct{}, 1)
		s.locks[project] = l
	}
	s.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("another sync of the project's memory files did not end: %w", ctx.Err())
	}
}

// lockDatabase waits for the project's turn against another replica. The lock is the connection's, so no
// transaction is open while a daemon is called; and since the sync writes on this same connection, one
// that loses it, and with it the lock, can write nothing more.
func (s *Service) lockDatabase(ctx context.Context, project uuid.UUID) (*pgxpool.Conn, func(), error) {
	conn, err := s.DB.Acquire(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("no database connection: %w", err)
	}
	q := store.New(conn)
	unlock := func() {
		defer conn.Release()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unlockWait)
		defer cancel()
		if done, err := q.UnlockProjectMemory(ctx, project); err != nil || !done {
			_ = conn.Conn().Close(ctx) // the lock ends with its connection, which the pool then drops
		}
	}
	if err := q.LockProjectMemory(ctx, project); err != nil {
		unlock()
		return nil, nil, fmt.Errorf("the lock of the project's memory files was not given: %w", err)
	}
	return conn, unlock, nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// run is one sync, under the project's locks.
//
// A sync can end at any point: its time is up, the service stops, the daemon goes. What is left must then
// be repeated by the next one, and never be read as something else. So:
//   - What the volume's file loses is stored before the daemon is asked to overwrite or delete it.
//   - A file taken from the volume, and what the volume has "seen", are one transaction.
//   - "Seen" follows a write to the volume only once the daemon confirmed it. Were it written first, the
//     file that never arrived would read as deleted there. Written late, or never, it costs only that
//     the same content is found on both sides, or a conflict that keeps both texts.
//   - The daemon checks the hash the sync decided on, so an agent that writes meanwhile loses nothing.
type run struct {
	*Service
	project uuid.UUID
	folder  string // the only one to sync, "" for all
	volume  Volume
	conn    *pgxpool.Conn
	q       *store.Queries

	volumeID uuid.UUID
	held     map[string]held
	seen     map[string]string

	stored, written, deleted int
}

// fatal ends a sync: with the database or the daemon gone, no other file would fare better.
type fatal struct{ error }

func (f fatal) Unwrap() error { return f.error }

func (r *run) sync(ctx context.Context) error {
	list, err := r.volume.List(ctx)
	if err != nil {
		return err
	}
	r.volumeID = list.VolumeID
	if err := r.load(ctx); err != nil {
		return err
	}
	files, skipped, missing := map[string]here{}, map[string]bool{}, here{is: absent}
	if !list.Complete {
		missing.is = unlisted
	}
	for _, p := range list.Skipped {
		skipped[p] = true
	}
	for _, f := range list.Files {
		files[f.Path] = here{is: present, sha: f.SHA256, modified: f.Modified}
	}
	for p := range r.held {
		if _, listed := files[p]; !listed {
			files[p] = missing
		}
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		if !skipped[p] && (r.folder == "" || strings.HasPrefix(p, r.folder+"/")) {
			paths = append(paths, p)
		}
	}
	// The indexes last: which files are held is settled then.
	slices.SortFunc(paths, func(a, b string) int {
		if x, y := isIndex(a), isIndex(b); x != y {
			if x {
				return 1
			}
			return -1
		}
		return cmp.Compare(a, b)
	})
	if len(skipped) > 0 || !list.Complete {
		r.log().Debug("a workspace's list of memory files leaves some out", "workspace", r.volume.WorkspaceID,
			"skipped", len(skipped), "complete", list.Complete)
	}
	failed, first := 0, error(nil)
	for _, p := range paths {
		err := r.path(ctx, p, files[p])
		if errors.Is(err, errBinary) {
			r.log().Info("a memory file holds a NUL byte; it is left alone", "workspace", r.volume.WorkspaceID, "path", p)
			continue
		}
		var end fatal
		switch {
		case err == nil:
			continue
		case errors.As(err, &end) || errors.Is(err, errUnanswered) || ctx.Err() != nil:
			return fmt.Errorf("the sync ended at %s: %w", p, err)
		}
		if failed++; first == nil {
			first = fmt.Errorf("%s: %w", p, err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d memory files were not synced, the first is %w", failed, len(paths), first)
	}
	return nil
}

func isIndex(path string) bool { return strings.HasSuffix(path, "/"+indexFile) }

func (r *run) load(ctx context.Context) error {
	files, err := r.q.ListProjectMemoryFiles(ctx, r.project)
	if err != nil {
		return fmt.Errorf("the held memory files could not be read: %w", err)
	}
	r.held = make(map[string]held, len(files))
	for _, f := range files {
		r.held[f.Path] = held{sha: f.Sha256, modified: f.ModifiedAt, deleted: f.DeletedAt}
	}
	seen, err := r.q.ListProjectMemorySeen(ctx, store.ListProjectMemorySeenParams{ProjectID: r.project, VolumeID: r.volumeID})
	if err != nil {
		return fmt.Errorf("the volume's last sync could not be read: %w", err)
	}
	r.seen = make(map[string]string, len(seen))
	for _, f := range seen {
		r.seen[f.Path] = f.Sha256
	}
	return nil
}

// path syncs one path. When an agent changed the file meanwhile it is read and decided again, maxAgain
// times at most; the change has its daemon ask for another sync anyway.
func (r *run) path(ctx context.Context, path string, h here) error {
	var content []byte // of h, once it was read
	for again := 0; ; again++ {
		act := decide(h, r.held[path], r.seen[path], r.now())
		changed := false
		if act.needsHere() && content == nil {
			fresh, text, err := r.read(ctx, path)
			if err != nil {
				return err
			}
			changed = fresh.is != h.is || fresh.sha != h.sha
			h, content = fresh, text
		}
		if !changed {
			err := r.do(ctx, path, act, h, content)
			if !errors.Is(err, ErrChanged) && !errors.Is(err, ErrNoFile) {
				return err
			}
			if h, content, err = r.read(ctx, path); err != nil {
				return err
			}
		}
		if again == maxAgain {
			r.log().Info("a memory file changes while it is synced; it is left to the next sync",
				"workspace", r.volume.WorkspaceID, "path", path)
			return nil
		}
	}
}

// read reads the volume's file. One that is gone is unlisted and not absent: only a whole list tells a
// deletion, since the file may also have become one the daemon skips.
func (r *run) read(ctx context.Context, path string) (here, []byte, error) {
	f, content, err := r.volume.Read(ctx, path)
	if errors.Is(err, ErrNoFile) || errors.Is(err, ErrChanged) {
		return here{is: unlisted}, nil, nil
	}
	if err != nil {
		return here{}, nil, err
	}
	if content == nil {
		content = []byte{}
	}
	return here{is: present, sha: f.SHA256, modified: f.Modified}, content, nil
}

// do carries one action out.
func (r *run) do(ctx context.Context, path string, act action, h here, content []byte) error {
	k, now := r.held[path], r.now()
	switch act {
	case see:
		return r.sawHere(ctx, path, h.sha)
	case forget:
		return r.forget(ctx, path)
	case markDeleted:
		return r.markDeleted(ctx, path, now)
	case take:
		return r.take(ctx, path, content, h, false)
	case deleteHere, deletionWins:
		if act == deletionWins {
			if err := r.keep(ctx, path, content, h, now); err != nil {
				return err
			}
		}
		if err := r.volume.Delete(ctx, path, h.sha); err != nil {
			return err
		}
		r.deleted++
		return r.forget(ctx, path)
	case hereWins, heldWins, writeHere:
		if act != writeHere && isIndex(path) {
			if merged, err := r.mergeIndex(ctx, path, act, h, content); merged || err != nil {
				return err
			}
		}
		if act == hereWins {
			return r.take(ctx, path, content, h, true)
		}
		if act == heldWins {
			if err := r.keep(ctx, path, content, h, now); err != nil {
				return err
			}
		}
		row, err := r.row(ctx, path)
		if err != nil {
			return err
		}
		return r.writeHere(ctx, path, row.Content, k, h)
	}
	return nil
}

// mergeIndex writes an index both sides changed, merged, to both. merged = false when the newer text
// already has every line it would get. The merged text has the newer one's time: a sync cut short between
// the two writes then finds a tie, which the held, merged text wins.
func (r *run) mergeIndex(ctx context.Context, path string, act action, h here, content []byte) (merged bool, _ error) {
	row, err := r.row(ctx, path)
	if err != nil {
		return false, err
	}
	newer, older, at := string(content), string(row.Content), h.modified
	if act == heldWins {
		newer, older, at = older, newer, row.ModifiedAt
	}
	folder := strings.TrimSuffix(path, indexFile)
	text := []byte(mergeIndex(newer, older, func(file string) bool {
		k, ok := r.held[folder+file]
		return ok && k.deleted == nil
	}))
	if string(text) == newer || len(text) > maxContent {
		return false, nil
	}
	now := r.now()
	k := held{sha: sha(text), modified: instant(at, now)}
	err = r.tx(ctx, func(q *store.Queries) error {
		if act == hereWins {
			err = q.KeepHeldProjectMemoryVersion(ctx, store.KeepHeldProjectMemoryVersionParams{ProjectID: r.project, Path: path, KeptAt: now})
		} else {
			err = q.KeepProjectMemoryVersion(ctx, r.version(path, content, h, now))
		}
		if err != nil {
			return err
		}
		return r.put(ctx, q, path, text, k)
	})
	if err != nil {
		return false, err
	}
	r.held[path] = k
	r.stored++
	return true, r.writeHere(ctx, path, text, k, h)
}

// writeHere writes a held content to the volume, whose file is still h. "Seen" follows the daemon's word.
func (r *run) writeHere(ctx context.Context, path string, content []byte, k held, h here) error {
	if err := r.volume.Write(ctx, path, content, k.modified, h.sha); err != nil {
		return err
	}
	r.written++
	return r.sawHere(ctx, path, k.sha)
}

// take holds the volume's file. lost: what was held lost a conflict.
func (r *run) take(ctx context.Context, path string, content []byte, h here, lost bool) error {
	now := r.now()
	if before, ok := r.held[path]; (!ok || before.deleted != nil) && r.live() >= maxFiles {
		return fmt.Errorf("the project has %d memory files already", maxFiles)
	}
	k := held{sha: h.sha, modified: instant(h.modified, now)}
	err := r.tx(ctx, func(q *store.Queries) error {
		if lost {
			if err := q.KeepHeldProjectMemoryVersion(ctx, store.KeepHeldProjectMemoryVersionParams{ProjectID: r.project, Path: path, KeptAt: now}); err != nil {
				return err
			}
		}
		if err := r.put(ctx, q, path, content, k); err != nil {
			return err
		}
		return q.SeeProjectMemory(ctx, store.SeeProjectMemoryParams{ProjectID: r.project, VolumeID: r.volumeID, Path: path, Sha256: h.sha})
	})
	if err != nil {
		return err
	}
	r.held[path], r.seen[path] = k, h.sha
	r.stored++
	return nil
}

func (r *run) live() int {
	n := 0
	for _, k := range r.held {
		if k.deleted == nil {
			n++
		}
	}
	return n
}

// put writes the held row and trims its versions.
func (r *run) put(ctx context.Context, q *store.Queries, path string, content []byte, k held) error {
	if err := q.PutProjectMemoryFile(ctx, store.PutProjectMemoryFileParams{ProjectID: r.project, Path: path, Content: content,
		Sha256: k.sha, ModifiedAt: k.modified}); err != nil {
		return err
	}
	if err := q.ForgetProjectMemorySeenElsewhere(ctx, store.ForgetProjectMemorySeenElsewhereParams{ProjectID: r.project, Path: path,
		Sha256: k.sha, VolumeID: r.volumeID}); err != nil {
		return err
	}
	return r.trim(ctx, q, path)
}

func (r *run) trim(ctx context.Context, q *store.Queries, path string) error {
	return q.TrimProjectMemoryVersions(ctx, store.TrimProjectMemoryVersionsParams{ProjectID: r.project, Path: path, Keep: keepVersions})
}

func (r *run) version(path string, content []byte, h here, now time.Time) store.KeepProjectMemoryVersionParams {
	return store.KeepProjectMemoryVersionParams{ProjectID: r.project, Path: path, Sha256: h.sha, Content: content,
		ModifiedAt: instant(h.modified, now), KeptAt: now}
}

// keep stores the volume's content, which lost a conflict, before the volume loses it.
func (r *run) keep(ctx context.Context, path string, content []byte, h here, now time.Time) error {
	return r.tx(ctx, func(q *store.Queries) error {
		if err := q.KeepProjectMemoryVersion(ctx, r.version(path, content, h, now)); err != nil {
			return err
		}
		return r.trim(ctx, q, path)
	})
}

func (r *run) markDeleted(ctx context.Context, path string, now time.Time) error {
	err := r.tx(ctx, func(q *store.Queries) error {
		if err := q.KeepHeldProjectMemoryVersion(ctx, store.KeepHeldProjectMemoryVersionParams{ProjectID: r.project, Path: path, KeptAt: now}); err != nil {
			return err
		}
		if err := r.trim(ctx, q, path); err != nil {
			return err
		}
		if err := q.DeleteProjectMemoryFile(ctx, store.DeleteProjectMemoryFileParams{ProjectID: r.project, Path: path, DeletedAt: now}); err != nil {
			return err
		}
		return q.ForgetProjectMemorySeen(ctx, store.ForgetProjectMemorySeenParams{ProjectID: r.project, VolumeID: r.volumeID, Path: path})
	})
	if err != nil {
		return err
	}
	k := r.held[path]
	k.deleted = &now
	r.held[path] = k
	delete(r.seen, path)
	r.deleted++
	return nil
}

func (r *run) sawHere(ctx context.Context, path, sha string) error {
	if err := r.q.SeeProjectMemory(ctx, store.SeeProjectMemoryParams{ProjectID: r.project, VolumeID: r.volumeID, Path: path, Sha256: sha}); err != nil {
		return fatal{fmt.Errorf("the database: %w", err)}
	}
	r.seen[path] = sha
	return nil
}

func (r *run) forget(ctx context.Context, path string) error {
	if err := r.q.ForgetProjectMemorySeen(ctx, store.ForgetProjectMemorySeenParams{ProjectID: r.project, VolumeID: r.volumeID, Path: path}); err != nil {
		return fatal{fmt.Errorf("the database: %w", err)}
	}
	delete(r.seen, path)
	return nil
}

func (r *run) row(ctx context.Context, path string) (store.ProjectMemoryFile, error) {
	row, err := r.q.GetProjectMemoryFile(ctx, store.GetProjectMemoryFileParams{ProjectID: r.project, Path: path})
	if err != nil {
		return row, fatal{fmt.Errorf("the database: %w", err)}
	}
	return row, nil
}

// tx runs fn in one short transaction on the lock's connection. No daemon is called in it.
func (r *run) tx(ctx context.Context, fn func(q *store.Queries) error) error {
	err := pgx.BeginFunc(ctx, r.conn, func(tx pgx.Tx) error { return fn(r.q.WithTx(tx)) })
	if err != nil {
		return fatal{fmt.Errorf("the database: %w", err)}
	}
	return nil
}
