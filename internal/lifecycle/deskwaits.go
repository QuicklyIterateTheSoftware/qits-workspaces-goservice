package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A desk that has no container (qits-5823) cannot tell of it, as nobody runs there. So this service does, once for each trouble: a
// WARN, and an issue in the desk's project, which is resolved when the trouble is over. qits-deployments does the same for a deployment
// that waits for nodes-control (qits-5343). The troubles are in desk_trouble, so neither a restart nor a second process tells twice.
//
//	MEMORY    no node has the memory for it, whether its start waits (queued_at) or the scheduler of the agents asks again
//	FAILED    it failed. That lasts until it runs, or is stopped, so a start in between that fails too is the same trouble. It is told
//	          of when its memory is not kept any more (failedTooLong)
//
// The start of any other workspace is told of in the same way when it waits where the percentages apply and others may pass it:
//
//	PASSED    it has waited for firstKeeps (precedence.go). That lasts until it starts, or does not wait any more

const (
	troubleMemory = "MEMORY"
	troubleFailed = "FAILED"
	troublePassed = "PASSED"
	// deskWaitAlarm is how long a project workspace waits for memory before somebody is told.
	deskWaitAlarm = 5 * time.Minute
	// deskCheck is the time between two looks.
	deskCheck = 30 * time.Second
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

// TellOfDeskWaits is one pass: it notes what keeps a desk from running, tells of what lasts too long, and resolves the issues of what is over.
func (s *Service) TellOfDeskWaits(ctx context.Context) {
	if s.Containers == nil || ctx.Err() != nil {
		return
	}
	if err := s.tellOfDeskWaits(ctx); err != nil && ctx.Err() == nil {
		s.log().Warn("could not look for desks that do not run; the next pass does", "error", err)
	}
}

func (s *Service) tellOfDeskWaits(ctx context.Context) error {
	rows, err := s.q.ListWantedProjectWorkspaces(ctx)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	desks := map[int64]store.Workspace{}
	for _, row := range rows {
		if nodes, err := s.onNodes(ctx, row); err != nil {
			return err
		} else if !nodes {
			continue
		}
		desks[row.ID] = row
		for kind, since := range map[string]*time.Time{troubleMemory: row.QueuedAt, troubleFailed: nil} {
			if !hasTrouble(row, kind) {
				continue
			}
			if since == nil {
				since = &now
			}
			if err := s.q.BeginDeskTrouble(ctx, store.BeginDeskTroubleParams{WorkspaceID: row.ID, Kind: kind, Since: *since}); err != nil {
				return err
			}
		}
	}
	waiting, unread, err := s.noteOfPassed(ctx, now)
	if err != nil {
		return err
	}
	troubles, err := s.q.ListDeskTroubles(ctx)
	if err != nil {
		return err
	}
	for _, t := range troubles {
		row, wanted := desks[t.WorkspaceID]
		goesOn := wanted && stillTrouble(row, t.Kind)
		if t.Kind == troublePassed {
			row, wanted = waiting[t.WorkspaceID]
			goesOn = wanted && row.QueuedAt.Equal(t.Since)
		}
		switch {
		case t.OverAt == nil && goesOn:
			err = s.tellOfDesk(ctx, row, t, now)
		case t.OverAt == nil:
			var n int64
			if n, err = s.q.EndDeskTrouble(ctx, store.EndDeskTroubleParams{ID: t.ID, OverAt: now}); n == 1 {
				s.settleDeskTrouble(ctx, t)
			}
		default:
			s.settleDeskTrouble(ctx, t)
		}
		if err != nil {
			return err
		}
	}
	return unread
}

// noteOfPassed notes the waiting starts that others may pass, and answers all that wait, but for those of the desks. unread is why
// it could not be told where some of them go, which keeps no desk from being told of.
func (s *Service) noteOfPassed(ctx context.Context, now time.Time) (waiting map[int64]store.Workspace, unread, err error) {
	slots, err := s.q.ListActiveSlots(ctx)
	if err != nil {
		return nil, nil, err
	}
	waiting = map[int64]store.Workspace{}
	for _, w := range slots {
		if !waitsToStart(w) || w.ProjectAgents {
			continue
		}
		waiting[w.ID] = w
		if now.Before(w.QueuedAt.Add(firstKeeps)) {
			continue
		}
		nodes, err := s.mayGoTo(ctx, w)
		if err != nil {
			unread = err
		}
		if !slices.ContainsFunc(nodes, func(n nodescontrol.Node) bool { return n.AllotmentsApply }) {
			continue
		}
		if err := s.q.BeginDeskTrouble(ctx, store.BeginDeskTroubleParams{WorkspaceID: w.ID, Kind: troublePassed, Since: *w.QueuedAt}); err != nil {
			return nil, nil, err
		}
	}
	return waiting, unread, nil
}

// hasTrouble tells whether the row says now that it has the trouble. While a try is under way, it still says why the one before was
// refused.
func hasTrouble(row store.Workspace, kind string) bool {
	switch kind {
	case troubleFailed:
		return row.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String()
	case troublePassed:
		return waitsToStart(row)
	}
	return row.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && strings.HasPrefix(deref(row.RuntimeError), noSpacePrefix)
}

// stillTrouble tells whether a trouble that began goes on. A STOPPED row whose start does not wait and that has no reason was stopped.
func stillTrouble(row store.Workspace, kind string) bool {
	switch row.RuntimeStatus {
	case apigen.WorkspaceRuntimeStatusStopped.String():
		return row.QueuedAt != nil || row.RuntimeError != nil
	case apigen.WorkspaceRuntimeStatusRunning.String():
		return false
	}
	return kind == troubleFailed
}

func (s *Service) tellOfDesk(ctx context.Context, row store.Workspace, t store.DeskTrouble, now time.Time) error {
	after := map[string]time.Duration{troubleMemory: deskWaitAlarm, troubleFailed: failedKeeps, troublePassed: firstKeeps}[t.Kind]
	if now.Before(t.Since.Add(after)) || t.Issue != nil || !hasTrouble(row, t.Kind) {
		return nil
	}
	n, err := s.q.TellDeskTrouble(ctx, store.TellDeskTroubleParams{ID: t.ID, ToldAt: now})
	if err != nil {
		return err
	}
	if n == 1 {
		s.log().Warn("a desk, or a workspace whose start waits for long, does not run", "workspace", row.ID, "project", deref(row.RepositoryProject), "trouble", t.Kind, "since", t.Since, "why", deref(row.RuntimeError))
	}
	if err := s.fileDeskIssue(ctx, row, t, now); err != nil {
		s.log().Warn("no issue could be filed for a workspace that does not run; it is tried again", "workspace", row.ID, "error", err)
	}
	return nil
}

func deskIssueTitle(row store.Workspace, t store.DeskTrouble) string {
	since := " since " + t.Since.UTC().Format("2006-01-02 15:04:05 UTC")
	if t.Kind == troublePassed {
		return "The workspace " + row.WorkspaceID + " waits for memory" + since
	}
	what := "waits for memory"
	if t.Kind == troubleFailed {
		what = "does not start"
	}
	return "The desk of " + deref(row.RepositoryProject) + " " + what + since
}

func deskIssueText(row store.Workspace, t store.DeskTrouble) string {
	id := strconv.FormatInt(row.ID, 10)
	text := "The workspace " + row.WorkspaceID + " of the desk (number " + id + ") does not run, so the desk does not answer. " + upperFirst(deref(row.RuntimeError)) + ".\n\n"
	if t.Kind == troubleFailed {
		return text + "It is started again by itself, with longer and longer pauses. Remove the cause, then `qits workspaces start " + id + "` starts it at once. " +
			"Its memory was kept for it for 15 minutes and is not any more, so it may have to wait for memory then. This issue is resolved by itself once the desk runs."
	}
	return text + "It goes before every other workspace, so stopping one on that node helps (`qits workspaces list`, `qits workspaces stop`), or, where the " +
		"percentages of the memory are on, a larger one for the workspaces (`qits nodes allotments set`). This issue is resolved by itself once the desk has its memory."
}

// passedIssueText is the text for a start that others may pass.
func (s *Service) passedIssueText(ctx context.Context, row store.Workspace) (string, error) {
	mb, err := s.containerMemoryMb(ctx, row)
	if err != nil {
		return "", err
	}
	nodes, err := s.mayGoTo(ctx, row)
	if err != nil {
		return "", err
	}
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Target
	}
	id := strconv.FormatInt(row.ID, 10)
	return fmt.Sprintf("The workspace %s (number %s) needs %d MiB on one of these nodes: %s. Its start has waited for longer than %d minutes, so memory is not kept for it any more, "+
		"and smaller ones may start before it. %s.\n\nIt still starts by itself when it fits. Stopping others on such a node helps "+
		"(`qits workspaces list`, `qits workspaces stop`), or a larger percentage of the memory for the workspaces (`qits nodes allotments set`). If nobody needs it, "+
		"`qits workspaces stop %s` ends the wait. This issue is resolved by itself once it starts, or does not wait any more.",
		row.WorkspaceID, id, mb, strings.Join(names, ", "), int(firstKeeps.Minutes()), upperFirst(deref(row.RuntimeError)), id), nil
}

