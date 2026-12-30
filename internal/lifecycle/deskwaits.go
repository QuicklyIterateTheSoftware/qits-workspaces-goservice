package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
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
//	REPEATED  it failed repeatedFailures times within repeatedWithin, however short each was. It is told of at once, and lasts until
//	          the desk has not been down for repeatedWithin. Of FAILED and REPEATED only one gets an issue (the queries see to that)
//
// The failures that REPEATED counts are in desk_failure, written with the row, as a look misses a short one (noteDeskFailure).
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
	// And with a REPEATED.
	troubleRepeated = "REPEATED"
	// repeatedFailures failures within repeatedWithin are told of.
	repeatedFailures = 3
	repeatedWithin   = time.Hour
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
	if err := s.tellOfLeftDirectories(ctx); err != nil && ctx.Err() == nil {
		s.log().Warn("could not tell of desk directories left behind; the next pass does", "error", err)
	}
}

// failedBy tells whether the container c, which made now of the row was, has the workspace down through a fault, and why: it failed, or
// it ended by itself after the workspace ran. One that somebody stops is no fault, and a maintenance leaves the row as it is.
func failedBy(was, now store.Workspace, c nodescontrol.Container) (why string, down bool) {
	if c.Wanted != "running" || now.RuntimeStatus == was.RuntimeStatus {
		return "", false
	}
	switch now.RuntimeStatus {
	case apigen.WorkspaceRuntimeStatusFailed.String():
		return deref(now.RuntimeError), true
	case apigen.WorkspaceRuntimeStatusStopped.String():
		return exitedText(c.ExitCode), c.State == nodescontrol.StateExited && was.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()
	}
	return "", false
}

// noteDeskFailure notes that the desk with the row was is down through a fault, in the transaction that writes the row, so that no
// restart of this service loses it and two processes note it once. One that is down already goes on. What is seen first after its node
// was away, or in maintenance, is no fault of the desk.
func (s *Service) noteDeskFailure(ctx context.Context, q *store.Queries, was store.Workspace, why string) error {
	if s.Containers == nil || !was.ProjectAgents || was.Adhoc || was.LeaseID != nil || saysNodeAway(was) || isStoppedByMaintenance(was) {
		return nil
	}
	now := s.now().UTC()
	if was.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String() { // written by the version before, which ends none
		if err := q.EndNotedDeskFailure(ctx, store.EndNotedDeskFailureParams{WorkspaceID: was.ID, OverAt: now}); err != nil {
			return err
		}
	}
	return q.NoteDeskFailure(ctx, store.NoteDeskFailureParams{WorkspaceID: was.ID, FailedAt: now, Why: why})
}

// noteOfRepeated ends the failures of the desks that run, or that nobody wants to run any more, and notes the desks that failed again and
// again. failures were read before desks: whoever runs, or is not wanted, came to that after them.
func (s *Service) noteOfRepeated(ctx context.Context, failures []store.DeskFailure, desks map[int64]store.Workspace, now time.Time) error {
	after := now.Add(-repeatedWithin)
	times := map[int64]int{}
	for _, f := range failures {
		desk, wanted := desks[f.WorkspaceID]
		if f.OverAt == nil && (!wanted || desk.RuntimeStatus == apigen.WorkspaceRuntimeStatusRunning.String()) {
			if err := s.q.EndNotedDeskFailureByID(ctx, store.EndNotedDeskFailureByIDParams{ID: f.ID, OverAt: now}); err != nil {
				return err
			}
		}
		if wanted && f.FailedAt.After(after) {
			times[f.WorkspaceID]++
		}
	}
	for id, n := range times {
		if n < repeatedFailures {
			continue
		}
		if err := s.tx(ctx, func(q *store.Queries) error {
			if _, err := q.LockWorkspace(ctx, id); err != nil {
				return err
			}
			return q.BeginRepeatedDeskTrouble(ctx, store.BeginRepeatedDeskTroubleParams{WorkspaceID: id, After: after, Times: repeatedFailures})
		}); err != nil {
			return err
		}
	}
	return s.q.DeleteOldDeskFailures(ctx, after)
}

// failuresOf are the failures of the desk that are still known, the first one first.
func (s *Service) failuresOf(ctx context.Context, id int64) ([]store.DeskFailure, error) {
	all, err := s.q.ListDeskFailures(ctx)
	return slices.DeleteFunc(all, func(f store.DeskFailure) bool { return f.WorkspaceID != id }), err
}

