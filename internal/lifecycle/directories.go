package lifecycle

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The directories of the workspaces (qits-5400). With the toggle FillToggle a new placement
// gets no volume at /workspace, but a directory of its node that a filling container linked from the
// node's git mirror before: every project's wrapper with its submodules. nodes-control never deletes a
// directory, so the table workspace_directory says which there are:
//
//	filled    its row is written first; a container has it once used_at is set
//	stop      keeps it, and the next start needs neither the mirror nor the toggle
//	ended     by recreate, delete-container and the end of the workspace: renamed, deleted after a week
//
// A row placed with a volume before keeps that until it ends.

const (
	// endedDirectoriesFor is how long an ended directory stays, so that somebody can save work from it.
	endedDirectoriesFor = 7 * 24 * time.Hour
	// cleanMemoryMb is what the container that renames and deletes directories may use.
	cleanMemoryMb = 256
	// cleanAtOnce is the most directories one container is told of.
	cleanAtOnce = 100
	// codeCannotFill marks the refusal of a node that has nothing to fill a workspace from. It is this
	// service's own beside those of nodes-control.
	codeCannotFill = "cannot-fill"
	// cannotFillPause is how long a node that could not fill a workspace is not asked again: a filling
	// container for each try would be one a minute for every start that waits.
	cannotFillPause = 5 * time.Minute
	// codeFillFailed starts a runtime error: the filling container failed.
	codeFillFailed = "WORKSPACE_FILLING_FAILED"

	fillingSuffix = " filling"
	// cleaningReference names a container that is no workspace's.
	cleaningReference = "ended directories"
	// legacyWorkspaces is the pre-qits-5999 workspace directory root, still read and cleaned during drain.
	legacyWorkspaces = "/srv/qits/workspaces"
)

// workspaceDirectory is what a start mounts at /workspace instead of the row's volume.
type workspaceDirectory struct {
	path string
	// fill are the projects to fill it with first; nil when it has been used and is only mounted again.
	fill []workspacefill.Project
}

// directoryFor is the row's directory, nil when it has a volume: it was placed with one before, the
// toggle is off, or its repository is no project's wrapper, and those are all that is linked. A
// directory that was in use pins the row to its node, whatever the row says: without it the workspace would be empty.
func (s *Service) directoryFor(ctx context.Context, row *store.Workspace, repo RepositoryWithProject) (*workspaceDirectory, error) {
	used, err := s.q.FindUsedWorkspaceDirectory(ctx, row.ID)
	switch {
	case err == nil:
		row.Node = &used.Node
		return &workspaceDirectory{path: used.Directory}, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, err
	}
	// The toggle comes before the projects: with it off, a start does not depend on them.
	if row.Node != nil || s.FillProjects == nil {
		return nil, nil
	}
	if fills, err := s.fills(ctx, row.ID); err != nil || !fills {
		return nil, err
	}
	projects, err := s.FillProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("the projects to fill the workspace with could not be read: %w", err)
	}
	if !hasWrapper(projects, repo) {
		return nil, nil
	}
	return &workspaceDirectory{path: workspacefill.Directory(workKey(row.ID)), fill: projects}, nil
}

// hasWrapper tells whether repo is the wrapper of one of the projects.
func hasWrapper(projects []workspacefill.Project, repo RepositoryWithProject) bool {
	return slices.ContainsFunc(projects, func(p workspacefill.Project) bool {
		return strings.EqualFold(p.ID, repo.ProjectID) && strings.EqualFold(p.Wrapper, repo.Name)
	})
}

// mountDirectory replaces the request's /workspace mount by the filled directory.
func mountDirectory(req *nodescontrol.Request, path string) {
	req.Volumes = nil
	dirs := slices.DeleteFunc(slices.Clone(req.Directories), func(d nodescontrol.Directory) bool { return d.Path == "/workspace" })
	req.Directories = append([]nodescontrol.Directory{{Source: path, Path: "/workspace"}}, dirs...)
}

// cannotFill is the refusal of a node that a workspace cannot be filled on.
func cannotFill(node, why string) *nodescontrol.Problem {
	return &nodescontrol.Problem{Status: http.StatusConflict, Code: codeCannotFill, Message: "node " + node + " " + why}
}

// unfilledNode is a node that could not fill a workspace, and until when no start asks it again.
type unfilledNode struct {
	problem *nodescontrol.Problem
	until   time.Time
}