// fileDeskIssue files the issue unless it is there, or another process is at it.
func (s *Service) fileDeskIssue(ctx context.Context, row store.Workspace, t store.DeskTrouble, now time.Time) error {
	if s.Issues == nil || deref(row.RepositoryProject) == "" {
		return nil
	}
	n, err := s.q.ClaimDeskTroubleFiling(ctx, store.ClaimDeskTroubleFilingParams{ID: t.ID, FilingAt: now, Before: now.Add(-deskIssueRetry)})
	if err != nil || n == 0 {
		return err
	}
	// It is there when the answer was lost, or when the version before filed it during the deploy.
	title := deskIssueTitle(row, t)
	issue, err := s.Issues.FindOpenIssue(ctx, title)
	if err != nil {
		return err
	}
	if issue == "" {
		text := deskIssueText(row, t)
		if t.Kind == troublePassed {
			if text, err = s.passedIssueText(ctx, row); err != nil {
				return err
			}
		}
		if issue, err = s.Issues.OpenIssue(ctx, *row.RepositoryProject, title, text); err != nil {
			return err
		}
	}
	return s.q.SetDeskTroubleIssue(ctx, store.SetDeskTroubleIssueParams{ID: t.ID, Issue: issue})
}

// settleDeskTrouble resolves the issue of a trouble that is over, and forgets the trouble. What fails, the next pass does.
func (s *Service) settleDeskTrouble(ctx context.Context, t store.DeskTrouble) {
	err := func() error {
		if s.Issues != nil && t.FilingAt != nil {
			row, err := s.q.GetWorkspace(ctx, t.WorkspaceID)
			if err != nil {
				return err
			}
			issue := deref(t.Issue)
			if issue == "" {
				if s.now().Before(t.FilingAt.Add(deskIssueRetry)) {
					return nil // it may be on its way
				}
				if issue, err = s.Issues.FindOpenIssue(ctx, deskIssueTitle(row, t)); err != nil {
					return err
				}
			}
			if issue != "" {
				if err := s.Issues.ResolveIssue(ctx, issue, whyOver(row, t.Kind)); err != nil {
					return err
				}
			}
		}
		if t.ToldAt != nil {
			s.log().Info("the trouble of a workspace is over", "workspace", t.WorkspaceID, "trouble", t.Kind, "since", t.Since)
		}
		return s.q.ForgetDeskTrouble(ctx, t.ID)
	}()
	if err == nil || ctx.Err() != nil {
		return
	}
	level := slog.LevelDebug
	if n, warnErr := s.q.WarnUnsettledDeskTrouble(ctx, store.WarnUnsettledDeskTroubleParams{ID: t.ID, UnsettledAt: s.now().UTC()}); warnErr != nil || n == 1 {
		level = slog.LevelWarn
	}
	s.log().Log(ctx, level, "could not settle the trouble of a workspace that is over; every pass tries it again, and only the first says so", "workspace", t.WorkspaceID,
		"issue", deref(t.Issue), "error", err)
}

func whyOver(row store.Workspace, kind string) string {
	switch {
	case kind == troubleFailed && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String():
		return "The desk ran. It has failed again since, which is told of anew if it lasts."
	case kind == troublePassed && live(row.RuntimeStatus):
		return "The workspace has its memory."
	case kind == troublePassed:
		return "Its start does not wait any more."
	case row.Status != apigen.WorkspaceStatusActive.String() || !live(row.RuntimeStatus):
		return "The start of the desk does not wait any more."
	case kind == troubleFailed:
		return "The desk runs."
	}
	return "The desk has its memory."
}