// mostWithin is the largest number of the failures, in their order, that began within repeatedWithin.
func mostWithin(failures []store.DeskFailure) int {
	most, first := 0, 0
	for i, f := range failures {
		for !failures[first].FailedAt.After(f.FailedAt.Add(-repeatedWithin)) {
			first++
		}
		most = max(most, i-first+1)
	}
	return most
}

func (s *Service) tellOfDeskWaits(ctx context.Context) error {
	failures, err := s.q.ListDeskFailures(ctx)
	if err != nil {
		return err
	}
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
	if err := s.noteOfRepeated(ctx, failures, desks, now); err != nil {
		return err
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
		case t.OverAt == nil && t.Kind == troubleRepeated:
			var n int64
			if n, err = s.q.EndRepeatedDeskTrouble(ctx, store.EndRepeatedDeskTroubleParams{ID: t.ID, OverAt: now, Before: now.Add(-repeatedWithin)}); n == 1 {
				s.settleDeskTrouble(ctx, t)
			} else if err == nil && wanted {
				err = s.tellOfDesk(ctx, row, t, now)
			}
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
	case troubleRepeated:
		return true // also while it runs shortly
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
		troubleMaintenance: deskWaitAlarm, troubleRepeated: 0}[t.Kind]
	if now.Before(t.Since.Add(after)) || t.Issue != nil || !hasTrouble(row, t.Kind) {
		return nil
	}
	var failures []store.DeskFailure
	if t.Kind == troubleRepeated {
		var err error
		if failures, err = s.failuresOf(ctx, row.ID); err != nil {
			return err
		}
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
			detail = append(detail, "memoryMb", mb, "nodes", namesOf(nodes))
			if err != nil {
				detail = append(detail, "unread", err)
			}
		}
		what := "a desk, or a workspace whose start waits for long, does not run"
		if t.Kind == troubleRenewal {
			what = "a desk runs on an old image, as its renewal has been put off for long"
		} else if t.Kind == troubleMaintenance {
			what = "a desk does not run, as its node is in maintenance"
		} else if t.Kind == troubleRepeated {
			what = "a desk fails again and again"
			var reasons []string
			for _, f := range failures {
				reasons = append(reasons, f.FailedAt.UTC().Format(time.RFC3339)+" "+f.Why)
			}
			detail = append(detail, "times", mostWithin(failures), "failures", reasons)
		}
		s.log().Warn(what, detail...)
	}
	if err := s.fileDeskIssue(ctx, row, t, failures, now); err != nil {
		level := slog.LevelDebug
		if s.newRefusal(t.ID, err) {
			level = slog.LevelWarn
		}
		s.log().Log(ctx, level, "no issue could be filed for the trouble of a workspace; it is tried again, and only a new reason is told of", "workspace", row.ID,
			"trouble", t.Kind, "error", err)
	}
	return nil
}

// withDigit is a word that has a digit, a port or a time say.
var withDigit = regexp.MustCompile(`[\p{L}\p{N}_.:-]*\p{N}[\p{L}\p{N}_.:-]*`)

// refusalKey is what tells one reason for no issue from another: the HTTP status, if there is one, and the message but for its numbers.
func refusalKey(err error) string {
	status := 0
	var answered interface{ HTTPStatus() int }
	if errors.As(err, &answered) {
		status = answered.HTTPStatus()
	}
	return strconv.Itoa(status) + " " + withDigit.ReplaceAllString(err.Error(), "#")
}

// newRefusal notes why no issue could be filed for the trouble, and tells whether this process has not said so yet.
func (s *Service) newRefusal(trouble int64, err error) bool {
	key := refusalKey(err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unfiled[trouble][key] {
		return false
	}
	if s.unfiled[trouble] == nil {
		s.unfiled[trouble] = map[string]bool{}
	}
	s.unfiled[trouble][key] = true
	return true
}

// forgetRefusals forgets those of the troubles that have an issue, or are gone.
func (s *Service) forgetRefusals(troubles []store.DeskTrouble) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.unfiled, func(id int64, _ map[string]bool) bool {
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
	case troubleRepeated:
		what = "fails again and again"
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
		waitsFor, advice := memoryAdvice(why)
		before += " waits for " + waitsFor
		if waitsFor == "memory" {
			node := deref(row.Node)
			if m := nodeIsWhy.FindStringSubmatch(why); node == "" && m != nil {
				node = m[1] // of several, the one that the reason and the advice are about
			}
			where := "its nodes"
			if node != "" {
				where = "node " + shortened(node, issueNodeLimit)
			}
			before += " on " + where
		}
		after = ". " + advice + " Once the desk starts, this issue closes by itself."
	}
	return withReason(before, why, after)
}