// couldNotFill is cannotFill of a node that was asked, which no start asks again for the pause.
func (s *Service) couldNotFill(node, why string, pause time.Duration) *nodescontrol.Problem {
	until := s.now().Add(pause)
	p := cannotFill(node, why+", asked again after "+until.UTC().Format("15:04")+" UTC")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unfilled[node] = unfilledNode{p, until}
	return p
}

// whyNotFilled is why no workspace can be filled on node now, as far as that is known without asking it.
func (s *Service) whyNotFilled(room measured, node nodescontrol.Node) *nodescontrol.Problem {
	if !room.mirrored(node) && room.targetsErr != nil && room.applies(node.Target) {
		return cannotFill(node.Target, "may have a git mirror, but qits-system could not be asked ("+room.targetsErr.Error()+")")
	}
	if !room.mirrored(node) {
		return cannotFill(node.Target, "has no git mirror")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if u, ok := s.unfilled[node.Target]; ok && s.now().Before(u.until) {
		return u.problem
	}
	delete(s.unfilled, node.Target)
	return nil
}

// isFilled tells whether the row's next start fills a directory. What cannot be read counts as no: the
// start finds out itself, and says so.
func (s *Service) isFilled(ctx context.Context, row store.Workspace) bool {
	repo, err := s.requireRepositoryWithProject(ctx, row.Repository().Key())
	if err != nil {
		return false
	}
	dir, err := s.directoryFor(ctx, &row, repo)
	return err == nil && dir != nil && dir.fill != nil
}

// waitsOn ends the reason of a waiting start that was refused.
func waitsOn(refusals []*nodescontrol.Problem) string {
	if slices.ContainsFunc(refusals, func(p *nodescontrol.Problem) bool { return p.Code == codeCannotFill }) {
		return triedByItself
	}
	if len(refusals) > 0 && !slices.ContainsFunc(refusals, func(p *nodescontrol.Problem) bool { return !p.ByAllotment }) {
		return startsByShare
	}
	return startsByItself
}

// whyNoNode is noSpaceText with the nodes that could not fill the workspace beside it.
func whyNoNode(refusals []*nodescontrol.Problem, unknown []string) string {
	var filling []string
	var others []*nodescontrol.Problem
	for _, p := range refusals {
		if p.Code == codeCannotFill {
			filling = append(filling, p.Message)
		} else {
			others = append(others, p)
		}
	}
	if len(filling) == 0 {
		return noSpaceText(others, unknown)
	}
	why := "a new workspace is filled from its node's git mirror: " + strings.Join(filling, "; ")
	if len(others) == 0 {
		return "no node can fill the workspace: " + why
	}
	return noSpaceText(others, unknown) + "; " + why
}

// fill fills the row's directory on node, and first renames what ended there under the same name. lines
// are what the command said, a submodule the mirror lacks for example. A node that cannot take the
// container or has nothing to fill from comes back as a *nodescontrol.Problem.
func (s *Service) fill(ctx context.Context, rowID int64, spec leases.LeaseSpec, node string, dir workspaceDirectory, login *nodescontrol.RegistryLogin) (lines string, err error) {
	argv, err := workspacefill.Command(workKey(rowID), spec.Env["QITS_WORKSPACE_DAEMON_GIT_BASE_URL"], dir.fill)
	if err != nil {
		return "", fmt.Errorf("%s: %w", codeFillFailed, err)
	}
	now := s.now().UTC()
	if err := s.q.OpenWorkspaceDirectory(ctx, store.OpenWorkspaceDirectoryParams{ID: uuid.New(), WorkspaceID: rowID, Node: node,
		Directory: dir.path, CreatedAt: now}); err != nil {
		return "", err
	}
	unmoved, err := s.q.ListUnmovedWorkspaceDirectories(ctx, store.ListUnmovedWorkspaceDirectoriesParams{WorkspaceID: rowID, Node: node})
	if err != nil {
		return "", err
	}
	// Only rows at dir.path collide with the directory being filled; legacy rows under /srv/qits/workspaces are cleaned by SweepDirectories.
	unmoved = slices.DeleteFunc(unmoved, func(d store.WorkspaceDirectory) bool { return d.Directory != dir.path })
	args, moved, _ := cleanArguments(unmoved, time.Time{})
	req := s.directoriesRequest(workKey(rowID)+fillingSuffix, s.Settings.FillMemoryMb, spec.Image, node, append(args, argv...))
	req.RegistryLogin = login
	exit, said, err := s.runOnNode(ctx, req, s.Settings.FillTimeout)
	switch {
	case err != nil:
		if p, ok := nodescontrol.AsProblem(err); ok && (p.Code == nodescontrol.CodeNoSpace || p.Code == nodescontrol.CodeNodeUnfit) {
			return "", p
		}
		return "", fmt.Errorf("%s: the filling container on node %s could not be run: %w", codeFillFailed, node, err)
	case exit == nil:
		// It never ran: workspacefill.Root is not there yet, for example.
		return "", s.couldNotFill(node, "could not run the filling container ("+said+")", cannotFillPause)
	case *exit == workspacefill.NotInMirror:
		return "", s.couldNotFill(node, "has not every project in its mirror yet ("+said+")", cannotFillPause)
	case *exit == workspacefill.Busy:
		return "", s.couldNotFill(node, "is still filling other workspaces", waitingRetry)
	case *exit != 0:
		return "", fmt.Errorf("%s: the workspace could not be filled on node %s (exit %d): %s", codeFillFailed, node, *exit, said)
	}
	if len(moved) > 0 {
		if err := s.q.MoveWorkspaceDirectories(ctx, store.MoveWorkspaceDirectoriesParams{At: now, Ids: moved}); err != nil {
			return "", err
		}
	}
	return said, nil
}

// errNotAtDirectory: the container came to another machine than the directory it mounts, since names of nodes changed during the start.
var errNotAtDirectory = errors.New("the names of the nodes changed during the start, and the container came to another machine than the workspace's directory; start it again")

// recordContainer writes the placement on the row, and with it which directory is in use: any other
// that was filled for the row, on a node that then did not take the container, has ended. One that was in
// use never ends here: errNotAtDirectory when it is not on the container's node. dir is nil for a row with a volume.
func (s *Service) recordContainer(ctx context.Context, p store.RecordContainerParams, dir *workspaceDirectory) (n int64, err error) {
	err = s.tx(ctx, func(q *store.Queries) error {
		if n, err = q.RecordContainer(ctx, p); err != nil || n == 0 {
			return err
		}
		keep := ""
		if dir != nil {
			keep = p.Node
			hit, err := q.UseWorkspaceDirectory(ctx, store.UseWorkspaceDirectoryParams{WorkspaceID: p.ID, Node: p.Node, At: s.now().UTC(), Filled: dir.fill != nil})
			if err != nil {
				return err
			}
			if hit == 0 {
				return errNotAtDirectory
			}
		}
		at := s.now().UTC()
		return q.EndUnusedWorkspaceDirectories(ctx, store.EndUnusedWorkspaceDirectoriesParams{WorkspaceID: p.ID, KeepNode: keep, At: at, Stamp: endedStamp(at)})
	})
	return n, err
}

// endDirectories ends the row's directories: by an explicit end alone. It goes in the transaction
// that takes the node off the row: afterwards nothing else knows where they are.
func (s *Service) endDirectories(ctx context.Context, q *store.Queries, rowID int64) error {
	at := s.now().UTC()
	return q.EndWorkspaceDirectories(ctx, store.EndWorkspaceDirectoriesParams{WorkspaceID: rowID, At: at, Stamp: endedStamp(at)})
}

// endDirectoriesToTell ends the row's directories when a desk leaves a node in maintenance (qits-6005):
// a directory that was in use is marked for notice before it may be deleted.
func (s *Service) endDirectoriesToTell(ctx context.Context, q *store.Queries, rowID int64) error {
	at := s.now().UTC()
	return q.EndWorkspaceDirectoriesToTell(ctx, store.EndWorkspaceDirectoriesToTellParams{WorkspaceID: rowID, At: at, Stamp: endedStamp(at)})
}

func endedStamp(at time.Time) string { return at.Format("20060102T150405.000000Z") }

// SweepDirectories renames the directories that have ended and deletes those that ended a week ago, with
// one container per node. A node that is away is asked again on the next pass. The work volumes that were
// left behind go with them.
func (s *Service) SweepDirectories(ctx context.Context) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	s.sweepKeptVolumes(ctx)
	now := s.now().UTC()
	if err := s.q.EndAbandonedWorkspaceDirectories(ctx, store.EndAbandonedWorkspaceDirectoriesParams{At: now, Stamp: endedStamp(now)}); err != nil {
		s.log().Warn("could not end the directories of workspaces that are over", "error", err)
		return
	}
	if _, err := s.followNodes(ctx); err != nil {
		s.log().Debug("the names of the nodes could not be compared; the directories are cleaned by the names of before", "error", err)
	}
	before := now.Add(-endedDirectoriesFor)
	rows, err := s.q.ListWorkspaceDirectoriesToClean(ctx, before)
	if err != nil {
		s.log().Warn("could not read the workspace directories that ended", "error", err)
		return
	}
	for len(rows) > 0 && ctx.Err() == nil {
		node := rows[0].Node
		n := slices.IndexFunc(rows, func(d store.WorkspaceDirectory) bool { return d.Node != node })
		if n < 0 {
			n = len(rows)
		}
		s.cleanDirectories(ctx, node, rows[:min(n, cleanAtOnce)], before)
		rows = rows[n:]
	}
}

