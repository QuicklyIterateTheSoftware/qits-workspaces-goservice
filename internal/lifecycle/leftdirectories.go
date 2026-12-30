package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// When a desk leaves a node in maintenance for another one (deskElsewhere), its old directory on the
// maintenance node is ended without checking for unpushed work (qits-6005). Any previously used directory
// ended that way has tell_before_delete = true: an issue is filed in the desk's project naming the current
// node and directory, and SweepDirectories keeps the directory until 7 days after told_at is recorded.
// If filing cannot complete, told_at stays null (fail closed) and the next pass retries.

func (s *Service) tellOfLeftDirectories(ctx context.Context) error {
	if s.Issues == nil {
		return nil
	}
	rows, err := s.q.ListWorkspaceDirectoriesToTell(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	if _, err := s.followNodes(ctx); err != nil {
		s.log().Debug("the names of the nodes could not be compared; left desk directories are told of by the names of before", "error", err)
	} else if rows, err = s.q.ListWorkspaceDirectoriesToTell(ctx); err != nil {
		return err
	}
	now := s.now().UTC()
	for _, d := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.tellOfLeftDirectory(ctx, d, now); err != nil {
			s.log().Warn("no issue could be filed for a desk directory left on a node in maintenance; it is kept until somebody is told",
				"workspace", d.WorkspaceID, "node", d.Node, "directory", d.Directory, "endedDirectory", deref(d.EndedDirectory), "error", err)
		}
	}
	return nil
}

func (s *Service) tellOfLeftDirectory(ctx context.Context, d store.WorkspaceDirectory, now time.Time) error {
	row, err := s.q.GetWorkspace(ctx, d.WorkspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("workspace %d not found", d.WorkspaceID)
	}
	if err != nil {
		return err
	}
	project := deref(row.RepositoryProject)
	if project == "" {
		return fmt.Errorf("workspace %d has no project slug", d.WorkspaceID)
	}
	n, err := s.q.ClaimWorkspaceDirectoryFiling(ctx, store.ClaimWorkspaceDirectoryFilingParams{
		ID:       d.ID,
		FilingAt: now,
		Before:   now.Add(-deskIssueRetry),
	})
	if err != nil || n == 0 {
		return err
	}
	title := LeftDirectoryIssueTitle(row, d)
	issue, err := s.Issues.FindOpenIssue(ctx, title)
	if err != nil {
		return err
	}
	if issue == "" {
		if issue, err = s.Issues.OpenIssue(ctx, project, title, LeftDirectoryIssueText(d)); err != nil {
			return err
		}
	}
	if err := s.q.MarkWorkspaceDirectoryTold(ctx, store.MarkWorkspaceDirectoryToldParams{
		ID:     d.ID,
		ToldAt: now,
		Issue:  issue,
	}); err != nil {
		return err
	}
	s.log().Warn("a desk left a directory behind on a node in maintenance; it is kept for 7 days after this notice",
		"workspace", d.WorkspaceID, "project", project, "node", d.Node,
		"directory", d.Directory, "endedDirectory", deref(d.EndedDirectory), "issue", issue)
	return nil
}

// LeftDirectoryIssueTitle is the deterministic, node-rename-stable title of the issue for a desk directory left on a maintenance node.
func LeftDirectoryIssueTitle(row store.Workspace, d store.WorkspaceDirectory) string {
	at := ""
	if d.EndedAt != nil {
		at = " at " + d.EndedAt.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return "The desk of " + deref(row.RepositoryProject) + " left its directory behind" + at
}

// LeftDirectoryIssueText is the description of the issue, within issueLimit (280 chars), naming workspace ID, node, and ended directory.
func LeftDirectoryIssueText(d store.WorkspaceDirectory) string {
	node := shortened(d.Node, issueNodeLimit)
	ended := deref(d.EndedDirectory)
	where := ended
	if d.MovedAt == nil && d.Directory != "" {
		if strings.HasPrefix(ended, d.Directory+".") {
			where = ended + " (not yet renamed)"
		} else {
			where = d.Directory + " (then " + ended + ")"
		}
	}
	text := fmt.Sprintf("Workspace %d left node %s in maintenance. Old /workspace: %s. May hold unpushed work; kept 7 days after this notice.",
		d.WorkspaceID, node, where)
	return shortened(text, issueLimit)
}
