package agents

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Why an agent needs a person (Java AgentAttention and AgentAttentions,
// epic qits-1681): seven rules, the first that holds is stored on the row and
// announced when its code or wait changes.

const maxReason = 300

func knownKind(k *string) (string, bool) {
	if k == nil {
		return "", false
	}
	switch *k {
	case apigen.WaitSubjectKindReleaseRequest.String(), apigen.WaitSubjectKindCiRun.String(), apigen.WaitSubjectKindWorkItem.String(), apigen.WaitSubjectKindComments.String(), apigen.WaitSubjectKindBranch.String(), apigen.WaitSubjectKindOther.String(), apigen.WaitSubjectKindTimer.String():
		return *k, true
	}
	return apigen.WaitSubjectKindOther.String(), true
}

// ciRunActive tells whether a CI step run at qits-release may still end
// (waits.StepActive).
func ciRunActive(state string) bool {
	switch state {
	case "QUEUED", "STARTING", "LEASED", "RUNNING", "ENDING":
		return true
	}
	return false
}

func isFinal(kind, state string) bool {
	switch kind {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return state == "FINALIZED" || state == "WITHDRAWN" || state == "OBSOLETE"
	case apigen.WaitSubjectKindCiRun.String():
		return !ciRunActive(state)
	case apigen.WaitSubjectKindWorkItem.String():
		return state == "DONE" || state == "DROPPED"
	case apigen.WaitSubjectKindBranch.String():
		return state == "LIVE" || state == "WITHDRAWN"
	}
	return false
}

// attention is one rule's finding.
type attention struct {
	code   string
	reason string
	since  *time.Time
	waitID *uuid.UUID
}

func hhmm(t time.Time) string { return t.UTC().Format("15:04") }

// minutesText is Java AgentAttention.duration.
func minutesText(d time.Duration) string {
	m := max(int64(d/time.Minute), 0)
	if m < 60 {
		return itoa(m) + " min"
	}
	return itoa(m/60) + " h " + itoa(m%60) + " min"
}

// evaluateAttention is Java AgentAttention.evaluate.
func evaluateAttention(a store.AgentWorktree, waits []store.AgentWait, absence *lifecycle.Absence, now time.Time, c attentionConfig) *attention {
	if a.State != apigen.AgentStateActive.String() {
		return nil
	}
	var open []store.AgentWait
	for _, w := range waits {
		if w.State == "OPEN" {
			open = append(open, w)
		}
	}
	sort.SliceStable(open, func(i, j int) bool { return open[i].CreatedAt.Before(open[j].CreatedAt) })
	if absence != nil && a.RunState == apigen.AgentRunStateRunning.String() {
		reason := "Target " + absence.TargetName + " lost its " + absence.Harness + " sign-in"
		if absence.TargetName == "qits-egress" {
			reason = "qits-egress lost its " + absence.Harness + " sign-in"
		}
		since := absence.Since
		if !since.IsZero() {
			reason += " at " + hhmm(since)
		}
		return &attention{code: apigen.AttentionCodeTargetLoginAbsent.String(), reason: reason, since: &since}
	}
	if r := subjectPassed(open); r != nil {
		return r
	}
	if r := blockedNoDesk(a, now, c); r != nil {
		return r
	}
	if r := idleNoWait(a, open, now, c); r != nil && !waitsForQuota(a) {
		return r
	}
	return overdue(open, now, c)
}

// attentionOf is evaluateAttention, and before all but a lost sign-in the dialog nobody answers and
// the message an agent does not take (qits-4749): nothing else about it moves until it does.
func (s *Service) attentionOf(a store.AgentWorktree, waits []store.AgentWait, absence *lifecycle.Absence, now time.Time) *attention {
	found := evaluateAttention(a, waits, absence, now, s.attentionConfig())
	if a.State != apigen.AgentStateActive.String() || (found != nil && found.code == apigen.AttentionCodeTargetLoginAbsent.String()) {
		return found
	}
	if waitsForQuota(a) {
		return found // it hears nothing until the reset, and its menu is for nobody to answer
	}
	if d := s.openDialog(a, now); d != nil {
		return d
	}
	if u := s.unheard(a, now); u != nil {
		return u
	}
	return found
}

// dialogAfter is how long a dialog may be open before the agent needs attention.
const dialogAfter = 5 * time.Minute

// openDialog is the finding that nobody answers the agent's dialog (qits-5596), for a daemon that says
// since when it is open. An ad-hoc agent's person is there. The finding on the row stands until a frame
// speaks against it, so a new service or a new connection of the daemon does not raise it again.
func (s *Service) openDialog(a store.AgentWorktree, now time.Time) *attention {
	if a.RunState != apigen.AgentRunStateRunning.String() || isAdhoc(a) {
		return nil
	}
	since, known := s.activity.dialogSince(a)
	if !known && deref(a.AttentionCode) == apigen.AttentionCodeDialogOpen.String() && a.AttentionSince != nil {
		since = *a.AttentionSince
	}
	if since.IsZero() || now.Before(since.Add(dialogAfter)) {
		return nil
	}
	return &attention{code: apigen.AttentionCodeDialogOpen.String(), reason: "A dialog is open since " + hhmm(since), since: &since}
}

type attentionConfig struct{ idleAfter, blockedAfter, requestOverdueAfter time.Duration }

func subjectPassed(open []store.AgentWait) *attention {
	for _, w := range open {
		kind, ok := knownKind(w.SubjectKind)
		if !ok || w.SubjectState == nil {
			continue
		}
		state := *w.SubjectState
		targets := targetStatesOf(w.TargetStates)
		if len(targets) == 0 || !contains(targets, state) {
			continue
		}
		since := &w.CreatedAt
		if w.SubjectStateAt != nil {
			since = w.SubjectStateAt
		}
		reason := "Waits on " + nameOf(w, kind)
		if waitsForTheEnd(kind, targets) {
			reason += " to end"
		} else {
			reason += " to be " + strings.Join(targets, " or ")
		}
		reason += "; it is " + state + " since " + hhmm(*since)
		id := w.ID
		return &attention{code: apigen.AttentionCodeWaitSubjectPassed.String(), reason: reason, since: since, waitID: &id}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

func waitsForTheEnd(kind string, targets []string) bool {
	if len(targets) == 0 {
		return true
	}
	for _, t := range targets {
		if isFinal(kind, t) {
			return true
		}
	}
	return false
}

func nameOf(w store.AgentWait, kind string) string {
	if kind == apigen.WaitSubjectKindCiRun.String() {
		id := w.SubjectID
		if id == nil {
			id = w.SubjectRef
		}
		if id != nil {
			return "step run " + *id
		}
	} else if w.SubjectQualifiedID != nil {
		return *w.SubjectQualifiedID
	} else if w.SubjectRef != nil {
		return *w.SubjectRef
	}
	return w.Label
}

// explicitlyBlockedForAttention is the attention's reading: EXPLICIT or BOTH
// only.
func explicitlyBlockedForAttention(a store.AgentWorktree) bool {
	if a.EntityBlocked == nil || !*a.EntityBlocked || a.BlockSource == nil {
		return false
	}
	s := strings.ToUpper(*a.BlockSource)
	return s == "EXPLICIT" || s == "BOTH"
}

func exemptingBlock(a store.AgentWorktree) bool {
	return a.EntityBlocked != nil && *a.EntityBlocked &&
		(a.BlockSource == nil || strings.TrimSpace(*a.BlockSource) == "" || explicitlyBlockedForAttention(a))
}

func blockedNoDesk(a store.AgentWorktree, now time.Time, c attentionConfig) *attention {
	if !explicitlyBlockedForAttention(a) || a.BlockedAt == nil {
		return nil
	}
	blocked := now.Sub(*a.BlockedAt)
	if blocked < c.blockedAfter {
		return nil
	}
	if a.DeskAskedAt != nil && !a.DeskAskedAt.Before(*a.BlockedAt) {
		return nil
	}
	reason := "Blocked " + minutesText(blocked)
	if a.BlockAuthor != nil && strings.TrimSpace(*a.BlockAuthor) != "" {
		reason += " by " + *a.BlockAuthor
	}
	return &attention{code: apigen.AttentionCodeBlockedNoDesk.String(), reason: reason + ", no @desk comment since", since: a.BlockedAt}
}

func idleNoWait(a store.AgentWorktree, open []store.AgentWait, now time.Time, c attentionConfig) *attention {
	if holdsNoItem(a) || a.RunState != apigen.AgentRunStateRunning.String() || a.WaitingSince == nil || len(open) > 0 || a.PendingText != nil ||
		exemptingBlock(a) || isBetweenPhases(a.EntityStatus) || isClosed(a.EntityStatus) {
		return nil
	}
	idle := now.Sub(*a.WaitingSince)
	if idle < c.idleAfter {
		return nil
	}
	return &attention{code: apigen.AttentionCodeIdleNoWait.String(), reason: "Idle " + minutesText(idle) + " with no wait and no block", since: a.WaitingSince}
}

func overdue(open []store.AgentWait, now time.Time, c attentionConfig) *attention {
	for _, w := range open {
		kind, ok := knownKind(w.SubjectKind)
		if !ok || w.SubjectState == nil {
			continue
		}
		state := *w.SubjectState
		id := w.ID
		if kind == apigen.WaitSubjectKindCiRun.String() && ciRunActive(state) && w.SubjectExpectedBy != nil && now.After(*w.SubjectExpectedBy) {
			return &attention{code: apigen.AttentionCodeWaitOverdue.String(), reason: runOverdue(w, kind, now), since: w.SubjectExpectedBy, waitID: &id}
		}
		if kind == apigen.WaitSubjectKindReleaseRequest.String() && !isFinal(kind, state) && w.SubjectStateAt != nil {
			unchanged := now.Sub(*w.SubjectStateAt)
			if unchanged >= c.requestOverdueAfter {
				since := w.SubjectStateAt.Add(c.requestOverdueAfter)
				return &attention{code: apigen.AttentionCodeWaitOverdue.String(), reason: nameOf(w, kind) + " " + state + ", unchanged for " +
					minutesText(unchanged), since: &since, waitID: &id}
			}
		}
	}
	return nil
}

func runOverdue(w store.AgentWait, kind string, now time.Time) string {
	name := nameOf(w, kind)
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	state := *w.SubjectState
	forHowLong := ""
	if w.SubjectStateAt != nil {
		forHowLong = " for " + minutesText(now.Sub(*w.SubjectStateAt))
	}
	if state == "RUNNING" && w.SubjectStateAt != nil && w.SubjectExpectedBy.After(*w.SubjectStateAt) {
		return name + " RUNNING" + forHowLong + ", expected about " + minutesText(w.SubjectExpectedBy.Sub(*w.SubjectStateAt))
	}
	return name + " " + state + forHowLong + ", past its expected finish at " + hhmm(*w.SubjectExpectedBy)
}

func (s *Service) attentionConfig() attentionConfig {
	return attentionConfig{idleAfter: s.Settings.AttentionIdleAfter, blockedAfter: s.Settings.AttentionBlockedAfter,
		requestOverdueAfter: s.Settings.AttentionRequestOverdue}
}

func micros(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Truncate(time.Microsecond)
	return &v
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func sameUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// stored tells whether the row holds the finding already.
func stored(a store.AgentWorktree, at *attention) bool {
	if at == nil {
		return a.AttentionCode == nil && a.AttentionReason == nil && a.AttentionSince == nil && a.AttentionWaitID == nil
	}
	return deref(a.AttentionCode) == at.code && a.AttentionCode != nil && sameUUID(at.waitID, a.AttentionWaitID) &&
		sameString(ptr(bounded(at.reason, maxReason)), a.AttentionReason) && sameTime(micros(at.since), a.AttentionSince)
}

// absenceOf is the sign-in the agent's harness lacks in qits-egress, nil when none.
func (s *Service) absenceOf(a store.AgentWorktree, _ map[int64]string) *lifecycle.Absence {
	if a.WorkspaceID == nil || s.Lifecycle == nil {
		return nil
	}
	logins := s.Lifecycle.Logins()
	if logins == nil {
		return nil
	}
	if abs, ok := logins.Absent("", a.Harness); ok {
		return &abs
	}
	return nil
}

func (s *Service) targetsOf(ctx context.Context, rows []store.AgentWorktree) map[int64]string {
	out := map[int64]string{}
	var ids []int64
	seen := map[int64]bool{}
	for _, a := range rows {
		if a.WorkspaceID != nil && !seen[*a.WorkspaceID] {
			seen[*a.WorkspaceID] = true
			ids = append(ids, *a.WorkspaceID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	ws, err := s.q.ListWorkspacesByIDs(ctx, ids)
	if err != nil {
		return out
	}
	for _, w := range ws {
		if w.TargetID != nil {
			out[w.ID] = w.TargetID.String()
		}
	}
	return out
}

// ReevaluateAll evaluates every candidate's attention and writes what moved.
func (s *Service) ReevaluateAll(ctx context.Context) int {
	rows, err := s.q.ListAttentionCandidates(ctx)
	if err != nil || len(rows) == 0 {
		s.warn("attention", err)
		return 0
	}
	ids := make([]uuid.UUID, len(rows))
	for i, a := range rows {
		ids[i] = a.ID
	}
	open, err := s.q.ListOpenWaitsOfAgents(ctx, ids)
	if err != nil {
		s.warn("attention", err)
		return 0
	}
	byAgent := map[uuid.UUID][]store.AgentWait{}
	for _, w := range open {
		if w.AgentID != nil {
			byAgent[*w.AgentID] = append(byAgent[*w.AgentID], w)
		}
	}
	targets := s.targetsOf(ctx, rows)
	now := s.now()
	written := 0
	for _, a := range rows {
		if stored(a, s.attentionOf(a, byAgent[a.ID], s.absenceOf(a, targets), now)) {
			continue
		}
		if s.reevaluateAt(ctx, a.ID, now) {
			written++
		}
	}
	return written
}

func (s *Service) reevaluate(ctx context.Context, id uuid.UUID) { s.reevaluateAt(ctx, id, s.now()) }

// Reevaluate evaluates the agents' attention again (Java
// AgentAttentions.reevaluate): the declared waits (qits-3346) call it when a
// wait opens, moves or closes. Each agent once.
func (s *Service) Reevaluate(ctx context.Context, ids []uuid.UUID) {
	seen := map[uuid.UUID]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			s.reevaluate(ctx, id)
		}
	}
}

func (s *Service) evaluateRow(ctx context.Context, q *store.Queries, a store.AgentWorktree, now time.Time) *attention {
	var open []store.AgentWait
	targets := map[int64]string{}
	if a.State == apigen.AgentStateActive.String() {
		open, _ = q.ListOpenWaitsOfAgents(ctx, []uuid.UUID{a.ID})
		targets = s.targetsOf(ctx, []store.AgentWorktree{a})
	}
	return s.attentionOf(a, open, s.absenceOf(a, targets), now)
}

// reevaluateAt writes the agent's attention when it moved, and announces a
// change of code or wait.
func (s *Service) reevaluateAt(ctx context.Context, id uuid.UUID, now time.Time) bool {
	var event *AttentionChanged
	written := false
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, id)
		if err != nil || !found {
			return err
		}
		at := s.evaluateRow(ctx, q, a, now)
		if stored(a, at) {
			return nil
		}
		var code *string
		var waitID *uuid.UUID
		if at != nil {
			code, waitID = &at.code, at.waitID
		}
		announced := !sameString(code, a.AttentionCode) || !sameUUID(waitID, a.AttentionWaitID)
		a.AttentionCode, a.AttentionWaitID = code, waitID
		a.AttentionReason, a.AttentionSince = nil, nil
		if at != nil {
			a.AttentionReason, a.AttentionSince = ptr(bounded(at.reason, maxReason)), micros(at.since)
		}
		if announced && a.State == apigen.AgentStateActive.String() {
			event = &AttentionChanged{AgentID: a.ID.String(), AgentName: deref(a.AgentName), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
				RepositoryID: deref(a.RepositoryID), Code: code, Reason: a.AttentionReason, Since: instantPtr(a.AttentionSince),
				repository: a.Repository().Key(), item: a.Item()}
			if waitID != nil {
				event.WaitID = ptr(waitID.String())
			}
			s.log().Info("an agent's attention moved", "agent", a.ID, "code", deref(code), "reason", deref(a.AttentionReason))
		}
		written = true
		return update(ctx, q, a)
	})
	if err != nil {
		s.log().Warn("an agent's attention was not evaluated", "agent", id, "error", err)
		return false
	}
	if event != nil {
		event.ProjectID = s.projectSlugOf(ctx, event.repository)
		s.announce(ctx, EventAttentionChanged, now, event.repository, event.item, event)
	}
	return written
}

// OnDeskMention records that a work item's thread asked the desk: its ACTIVE
// agent's deskAskedAt moves to the comment's time.
func (s *Service) OnDeskMention(ctx context.Context, item workids.Ref, commentedAt time.Time) (uuid.UUID, bool) {
	if item.IsZero() {
		return uuid.Nil, false
	}
	if commentedAt.IsZero() {
		commentedAt = s.now()
	}
	at := commentedAt.Truncate(time.Microsecond)
	var id uuid.UUID
	found := false
	err := s.tx(ctx, func(q *store.Queries) error {
		active, err := q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(item))
		if isNoRows(err) {
			return nil
		}
		if err != nil {
			return err
		}
		a, ok, err := lockAgent(ctx, q, active.ID)
		if err != nil || !ok {
			return err
		}
		id, found = a.ID, true
		if a.DeskAskedAt != nil && !a.DeskAskedAt.Before(at) {
			return nil
		}
		a.DeskAskedAt = &at
		return update(ctx, q, a)
	})
	if err != nil {
		s.log().Warn("could not record a desk mention", "entity", item, "error", err)
		return uuid.Nil, false
	}
	if found {
		s.log().Info("an agent's item asked the desk", "agent", id, "entity", item, "at", at)
		s.reevaluate(ctx, id)
	}
	return id, found
}
