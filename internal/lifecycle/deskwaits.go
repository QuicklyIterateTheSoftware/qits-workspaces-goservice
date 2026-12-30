package lifecycle

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
//
// And a desk that runs, but on an old image (imagefirst.go), as nobody else sees that:
//
//	RENEWAL   its renewal has been put off for renewalAlarm. That lasts until its row does not say so any more

//
// And one that the maintenance of its node keeps from running, which could go to no other node (maintenance.go):
//
//	MAINTENANCE  that has lasted for deskWaitAlarm. It goes on until the maintenance is over, or the desk starts elsewhere

const (
	troubleMemory = "MEMORY"
	troubleFailed = "FAILED"
	troublePassed = "PASSED"
	// The version before takes a RENEWAL for a trouble that is over: it resolves the issue and deletes the row.
	troubleRenewal = "RENEWAL"
	// So it does with a MAINTENANCE.
	troubleMaintenance = "MAINTENANCE"
	// renewalAlarm is how long the renewal of a desk is put off before somebody is told: pullRefusedFor and more are over then.
	renewalAlarm = 3 * time.Hour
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
		for kind, since := range map[string]*time.Time{troubleMemory: row.QueuedAt, troubleFailed: nil, troubleRenewal: nil, troubleMaintenance: nil} {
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
	s.forgetRefusals(troubles)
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
		return waitsToStart(row) && !refusedForMaintenance(row) // which ends by itself
	case troubleRenewal:
		return row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() && isNotRenewed(row)
	case troubleMaintenance:
		return isStoppedByMaintenance(row) || refusedForMaintenance(row)
	}
	return !refusedForMaintenance(row) && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() && strings.HasPrefix(deref(row.RuntimeError), noSpacePrefix)
}

// stillTrouble tells whether a trouble that began goes on. A STOPPED row whose start does not wait and that has no reason was stopped.
func stillTrouble(row store.Workspace, kind string) bool {
	if kind == troubleRenewal { // its node may be away, which the row says then
		return row.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() && row.RuntimeError != nil && !isNotRecreated(row)
	}
	if kind == troubleMaintenance {
		return hasTrouble(row, kind)
	}
	switch row.RuntimeStatus {
	case apigen.WorkspaceRuntimeStatusStopped.String():
		return row.QueuedAt != nil || row.RuntimeError != nil
	case apigen.WorkspaceRuntimeStatusRunning.String():
		return false
	}
	return kind == troubleFailed
}

func (s *Service) tellOfDesk(ctx context.Context, row store.Workspace, t store.DeskTrouble, now time.Time) error {
	after := map[string]time.Duration{troubleMemory: deskWaitAlarm, troubleFailed: failedKeeps, troublePassed: firstKeeps, troubleRenewal: renewalAlarm,
		troubleMaintenance: deskWaitAlarm}[t.Kind]
	if now.Before(t.Since.Add(after)) || t.Issue != nil || !hasTrouble(row, t.Kind) {
		return nil
	}
	n, err := s.q.TellDeskTrouble(ctx, store.TellDeskTroubleParams{ID: t.ID, ToldAt: now})
	if err != nil {
		return err
	}
	if n == 1 {
		// The issue has no room for all of this.
		detail := []any{"workspace", row.ID, "project", deref(row.RepositoryProject), "trouble", t.Kind, "since", t.Since, "node", deref(row.Node), "why", deref(row.RuntimeError)}
		if t.Kind == troublePassed {
			mb, nodes, err := s.passedNeeds(ctx, row)
			detail = append(detail, "memoryMb", mb, "nodes", nodes)
			if err != nil {
				detail = append(detail, "unread", err)
			}
		}
		what := "a desk, or a workspace whose start waits for long, does not run"
		if t.Kind == troubleRenewal {
			what = "a desk runs on an old image, as its renewal has been put off for long"
		} else if t.Kind == troubleMaintenance {
			what = "a desk does not run, as its node is in maintenance"
		}
		s.log().Warn(what, detail...)
	}
	if err := s.fileDeskIssue(ctx, row, t, now); err != nil {
		level := slog.LevelDebug
		if s.newRefusal(t.ID, err.Error()) {
			level = slog.LevelWarn
		}
		s.log().Log(ctx, level, "no issue could be filed for the trouble of a workspace; it is tried again, and only a new reason is told of", "workspace", row.ID,
			"trouble", t.Kind, "error", err)
	}
	return nil
}

// newRefusal notes why no issue could be filed for the trouble, and tells whether this process has not just said so.
func (s *Service) newRefusal(trouble int64, why string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, said := s.unfiled[trouble]
	s.unfiled[trouble] = why
	return !said || last != why
}

// forgetRefusals forgets those of the troubles that have an issue, or are gone.
func (s *Service) forgetRefusals(troubles []store.DeskTrouble) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.unfiled, func(id int64, _ string) bool {
		return !slices.ContainsFunc(troubles, func(t store.DeskTrouble) bool { return t.ID == id && t.Issue == nil })
	})
}