// What both memoryAdvice and passedAdvice say.
const (
	// whatServicesHave names the command that counts the swarm services too: `qits nodes containers list` leaves them out.
	whatServicesHave     = "`qits nodes allotments list` shows what each service has."
	noPercentageThere    = "The workspaces have no percentage there: `qits nodes allotments set` gives them one."
	smallPercentageThere = "The percentage of the workspaces there is too small: `qits nodes allotments set` raises it."
)

// memoryAdvice is what the desk waits for, and what helps, by the reason why no node had the memory for it. Stopping other workspaces does
// so only when the percentage is large enough and they have enough there. Without the numbers of this service nobody knows: it says "if".
func memoryAdvice(why string) (waitsFor, advice string) {
	has := func(part string) bool { return strings.Contains(why, part) }
	switch {
	case has(noNodeKnown) && has(" (before: "):
		return "the machine that has its directory", "If a node of now is that machine, say so: `qits workspaces placement-nodes same-machine <node> '<the name with before>'`."
	case has(noNodeListed), has(noNodeKnown):
		return "a node", "Name one: `qits workspaces placement-nodes set <node>`."
	case has(noNodeTakesIt):
		return "a node", "Stopping another one does not help; `qits nodes list` shows the nodes."
	case has(noPercentage):
		return "memory", noPercentageThere
	case has(budgetUnread):
		return "memory", "Stopping another one does not help. It is tried again."
	}
	const ifOthersHaveEnough = "If others have enough there, stop one: `qits workspaces list`, `qits workspaces stop <number>`."
	m := countedByShare.FindStringSubmatch(why)
	if m == nil {
		return "memory", ifOthersHaveEnough
	}
	number := func(i int) int64 { n, _ := strconv.ParseInt(m[i], 10, 64); return n }
	switch asked := number(1); {
	case number(2) < asked:
		return "memory", smallPercentageThere
	case m[3] == "": // nodes-control does not tell what the free memory is made of
		return "memory", ifOthersHaveEnough
	case number(3) < asked:
		return "memory", "Stopping other workspaces does not free enough there; " + whatServicesHave
	}
	return "memory", "Stop one or more others there: `qits workspaces list`, then `qits workspaces stop <number>`."
}

// RepeatedIssueText is the description of the issue of a desk that failed that many times within an hour, the last time for the reason why.
func RepeatedIssueText(row store.Workspace, times int, why string) string {
	return withReason(fmt.Sprintf("The desk does not keep running: workspace %d failed %d times within an hour", row.ID, times), why,
		fmt.Sprintf(". It is started again by itself; `qits workspaces show %d` tells more. After an hour without a failure this issue closes by itself.", row.ID))
}

// withReason is the description of an issue with the reason between before and after, in the room that is left.
func withReason(before, why, after string) string {
	why = strings.TrimLeft(why, ": ")
	if why = shortened(strings.TrimRight(why, ". "), issueLimit-utf8.RuneCountInString(before+after)-len(" ()")); why != "" {
		before += " (" + why + ")"
	}
	return before + after
}

// PassedIssueText is the description of the issue of a start that others may pass. It needs mb MiB on one of the nodes, whose names get
// the room that is left. othersHave tells whether another workspace has memory on one of them, nil when that cannot be told. mayUseMb is
// the most that the percentages let the workspaces have on one of them, below 0 without any percentage there, and nil when they do not
// limit it on each node, or that cannot be told.
func PassedIssueText(row store.Workspace, mb int, nodes []string, othersHave *bool, mayUseMb *int64) string {
	before := fmt.Sprintf("Workspace %d has waited over %d minutes for %d MiB of memory on ", row.ID, int(firstKeeps.Minutes()), mb)
	after := ", and smaller ones may go first. " + passedAdvice(mb, othersHave, mayUseMb)
	return before + someOf(nodes, issueLimit-utf8.RuneCountInString(before+after)) + after
}

// passedAdvice is what helps a start that others may pass. It does not say that somebody has the memory: when nobody can tell what the
// percentages are, all of it may be free.
func passedAdvice(mb int, othersHave *bool, mayUseMb *int64) string {
	const onceStarted = " Once it starts, this closes by itself."
	switch {
	case othersHave != nil && *othersHave:
		return "Stop one there: `qits workspaces list`, then `qits workspaces stop <number>`. This issue then closes by itself."
	case mayUseMb != nil && *mayUseMb < 0:
		return noPercentageThere + onceStarted
	case mayUseMb != nil && *mayUseMb < int64(mb):
		return smallPercentageThere + onceStarted
	case othersHave == nil:
		return "Stop a workspace there, if any; " + whatServicesHave + onceStarted
	}
	return "No other workspace has memory there; " + whatServicesHave + onceStarted
}