func isLegacyDirectory(d store.WorkspaceDirectory) bool {
	return strings.HasPrefix(d.Directory, legacyWorkspaces+"/") ||
		strings.HasPrefix(deref(d.EndedDirectory), legacyWorkspaces+"/")
}

func (s *Service) cleanDirectories(ctx context.Context, node string, rows []store.WorkspaceDirectory, before time.Time) {
	var current, legacy []store.WorkspaceDirectory
	for _, d := range rows {
		if isLegacyDirectory(d) {
			legacy = append(legacy, d)
		} else {
			current = append(current, d)
		}
	}
	if len(current) > 0 {
		s.cleanDirectoryBatch(ctx, node, current, before, false)
	}
	if len(legacy) > 0 && ctx.Err() == nil {
		s.cleanDirectoryBatch(ctx, node, legacy, before, true)
	}
}

func (s *Service) cleanDirectoryBatch(ctx context.Context, node string, rows []store.WorkspaceDirectory, before time.Time, legacy bool) {
	args, moved, deleted := cleanArguments(rows, before)
	req := s.directoriesRequest(cleaningReference, cleanMemoryMb, workspaceImage(s.Settings.Domain, s.Settings.ImageVersion), node, args)
	if legacy {
		req.User = "0"
		req.Environment = map[string]string{"HOME": "/root"}
		req.Directories = []nodescontrol.Directory{{Source: legacyWorkspaces, Path: legacyWorkspaces}}
	}
	login, forgetLogin := s.imageLogin(ctx, cleaningReference, node, req.Image)
	defer forgetLogin()
	req.RegistryLogin = login
	exit, said, err := s.runOnNode(ctx, req, s.Settings.FillTimeout)
	if err == nil && (exit == nil || *exit != 0) {
		err = errors.New(said)
	}
	if err != nil {
		s.log().Warn("the ended workspace directories of a node could not be cleaned up; the next pass tries again", "node", node, "error", err)
		return
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		if err := q.MoveWorkspaceDirectories(ctx, store.MoveWorkspaceDirectoriesParams{At: s.now().UTC(), Ids: moved}); err != nil {
			return err
		}
		return q.DeleteWorkspaceDirectories(ctx, deleted)
	})
	if err != nil {
		s.log().Warn("could not write which workspace directories were cleaned up", "node", node, "error", err)
		return
	}
	s.log().Info("cleaned up the ended workspace directories of a node", "node", node, "renamed", len(moved), "deleted", len(deleted))
}