// DeskIssueTitle is the title of the issue, by which it is found again. qits-projects has no limit for it.
func DeskIssueTitle(row store.Workspace, t store.DeskTrouble) string {
	since := " since " + t.Since.UTC().Format("2006-01-02 15:04:05 UTC")
	if t.Kind == troublePassed {
		return "The workspace " + row.WorkspaceID + " waits for memory" + since
	}
	what := "waits for memory"
	switch t.Kind {
	case troubleFailed:
		what = "does not start"
	case troubleRenewal:
		what = "is not renewed"
	case troubleMaintenance:
		what = "is stopped by the maintenance of its node"
	}
	return "The desk of " + deref(row.RepositoryProject) + " " + what + since
}

// issueLimit is the most characters that qits-projects takes in the description of an issue. It refuses a longer one with 400.
const issueLimit = 280

// issueNodeLimit is the most characters of a node's name in an issue.
const issueNodeLimit = 24

// DeskIssueText is the description of the issue of a desk that waits for memory, failed or is not renewed. The reason gets the room that is left.
func DeskIssueText(row store.Workspace, kind string) string {
	id := strconv.FormatInt(row.ID, 10)
	before := "The desk is down: workspace " + id
	why := strings.TrimPrefix(deref(row.RuntimeError), noSpacePrefix)
	var after string
	switch kind {
	case troubleRenewal:
		before = "The desk runs on an old image: workspace " + id + " cannot get the new one on node " + shortened(deref(row.Node), issueNodeLimit)
		after = ". It is tried again. Once that works, this issue closes by itself."
		if _, reason, ok := strings.Cut(why, notRenewedWhy); ok {
			why = strings.TrimSuffix(reason, ")")
		}
	case troubleMaintenance:
		before += " waits for the end of the maintenance of node " + shortened(deref(row.Node), issueNodeLimit)
		after = ". That may change: `qits workspaces show " + id + "` tells. The desk then goes on and this issue closes by itself."
		if _, until, ok := strings.Cut(why, " until "); ok {
			why, _, _ = strings.Cut("until "+until, "; it ")
		}
	case troubleFailed:
		before += " fails to start"
		after = ". It is tried again by itself. With the cause gone, `qits workspaces start " + id + "` starts it at once. This issue then closes by itself."
	default:
		where := "its nodes"
		if node := deref(row.Node); node != "" {
			where = "node " + shortened(node, issueNodeLimit)
		}
		before += " waits for memory on " + where
		after = ". Stopping another there helps: `qits workspaces stop <number>`. Then the desk starts and this issue closes by itself."
	}
	why = strings.TrimLeft(why, ": ")
	if why = shortened(strings.TrimRight(why, ". "), issueLimit-utf8.RuneCountInString(before+after)-len(" ()")); why != "" {
		before += " (" + why + ")"
	}
	return before + after
}

// PassedIssueText is the description of the issue of a start that others may pass. It needs mb MiB on one of the nodes, whose names get
// the room that is left.
func PassedIssueText(row store.Workspace, mb int, nodes []string) string {
	before := fmt.Sprintf("Workspace %d has waited over %d minutes for %d MiB of memory on ", row.ID, int(firstKeeps.Minutes()), mb)
	after := ", and smaller ones may go first. Stopping one there helps: `qits workspaces stop <number>`. Then it starts and this issue closes by itself."
	return before + someOf(nodes, issueLimit-utf8.RuneCountInString(before+after)) + after
}

// someOf are the names in at most limit characters. It says how many it leaves out.
func someOf(names []string, limit int) string {
	if len(names) == 0 {
		return "its nodes"
	}
	short := make([]string, len(names))
	for i, n := range names {
		short[i] = shortened(n, issueNodeLimit)
	}
	for n := len(short); ; n-- {
		text := strings.Join(short[:n], ", ")
		if n < len(short) {
			text += fmt.Sprintf(" and %d more", len(short)-n)
		}
		if n == 1 || utf8.RuneCountInString(text) <= limit {
			return text
		}
	}
}

// shortened is text on one line and without backticks, which would open code in the issue, in at most limit characters. A cut ends in "…".
func shortened(text string, limit int) string {
	r := []rune(strings.Join(strings.Fields(strings.ReplaceAll(text, "`", "'")), " "))
	if len(r) <= limit {
		return string(r)
	}
	return strings.TrimRight(string(r[:limit-1]), " ") + "…"
}

// passedNeeds are the MiB that a start needs which others may pass, and the nodes that it may go to.
func (s *Service) passedNeeds(ctx context.Context, row store.Workspace) (mb int, names []string, err error) {
	if mb, err = s.containerMemoryMb(ctx, row); err != nil {
		return 0, nil, err
	}
	nodes, err := s.mayGoTo(ctx, row)
	for _, n := range nodes {
		names = append(names, n.Target)
	}
	return mb, names, err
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
	title := DeskIssueTitle(row, t)
	issue, err := s.Issues.FindOpenIssue(ctx, title)
	if err != nil {
		return err
	}
	if issue == "" {
		text := DeskIssueText(row, t.Kind)
		if t.Kind == troublePassed {
			mb, nodes, err := s.passedNeeds(ctx, row)
			if err != nil {
				return err
			}
			text = PassedIssueText(row, mb, nodes)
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
				if issue, err = s.Issues.FindOpenIssue(ctx, DeskIssueTitle(row, t)); err != nil {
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
	case kind == troubleRenewal:
		return "The renewal of the desk is not put off any more."
	case kind == troubleMaintenance:
		return "The maintenance does not keep the desk from running any more."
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