// someOf are the names in at most limit characters. It says how many it leaves out, and cuts the first one when even that has no room.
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
		over := utf8.RuneCountInString(text) - limit
		if over <= 0 {
			return text
		}
		if n == 1 {
			return shortened(short[0], max(utf8.RuneCountInString(short[0])-over, 1)) + strings.TrimPrefix(text, short[0])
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
func (s *Service) passedNeeds(ctx context.Context, row store.Workspace) (mb int, nodes []nodescontrol.Node, err error) {
	if mb, err = s.containerMemoryMb(ctx, row); err != nil {
		return 0, nil, err
	}
	nodes, err = s.mayGoTo(ctx, row)
	return mb, nodes, err
}

func namesOf(nodes []nodescontrol.Node) (names []string) {
	for _, n := range nodes {
		names = append(names, n.Target)
	}
	return names
}

// mayUseMb is the mayUseMb of PassedIssueText.
func (s *Service) mayUseMb(ctx context.Context, row store.Workspace, nodes []nodescontrol.Node) *int64 {
	m := measured{known: nodes, shares: map[string]share{}}
	if err := m.readShares(ctx, s); err != nil {
		s.log().Info("could not tell what the percentages allow on the nodes that a start waits for; its issue does not say", "workspace", row.ID, "error", err)
		return nil
	}
	if len(nodes) == 0 || len(m.shares) < len(nodes) {
		return nil // there is a node whose percentages do not apply
	}
	most := int64(-1)
	for _, h := range m.shares {
		switch {
		case h.row == nil || h.row.Percent == nil:
		case h.row.AllottedMb == nil:
			return nil // the memory of the node was not measured
		default:
			most = max(most, *h.row.AllottedMb)
		}
	}
	return &most
}

// othersHaveMemory tells whether a workspace other than row has memory on one of the nodes, nil when nodes-control does not say, or
// there is no node.
func (s *Service) othersHaveMemory(ctx context.Context, row store.Workspace, nodes []string) *bool {
	if len(nodes) == 0 {
		return nil
	}
	containers, err := s.Containers.ListContainers(ctx, Consumer)
	if err != nil {
		s.log().Info("could not tell whether another workspace has memory on the nodes that a start waits for; its issue does not say", "workspace", row.ID, "error", err)
		return nil
	}
	have := slices.ContainsFunc(containers, func(c nodescontrol.Container) bool {
		return c.Consumer == Consumer && !isPreparation(c) && deref(c.Reference) != workKey(row.ID) && slices.Contains(nodes, c.Node.Target) && takesMemory(c)
	})
	return &have
}

// fileDeskIssue files the issue unless it is there, or another process is at it. failures are those of a REPEATED.
func (s *Service) fileDeskIssue(ctx context.Context, row store.Workspace, t store.DeskTrouble, failures []store.DeskFailure, now time.Time) error {
	if s.Issues == nil || deref(row.RepositoryProject) == "" {
		return nil
	}
	var n int64
	err := s.tx(ctx, func(q *store.Queries) (err error) {
		if t.Kind == troubleFailed { // against a REPEATED that begins just now (BeginRepeatedDeskTrouble)
			if _, err := q.LockWorkspace(ctx, row.ID); err != nil {
				return err
			}
		}
		n, err = q.ClaimDeskTroubleFiling(ctx, store.ClaimDeskTroubleFilingParams{ID: t.ID, FilingAt: now, Before: now.Add(-deskIssueRetry)})
		return err
	})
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
			names := namesOf(nodes)
			text = PassedIssueText(row, mb, names, s.othersHaveMemory(ctx, row, names), s.mayUseMb(ctx, row, nodes))
		} else if t.Kind == troubleRepeated {
			last := store.DeskFailure{}
			if len(failures) > 0 {
				last = failures[len(failures)-1]
			}
			text = RepeatedIssueText(row, mostWithin(failures), last.Why)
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
	case kind == troubleRepeated && row.Status != apigen.WorkspaceStatusActive.String():
		return "The workspace of the desk is closed."
	case kind == troubleRepeated:
		return "The desk has not failed for an hour."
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