// --- the container that works on the directories ---------------------------------------------------

// cleanScript renames and deletes ended directories, and then becomes the command that follows, if any.
// Each argument group is "move <from> <to>" or "delete <directory>".
//
// It may run twice, and late: a directory that is there under its ended name was renamed already, and
// what is at the old name now is a newer one. So where there was nothing to rename, an empty directory
// takes the ended name. The lock is that of the filling, and so is the exit code when it was not free;
// without a directory to rename it is left to the filling, which waits longer.
const cleanScript = `set -u
root=` + workspacefill.Workspaces + `
legacy=` + legacyWorkspaces + `
failed=0
if [ "${1-}" = move ]; then
  lockroot=$root
  case "${2-}" in "$legacy"/*) lockroot=$legacy ;; esac
  mkdir -p "$lockroot" && exec 9>"$lockroot/.lock" && flock -w 60 9 || { echo "$lockroot could not be locked" >&2; exit 4; }
fi
while [ "${1-}" = move ]; do
  if [ ! -e "$3" ]; then
    if [ -e "$2" ]; then mv -T -- "$2" "$3"; else mkdir -- "$3"; fi || { echo "$2 could not be renamed" >&2; failed=1; }
  fi
  shift 3
done
exec 9>&-
while [ "${1-}" = delete ]; do
  rel=
  case "$2" in
    "$root"/*) rel=${2#"$root"/} ;;
    "$legacy"/*) rel=${2#"$legacy"/} ;;
  esac
  case "$rel" in
    ""|*/*) echo "$2 is no ended directory" >&2; failed=1 ;;
    *.ended-*) rm -rf --one-file-system -- "$2" || failed=1 ;;
    *) echo "$2 is no ended directory" >&2; failed=1 ;;
  esac
  shift 2
done
[ "$failed" = 0 ] || exit 1
[ "$#" = 0 ] || exec "$@"
`

