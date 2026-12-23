// Package branches is branch merge, cleanup, the release's resolution of a
// branch and the branch sweep (qits-3347): the Java WorkspaceService's
// mergeBranch, cleanupBranch and sweepMergedBranches, and AgentService.
// resolveReleasedBranch, through the git mirror (internal/gitmirror).
//
// A workspace has no branch of its own since qits-1152 (see the header of
// migrations/V0002__workspaces.sql), so every branch here is a plain branch:
// what Java reads off a workspace standing on a branch (its parent, its
// children, its container) is always absent. The agents' wrapper branches
// are the one thing that protects a branch.
package branches

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// DB is the database. *db.Pool is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Repositories looks repositories up at qits-projects.
// *lifecycle.RepositoryClient is one.
type Repositories = lifecycle.Repositories

// Publisher publishes events. *eventstream.Bus is one.
type Publisher interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Mirrors gives a repository's mirror. *gitmirror.Mirrors is one.
type Mirrors interface {
	Of(repoID string) (*gitmirror.Mirror, error)
}

// Service runs the branch operations.
type Service struct {
	DB           DB
	Mirrors      Mirrors
	Repositories Repositories
	Bus          Publisher
	// Identity is who the merge commits are by (qits.git.author-name and
	// -email in Java, default qits <qits@local>).
	Identity gitmirror.Identity
	// Kick, when set, runs the agent scheduler's pass: what Java's
	// AgentService.kick does after a release resolved agents. The agent
	// machinery (qits-3344) sets it.
	Kick func()
	// StillWorks, when set, tells whether the agent is in a turn or has a
	// message to hear, so that it is not OBSOLETE yet (qits-4820). The agent
	// machinery sets it, and its pass marks the agent later.
	StillWorks func(ctx context.Context, a store.AgentWorktree) bool
	Log        *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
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

func (s *Service) q() *store.Queries { return store.New(s.DB) }

// --- refusals ---

// Reason is the reason of an integrate refusal (Java
// IntegrateConflictException.Reason).
const ReasonReleaseRequired = "RELEASE_REQUIRED"

// Refusal is an answer other than 200: its status and the body
// {message, code, reason}.
type Refusal struct {
	Status  int
	Message string
	Code    string
	Reason  string
	// cause is what a serverError wraps, so that the log can tell a caller
	// who left from a failure (qits-4800).
	cause error
}

func (r *Refusal) Error() string { return r.Message }
func (r *Refusal) Unwrap() error { return r.cause }

// AsRefusal finds a Refusal in err.
func AsRefusal(err error) (*Refusal, bool) {
	var r *Refusal
	ok := errors.As(err, &r)
	return r, ok
}

func badRequest(format string, args ...any) *Refusal {
	return &Refusal{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

// serverError is Java's InternalServerErrorException: a 500 that says what
// failed. Its message never holds a bearer: gitmirror keeps those out of git's
// output.
func serverError(format string, args ...any) *Refusal {
	err := fmt.Errorf(format, args...)
	return &Refusal{Status: http.StatusInternalServerError, Message: err.Error(), cause: err}
}

// --- names ---

// MaxName bounds a branch name and a repository id from a request.
const MaxName = 255

// echo is a caller's value as an error message may quote it: cut, and with
// control characters replaced.
func echo(s string) string {
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

// validBranch is the shape of a branch name git accepts (git
// check-ref-format), checked before any git runs. gitmirror checks again.
func validBranch(name string) bool {
	if name == "" || len(name) > MaxName || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
		strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, ".lock") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || name == "@" {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// ValidRepositoryID is the shape of a repository id this service will look
// up and keep a mirror for.
func ValidRepositoryID(id string) bool {
	if strings.TrimSpace(id) == "" || len(id) > MaxName || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if r < 0x21 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// defaultMain is Java's defaultMainBranch: the repository's main branch, or
// master when it names none.
func defaultMain(repo lifecycle.Repository) string {
	if strings.TrimSpace(repo.MainBranch) == "" {
		return "master"
	}
	return repo.MainBranch
}

func (s *Service) requireRepository(ctx context.Context, id string) (lifecycle.Repository, error) {
	if !ValidRepositoryID(id) {
		return lifecycle.Repository{}, &Refusal{Status: http.StatusNotFound, Message: "Repository not found: " + echo(id)}
	}
	repo, found, err := s.Repositories.Find(ctx, id)
	if err != nil {
		return lifecycle.Repository{}, err
	}
	if !found {
		return lifecycle.Repository{}, &Refusal{Status: http.StatusNotFound, Message: "Repository not found: " + echo(id)}
	}
	return repo, nil
}

// --- the judgement ---

// hasActiveAgent tells whether an ACTIVE agent's wrapper branch is branch
// (qits-1232): pushed at main's head, it reads as merged before the agent
// did anything.
func (s *Service) hasActiveAgent(ctx context.Context, repoID, branch string) (bool, error) {
	agents, err := s.q().ListActiveAgentsByWrapperBranch(ctx, store.ListActiveAgentsByWrapperBranchParams{
		RepositoryID: repoID, WrapperBranch: &branch})
	return len(agents) > 0, err
}

// ownedElsewhere are the branch prefixes this service never deletes, whatever
// a caller's keepPrefixes say. rel/ holds the release fold branches
// (rel/<request>/fold, rel/<request>/auto/<kind>): qits-release-service owns
// them and deletes them itself when a request ends. A maintenance bump's first
// fold sits exactly at main's head, so the sweep would read it as merged and
// delete it seconds after creation (qits-4245).
var ownedElsewhere = []string{"rel/"}

// CanCleanup is Java's canCleanupBranch for a plain branch: a valid name,
// not a branch owned elsewhere (rel/), no ACTIVE agent's wrapper branch, not the main branch, and nothing ahead
// of the main branch after a forced refresh. A refresh that fails leaves the
// count unknown, and unknown refuses. The answer is the commit that was
// judged, the only one the branch may be deleted at (qits-4381), or "" when
// the branch stays.
func (s *Service) CanCleanup(ctx context.Context, repoID, branch, mainBranch string) (string, error) {
	if !validBranch(branch) || hasPrefix(branch, ownedElsewhere) {
		return "", nil
	}
	active, err := s.hasActiveAgent(ctx, repoID, branch)
	if err != nil || active {
		return "", err
	}
	if strings.TrimSpace(mainBranch) == "" || mainBranch == branch || !validBranch(mainBranch) {
		return "", nil
	}
	mirror, err := s.Mirrors.Of(repoID)
	if err != nil {
		return "", err
	}
	if err := mirror.RefreshNow(ctx); err != nil {
		// The mirror may lack what was pushed since, which a deletion would lose.
		s.log().Warn("could not refresh a mirror; the branch stays", "repository", repoID, "branch", branch, "error", err)
		return "", nil
	}
	commit, err := mirror.Resolve(ctx, "refs/heads/"+branch)
	if err != nil || commit == "" {
		return "", nil
	}
	ab, err := mirror.AheadBehind(ctx, "refs/heads/"+mainBranch, commit)
	if err != nil || !ab.Known() || *ab.Ahead != 0 {
		return "", nil
	}
	return commit, nil
}

// --- merge ---

// MergeResult is the merge's answer (Java MergeResult).
type MergeResult struct {
	CommitHash   *string `json:"commitHash"`
	HasConflicts bool    `json:"hasConflicts"`
	Output       *string `json:"output"`
	CleanedUp    bool    `json:"cleanedUp"`
}

// Merge merges source into target (the repository's main branch when
// blank) in a worktree of the mirror and pushes the result. The default
// branch is refused: a release writes it. After a clean merge the source is
// deleted when that loses nothing.
func (s *Service) Merge(ctx context.Context, repoID, source, target, result string) (MergeResult, error) {
	if strings.TrimSpace(source) == "" || !validBranch(source) {
		return MergeResult{}, badRequest("Invalid source branch: %s", echo(source))
	}
	repo, err := s.requireRepository(ctx, repoID)
	if err != nil {
		return MergeResult{}, err
	}
	resolved := target
	if strings.TrimSpace(target) == "" {
		resolved = repo.MainBranch
	}
	if strings.TrimSpace(resolved) == "" || !validBranch(resolved) {
		return MergeResult{}, badRequest("Invalid target branch: %s", echo(target))
	}
	if source == resolved {
		return MergeResult{}, badRequest("Cannot integrate '%s' into itself", source)
	}
	if defaultMain(repo) == resolved {
		return MergeResult{}, &Refusal{Status: http.StatusConflict, Reason: ReasonReleaseRequired,
			Message: "'" + resolved + "' is the repository's default branch and is written by the release flow alone. Ask" +
				" qits-projects for a release request naming this branch; it lands the release as a tag and merges the" +
				" default branch once the deployment is live."}
	}
	merged, err := s.mergeIntoTarget(ctx, repoID, source, resolved)
	if err != nil {
		return MergeResult{}, err
	}
	if !merged.HasConflicts {
		commit, err := s.CanCleanup(ctx, repoID, source, repo.MainBranch)
		if err != nil {
			return MergeResult{}, err
		}
		if commit != "" {
			err := s.deleteBranch(ctx, repoID, source, commit)
			if err != nil && !errors.Is(err, errMoved) {
				return MergeResult{}, err
			}
			merged.CleanedUp = err == nil
		}
	}
	return merged, nil
}

func (s *Service) mergeIntoTarget(ctx context.Context, repoID, source, target string) (MergeResult, error) {
	mirror, err := s.Mirrors.Of(repoID)
	if err != nil {
		return MergeResult{}, serverError("Could not read the repository from the git host: %w", err)
	}
	if err := mirror.RefreshNow(ctx); err != nil {
		return MergeResult{}, serverError("Could not read the repository from the git host: %w", err)
	}
	wt, err := mirror.Worktree(ctx, source, "refs/heads/"+target)
	if err != nil {
		return MergeResult{}, serverError("Git merge failed: %w", err)
	}
	defer func() { _ = wt.Close() }()
	out, err := wt.MergeAndCommit(ctx, "refs/heads/"+source, "Merge "+source+" into "+target, s.Identity)
	if err != nil {
		return MergeResult{}, serverError("Git merge failed: %w", err)
	}
	output := out.Output
	if !out.Clean {
		return MergeResult{HasConflicts: true, Output: &output}, nil
	}
	sha, err := wt.HeadSha(ctx)
	if err != nil {
		return MergeResult{}, serverError("Git merge failed: %w", err)
	}
	pushed, err := wt.Push(ctx, gitmirror.Push(gitmirror.Branch("HEAD", target)))
	if err != nil {
		return MergeResult{}, serverError("Git merge failed: %w", err)
	}
	if !pushed.Accepted {
		return MergeResult{}, serverError("The merge was built but the push was refused: %s", pushed.Output)
	}
	return MergeResult{CommitHash: &sha, Output: &output}, nil
}

// --- cleanup ---

// Cleanup deletes a branch on the git host when that loses nothing
// (CanCleanup), else 400. A release branch (rel/) is refused outright: it
// belongs to qits-release (qits-4245).
func (s *Service) Cleanup(ctx context.Context, repoID, branch string) error {
	if hasPrefix(branch, ownedElsewhere) {
		return badRequest("Branch '%s' cannot be cleaned up: release branches belong to qits-release, which deletes"+
			" them when their request ends.", echo(branch))
	}
	repo, err := s.requireRepository(ctx, repoID)
	if err != nil {
		return err
	}
	commit, err := s.CanCleanup(ctx, repoID, branch, repo.MainBranch)
	if err != nil {
		return err
	}
	if commit == "" {
		return badRequest("Branch '%s' cannot be cleaned up: it has uncommitted changes, unmerged commits, or dependent"+
			" workspaces", echo(branch))
	}
	err = s.deleteBranch(ctx, repoID, branch, commit)
	if errors.Is(err, errMoved) {
		return badRequest("Branch '%s' cannot be cleaned up: it moved after it was checked", echo(branch))
	}
	return err
}

// errMoved is a delete the git host refused because the branch is no longer at
// the commit that was checked.
var errMoved = errors.New("the branch moved after it was checked")

// deleteBranch deletes the branch while it is at commit, else errMoved.
func (s *Service) deleteBranch(ctx context.Context, repoID, branch, commit string) error {
	mirror, err := s.Mirrors.Of(repoID)
	if err != nil {
		return serverError("Failed to delete branch '%s': %w", branch, err)
	}
	out, err := mirror.DeleteBranch(ctx, branch, commit)
	if err != nil {
		return serverError("Failed to delete branch '%s': %w", branch, err)
	}
	if out.SaysMoved() {
		s.log().Info("a branch moved after it was checked; it stays", "repository", repoID, "branch", branch, "checked", commit)
		return errMoved
	}
	if !out.Accepted {
		return serverError("Failed to delete branch '%s': %s", branch, out.Output)
	}
	return nil
}

// --- the sweep ---

// SweepRepository is one repository the sweep examines: the caller's row.
type SweepRepository struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	MainBranch string `json:"mainBranch"`
}

// SweptBranch is a branch the sweep removed, or would remove.
type SweptBranch struct {
	RepositoryID   string  `json:"repositoryId"`
	RepositoryName *string `json:"repositoryName"`
	Branch         string  `json:"branch"`
}

// SweepError is a branch or a repository the sweep could not judge.
type SweepError struct {
	RepositoryID string  `json:"repositoryId"`
	Branch       *string `json:"branch"`
	Error        string  `json:"error"`
}

// SweepReport is the sweep's answer.
type SweepReport struct {
	DryRun               bool          `json:"dryRun"`
	RepositoriesExamined int           `json:"repositoriesExamined"`
	BranchesExamined     int           `json:"branchesExamined"`
	Removed              []SweptBranch `json:"removed"`
	Errors               []SweepError  `json:"errors"`
}

// Sweep removes every plain branch that is fully merged into its
// repository's main branch, across the repositories the caller names. It
// never touches the main branch, a branch under a kept prefix, a branch under
// rel/ (release fold branches, owned by qits-release whatever the caller keeps;
// qits-4245), or an ACTIVE agent's wrapper branch. What it cannot judge is reported, and the sweep
// goes on.
func (s *Service) Sweep(ctx context.Context, repositories []SweepRepository, keep []string, dryRun bool) SweepReport {
	report := SweepReport{DryRun: dryRun, Removed: []SweptBranch{}, Errors: []SweepError{}}
	for _, repo := range repositories {
		if strings.TrimSpace(repo.ID) == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		var branches []string
		mirror, err := s.Mirrors.Of(repo.ID)
		if err == nil {
			branches, err = mirror.RemoteBranches(ctx)
		}
		if err != nil {
			report.Errors = append(report.Errors, SweepError{RepositoryID: repo.ID, Error: err.Error()})
			continue
		}
		report.RepositoriesExamined++
		for _, branch := range branches {
			report.BranchesExamined++
			if strings.TrimSpace(branch) == "" || branch == repo.MainBranch || hasPrefix(branch, keep) ||
				hasPrefix(branch, ownedElsewhere) {
				continue
			}
			active, err := s.hasActiveAgent(ctx, repo.ID, branch)
			if err != nil {
				report.Errors = append(report.Errors, SweepError{RepositoryID: repo.ID, Branch: &branch, Error: err.Error()})
				continue
			}
			if active {
				continue
			}
			commit, err := s.CanCleanup(ctx, repo.ID, branch, repo.MainBranch)
			if err == nil && commit != "" && !dryRun {
				err = s.Cleanup(ctx, repo.ID, branch)
			}
			if err != nil {
				report.Errors = append(report.Errors, SweepError{RepositoryID: repo.ID, Branch: &branch, Error: err.Error()})
				continue
			}
			if commit != "" {
				report.Removed = append(report.Removed, SweptBranch{RepositoryID: repo.ID, RepositoryName: nullable(repo.Name), Branch: branch})
			}
		}
	}
	return report
}

func hasPrefix(branch string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(branch, p) {
			return true
		}
	}
	return false
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// --- a release consumed a branch ---

// Resolution is the release resolution's answer: whether an ACTIVE agent
// owned the branch, and the agents this call made OBSOLETE.
type Resolution struct {
	Resolved bool     `json:"resolved"`
	AgentIDs []string `json:"agentIds"`
}

// closedStatuses are the item statuses that end an agent once its branch is
// released (Java AgentService.CLOSING_STATUSES).
var closedStatuses = []string{"VERIFIED", "DONE", "DROPPED"}

func isClosed(status *string) bool {
	if status == nil {
		return false
	}
	for _, s := range closedStatuses {
		if strings.EqualFold(*status, s) {
			return true
		}
	}
	return false
}

// obsoletePayload is the AgentObsolete event, with the Java record's fields.
// A null field is left out.
type obsoletePayload struct {
	AgentID         string `json:"agentId"`
	WorkID          string `json:"workId,omitempty"`
	WorkspaceID     string `json:"workspaceId,omitempty"`
	RepositoryID    string `json:"repositoryId,omitempty"`
	Branch          string `json:"branch,omitempty"`
	Version         string `json:"version,omitempty"`
	CommitSha       string `json:"commitSha,omitempty"`
	RepoName        string `json:"repoName,omitempty"`
	WorkQualifiedID string `json:"workQualifiedId,omitempty"`
}

// Resolve records that a release consumed branch: every ACTIVE agent whose
// wrapper branch it is records the release, and one whose item is already
// closed and that no longer works becomes OBSOLETE and is announced
// (AgentObsolete). Nothing is removed and no ref is written: the release
// already deleted the branch.
// No agent on the branch answers resolved false, the ordinary case and what a
// repeated call answers.
func (s *Service) Resolve(ctx context.Context, repoID, branch, target, commit string) (Resolution, error) {
	if strings.TrimSpace(branch) == "" {
		return Resolution{}, badRequest("A branch is required to resolve a released branch.")
	}
	working := []uuid.UUID{}
	if s.StillWorks != nil {
		on, err := s.q().ListActiveAgentsByWrapperBranch(ctx, store.ListActiveAgentsByWrapperBranchParams{
			RepositoryID: repoID, WrapperBranch: &branch})
		if err != nil {
			return Resolution{}, err
		}
		for _, a := range on {
			if s.StillWorks(ctx, a) {
				working = append(working, a.ID)
			}
		}
	}
	at := s.now().UTC()
	rows, err := s.q().ConsumeWrapperBranch(ctx, store.ConsumeWrapperBranchParams{
		At: &at, Version: trimmed(target), CommitSha: trimmed(commit), RepositoryID: repoID, Branch: &branch, StillWorking: working})
	if err != nil {
		return Resolution{}, err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CreatedAt.Before(rows[j].CreatedAt) })
	marked, open := []string{}, []string{}
	var obsolete []store.AgentWorktree
	for _, a := range rows {
		if a.State == store.AgentObsolete && isClosed(a.EntityStatus) {
			marked = append(marked, a.ID.String())
			obsolete = append(obsolete, a)
		} else {
			open = append(open, a.ID.String())
		}
	}
	if len(open) > 0 {
		s.log().Info(fmt.Sprintf("Release %s consumed branch '%s' of %s: agents %v stay active, their items are open or they still work",
			target, branch, repoID, open))
	}
	if len(marked) > 0 {
		s.log().Info(fmt.Sprintf("Release %s consumed branch '%s' of %s: agents %v are obsolete", target, branch, repoID, marked))
		s.announceObsolete(ctx, obsolete, branch)
	}
	if len(rows) == 0 {
		// Java resolves a workspace of the old model standing on the branch
		// here. A slot has no branch, so there is none.
		return Resolution{Resolved: false, AgentIDs: []string{}}, nil
	}
	if s.Kick != nil {
		s.Kick()
	}
	return Resolution{Resolved: true, AgentIDs: marked}, nil
}

func (s *Service) announceObsolete(ctx context.Context, agents []store.AgentWorktree, branch string) {
	if s.Bus == nil {
		return
	}
	names := map[string]string{}
	for _, a := range agents {
		name, ok := names[a.RepositoryID]
		if !ok {
			if repo, found, err := s.Repositories.Find(ctx, a.RepositoryID); err == nil && found {
				name = repo.Name
			}
			names[a.RepositoryID] = name
		}
		p := obsoletePayload{AgentID: a.ID.String(), WorkID: deref(a.WorkID), RepositoryID: a.RepositoryID, Branch: branch,
			Version: deref(a.ConsumedVersion), CommitSha: deref(a.ConsumedCommit), RepoName: name,
			WorkQualifiedID: deref(a.EntityID)}
		if a.WorkspaceID != nil {
			p.WorkspaceID = fmt.Sprint(*a.WorkspaceID)
		}
		at := s.now()
		if a.ObsoleteAt != nil {
			at = *a.ObsoleteAt
		}
		if _, err := s.Bus.Publish(ctx, eventstream.Event{Name: "AgentObsolete", OccurredAt: at, Payload: p}); err != nil {
			s.log().Warn("an AgentObsolete event was not published", "agent", p.AgentID, "error", err)
		}
	}
}

func trimmed(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
