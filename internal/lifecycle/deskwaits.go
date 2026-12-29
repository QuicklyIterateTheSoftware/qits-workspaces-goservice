package lifecycle

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A desk that waits for memory (qits-5823) cannot tell of it, as nobody runs there. So this service does, once for each wait: a
// WARN, and an issue in the desk's project, which is resolved when the wait is over. qits-deployments does the same for a deployment
// that waits for nodes-control (qits-5343). It is in desk_memory_wait, so neither a restart nor a second process tells twice.

const (
	// deskWaitAlarm is how long a project workspace waits for memory before somebody is told.
	deskWaitAlarm = 5 * time.Minute
	// deskWaitCheck is the time between two looks.
	deskWaitCheck = 30 * time.Second
	// deskIssueRetry is the time between two requests for the issue. After it the one before has ended, with or without an answer.
	deskIssueRetry = 2 * time.Minute
	// noSpacePrefix starts the reason of a start that no node had the memory for.
	noSpacePrefix = "no space available"
)

// Issues files the issues of qits-projects. *agents.ProjectsClient is one.
type Issues interface {
	// OpenIssue files an issue in the project with the slug, and answers its qualified id.
	OpenIssue(ctx context.Context, projectSlug, title, description string) (string, error)
	// FindOpenIssue is the qualified id of the open issue with the title, "" when there is none.
	FindOpenIssue(ctx context.Context, title string) (string, error)
	// ResolveIssue resolves it; one that is closed or gone is no error.
	ResolveIssue(ctx context.Context, qualifiedID, reason string) error
}

// TellOfDeskWaits is one pass: it tells of the waits that are too long, and ends what it told of those that are over.
func (s *Service) TellOfDeskWaits(ctx context.Context) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	if err := s.tellOfDeskWaits(ctx); err != nil && ctx.Err() == nil {
		s.log().Warn("could not look for desks that wait for memory; the next pass does", "error", err)
	}
}

func (s *Service) tellOfDeskWaits(ctx context.Context) error {
	told, err := s.q.ListDeskMemoryWaits(ctx)
	if err != nil {
		return err
	}
	for _, w := range told {
		row, err := s.q.GetWorkspace(ctx, w.WorkspaceID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err != nil || !waitsToStart(row) || !row.QueuedAt.Equal(w.Since) {
			s.endDeskWait(ctx, w, row)
		}
	}
	rows, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	for _, row := range rows {
		if !row.ProjectAgents || !waitsToStart(row) || now.Before(row.QueuedAt.Add(deskWaitAlarm)) {
			continue
		}
		// While a try is under way, the row still says why the one before was refused.
		if !strings.HasPrefix(deref(row.RuntimeError), noSpacePrefix) {
			continue
		}
		title, text := deskIssue(row)
		n, err := s.q.TellDeskMemoryWait(ctx, store.TellDeskMemoryWaitParams{WorkspaceID: row.ID, Since: *row.QueuedAt, ToldAt: now})
		if err != nil {
			return err
		}
		if n == 1 {
			s.log().Warn("a desk waits for memory", "workspace", row.ID, "project", deref(row.RepositoryProject), "since", *row.QueuedAt, "why", *row.RuntimeError)
		}
		if err := s.fileDeskIssue(ctx, row, title, text); err != nil {
			s.log().Warn("no issue could be filed for a desk that waits for memory; it is tried again", "workspace", row.ID, "error", err)
		}
	}
	return nil
}

func deskIssueTitle(row store.Workspace, since time.Time) string {
	return "The desk of " + deref(row.RepositoryProject) + " waits for memory since " + since.UTC().Format("2006-01-02 15:04:05 UTC")
}

func deskIssue(row store.Workspace) (title, text string) {
	return deskIssueTitle(row, *row.QueuedAt), "The workspace " + row.WorkspaceID + " of the desk has no container, so the desk does not answer. " + upperFirst(*row.RuntimeError) + ".\n\n" +
		"It goes before every other workspace, so stopping one on that node helps (`qits workspaces list`, `qits workspaces stop`), or a larger " +
		"percentage of the workspaces there (`qits nodes memory`). This issue is resolved by itself once the desk has its memory."
}

// fileDeskIssue files the issue unless it is there, or another process is at it.
func (s *Service) fileDeskIssue(ctx context.Context, row store.Workspace, title, text string) error {
	if s.Issues == nil || deref(row.RepositoryProject) == "" {
		return nil
	}
	waits, err := s.q.ListDeskMemoryWaits(ctx)
	if err != nil {
		return err
	}
	asked := false
	for _, w := range waits {
		if w.WorkspaceID == row.ID {
			asked = w.FilingAt != nil
		}
	}
	now := s.now().UTC()
	n, err := s.q.ClaimDeskMemoryWaitFiling(ctx, store.ClaimDeskMemoryWaitFilingParams{WorkspaceID: row.ID, Since: *row.QueuedAt, FilingAt: now, Before: now.Add(-deskIssueRetry)})
	if err != nil || n == 0 {
		return err
	}
	issue := ""
	if asked { // the answer may have been lost
		if issue, err = s.Issues.FindOpenIssue(ctx, title); err != nil {
			return err
		}
	}
	if issue == "" {
		if issue, err = s.Issues.OpenIssue(ctx, *row.RepositoryProject, title, text); err != nil {
			return err
		}
	}
	return s.q.SetDeskMemoryWaitIssue(ctx, store.SetDeskMemoryWaitIssueParams{WorkspaceID: row.ID, Since: *row.QueuedAt, Issue: issue})
}

// endDeskWait resolves the issue of a wait that is over, and forgets the wait. What fails, the next pass does.
func (s *Service) endDeskWait(ctx context.Context, w store.DeskMemoryWait, row store.Workspace) {
	if s.Issues != nil && w.FilingAt != nil {
		issue, err := deref(w.Issue), error(nil)
		if issue == "" {
			if s.now().Before(w.FilingAt.Add(deskIssueRetry)) {
				return // it may be on its way
			}
			issue, err = s.Issues.FindOpenIssue(ctx, deskIssueTitle(row, w.Since))
		}
		if err == nil && issue != "" {
			why := "The start of the desk does not wait any more."
			if row.Status == apigen.WorkspaceStatusActive.String() && live(row.RuntimeStatus) {
				why = "The desk has its memory."
			}
			err = s.Issues.ResolveIssue(ctx, issue, why)
		}
		if err != nil {
			s.log().Warn("could not resolve the issue of a desk that does not wait any more; the next pass does", "workspace", w.WorkspaceID, "issue", issue, "error", err)
			return
		}
	}
	if err := s.q.EndDeskMemoryWait(ctx, store.EndDeskMemoryWaitParams{WorkspaceID: w.WorkspaceID, Since: w.Since}); err != nil {
		s.log().Warn("could not forget the wait of a desk; the next pass does", "workspace", w.WorkspaceID, "error", err)
		return
	}
	s.log().Info("a desk does not wait for memory any more", "workspace", w.WorkspaceID, "since", w.Since)
}