// cleanArguments is cleanScript with a "move" for each row not renamed yet and a "delete" for each that
// ended at before or earlier, and the ids of both. Never both for one row: run twice, the second "move"
// would take the workspace's next directory, as the ended name is free again, and "delete" would delete it.
func cleanArguments(rows []store.WorkspaceDirectory, before time.Time) (argv []string, moved, deleted []uuid.UUID) {
	argv = []string{"bash", "-c", cleanScript, "qits-workspace-clean"}
	for _, d := range rows {
		if d.MovedAt == nil {
			argv, moved = append(argv, "move", d.Directory, deref(d.EndedDirectory)), append(moved, d.ID)
		}
	}
	for _, d := range rows {
		if d.MovedAt != nil && readyToDelete(d, before) {
			argv, deleted = append(argv, "delete", deref(d.EndedDirectory)), append(deleted, d.ID)
		}
	}
	return argv, moved, deleted
}

func readyToDelete(d store.WorkspaceDirectory, before time.Time) bool {
	if d.TellBeforeDelete {
		return d.ToldAt != nil && !d.ToldAt.After(before)
	}
	return d.EndedAt != nil && !d.EndedAt.After(before)
}

// directoriesRequest is a container that works on the workspaces' directories of node: as the workspace
// user (non-root, 1000:1000), with workspacefill.Root alone. One mount, because no hard link leads from
// one mount to another.
func (s *Service) directoriesRequest(reference string, memoryMb int, image, node string, argv []string) nodescontrol.Request {
	return nodescontrol.Request{
		Consumer: Consumer, Reference: reference, MemoryMb: memoryMb, Node: node,
		Image: image, Entrypoint: argv[:1], Command: argv[1:], User: "1000:1000",
		Restart:     &nodescontrol.Restart{Policy: "no"},
		Directories: []nodescontrol.Directory{{Source: workspacefill.Root, Path: workspacefill.Root}},
		Job:         true,
	}
}

// runOnNode runs a container once and gives it up. exit is nil when it never ran, and said says why;
// else said are its last lines. err is nodes-control's refusal of the request, or that the container
// did not end in time, which begins once the node has the image.
func (s *Service) runOnNode(ctx context.Context, req nodescontrol.Request, timeout time.Duration) (exit *int, said string, err error) {
	id := s.jobID(req)
	ctx, cancel := context.WithTimeout(ctx, pullLimit+timeout)
	defer cancel()
	defer func() {
		bg, done := context.WithTimeout(context.WithoutCancel(ctx), endStartTimeout)
		defer done()
		if _, err := s.Containers.GiveUpContainer(bg, id); err != nil {
			s.log().Warn("could not give a container up; the container watch will", "container", id, "reference", req.Reference, "error", err)
		}
	}()
	if _, _, err := s.Containers.PutContainer(ctx, id, req); err != nil {
		s.jobRefused(req, id, err)
		return nil, "", err
	}
	asked := time.Now()
	until := asked.Add(timeout)
	for {
		select {
		case <-ctx.Done():
			return nil, "", fmt.Errorf("%s: %s", s.notEnded(timeout), s.lastLines(ctx, id))
		case <-time.After(s.pause):
		}
		if time.Now().After(until) {
			return nil, "", fmt.Errorf("%s: %s", s.notEnded(timeout), s.lastLines(ctx, id))
		}
		c, found, err := s.Containers.GetContainer(ctx, id)
		switch {
		case err != nil:
			continue
		case !found:
			return nil, "", errors.New("nodes-control does not know it any more")
		}
		if p := s.stoppedMeanwhile(ctx, c); p != nil {
			return nil, "", p
		}
		switch c.State {
		case nodescontrol.StatePulling:
			if time.Since(asked) >= pullLimit {
				return nil, "", errors.New("its image was not pulled within " + javaDuration(pullLimit))
			}
			until = time.Now().Add(timeout)
		case nodescontrol.StateExited:
			if c.ExitCode == nil {
				return nil, "", errors.New("it ended without an exit code")
			}
			said = s.lastLines(ctx, id)
			if said == "" && *c.ExitCode != 0 {
				said = "exit " + strconv.Itoa(*c.ExitCode)
			}
			return c.ExitCode, said, nil
		case nodescontrol.StateFailed:
			return nil, cmp.Or(deref(c.Problem), "it failed"), nil
		case nodescontrol.StateGone, nodescontrol.StateStopped:
			return nil, "", errors.New("it is " + c.State)
		}
	}
}
