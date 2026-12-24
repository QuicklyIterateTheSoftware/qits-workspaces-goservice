package waits

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The outcome of a join (qits-5060). A branch may conflict at the moment it
// joins a release request, before the listener handles its JOINED: the wait
// that answers for the join is then younger than the outcome, which a wait
// takes for old news otherwise (qits-1677, qits-1731).
//
//   - One wait of the holder answers for a join: the membership wait it
//     declares, or the OPEN wait that covers the branch already.
//   - wait_delivery (V0013) says from when on the wait accounts for the
//     branch's delivery in that repository: the time the JOINED occurred.
//     Whatever occurred then or later is news to it, found by its lookup, by
//     its look-back or delivered late. What occurred before stays old news.
//   - The outcome a wait closes on moves that time on, so a JOINED delivered
//     again, or after its outcome, wakes nobody a second time. A refold its
//     lookup finds does too: the outcome before it no longer holds.
//   - Only qits-release's own times are compared with each other here.

// branchJoin is an add of a branch in one repository, and when it occurred.
type branchJoin struct {
	repository string
	at         time.Time
}

// account records, with the wait's row, the join it answers for; none for nil.
func account(ctx context.Context, q *store.Queries, waitID uuid.UUID, join *branchJoin) error {
	if join == nil || javaBlank(join.repository) {
		return nil
	}
	return q.AccountWaitDelivery(ctx, store.AccountWaitDeliveryParams{WaitID: waitID, Repository: join.repository,
		AccountedAt: micros(join.at)})
}

// answersForJoins tells whether a wait may answer for a join: a desk adds no
// branch.
func answersForJoins(w store.AgentWait) bool {
	return KindOf(w.SubjectKind) == apigen.WaitSubjectKindBranch.String() && !w.IsDesk()
}

// joinsOf are the times the wait accounts for its branch's delivery from, per
// repository.
func joinsOf(ctx context.Context, q *store.Queries, w store.AgentWait) (map[string]time.Time, error) {
	if !answersForJoins(w) {
		return nil, nil
	}
	rows, err := q.ListWaitDeliveries(ctx, w.ID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		out[r.Repository] = r.AccountedAt
	}
	return out, nil
}

// after tells whether something at `at` in the repository is of a join in
// joins, or later.
func after(joins map[string]time.Time, repository string, at *time.Time) bool {
	from, ok := joins[repository]
	return ok && at != nil && !micros(*at).Before(from)
}

// newsOfJoin tells whether an event from before the wait's declaration is
// news to it: the branch's, after the join the wait answers for.
func newsOfJoin(ctx context.Context, q *store.Queries, w store.AgentWait, occurredAt *time.Time, payload any) (bool, error) {
	obj, ok := payload.(map[string]any)
	if !ok {
		return false, nil
	}
	joins, err := joinsOf(ctx, q, w)
	repository, _ := text(obj, pathRepo)
	return after(joins, repository, occurredAt), err
}

// deliveryOfJoin is the newest looked-up delivery that broke after the join
// the preset wait answers for, in a step it waits for; nil when there is none.
// A delivery that went on instead (a refold) moves the wait's time on. Of a wait that names its repository's
// project or id only that one's row counts.
func deliveryOfJoin(ctx context.Context, q *store.Queries, w store.AgentWait, sel *selection.Selection, b *Branch) (*Delivery, error) {
	if b == nil || !isPreset(w) {
		return nil, nil
	}
	joins, err := joinsOf(ctx, q, w)
	if err != nil || len(joins) == 0 {
		return nil, err
	}
	targets := targetStatesOf(w.TargetStates)
	var broke *Delivery
	for _, d := range BranchRows(subjectOfWait(w), b) {
		switch {
		case !after(joins, d.Repository, d.ChangedAt) || !mayBeOf(sel, d):
		case IsStaleOutcome(apigen.WaitSubjectKindBranch.String(), d.Step) && slices.Contains(targets, d.Step):
			broke = &d // the newest: the rows are oldest first
		case d.Step == stepJoined || d.Step == stepMoved:
			if err := account(ctx, q, w.ID, &branchJoin{d.Repository, *d.ChangedAt}); err != nil {
				return nil, err
			}
		}
	}
	return broke, nil
}

// endsDelivery tells whether a branch wait closed on step has told its holder
// how the join came out.
func endsDelivery(step string) bool { return step == "LIVE" || slices.Contains(branchEarly, step) }

// accountOutcome records the outcome an event closes a branch wait on.
func accountOutcome(ctx context.Context, q *store.Queries, w store.AgentWait, sel selection.Selection, occurredAt *time.Time, payload any) error {
	obj, ok := payload.(map[string]any)
	if !ok || occurredAt == nil || !answersForJoins(w) || !endsDelivery(targetValue(sel, payload)) {
		return nil
	}
	repository, _ := text(obj, pathRepo)
	return account(ctx, q, w.ID, &branchJoin{repository, *occurredAt})
}

// accountLookup records the outcome a lookup closes a branch wait on: the
// delivery told, else of those that met the wait the newest one in that step,
// which its turn names; LIVE is every one's.
func accountLookup(ctx context.Context, q *store.Queries, w store.AgentWait, met []Delivery, told *Delivery) error {
	if !answersForJoins(w) || !endsDelivery(deref(w.SubjectState)) {
		return nil
	}
	var ended []Delivery
	for _, d := range met {
		if d.Step == *w.SubjectState && d.ChangedAt != nil {
			ended = append(ended, d)
		}
	}
	if told != nil {
		ended = []Delivery{*told}
	} else if *w.SubjectState != "LIVE" && len(ended) > 1 {
		ended = ended[len(ended)-1:]
	}
	for _, d := range ended {
		if err := account(ctx, q, w.ID, &branchJoin{d.Repository, *d.ChangedAt}); err != nil {
			return err
		}
	}
	return nil
}

// answerForJoin makes an OPEN wait that covers the joined branch answer for
// the join; false when there is none, or it closed meanwhile. A wait younger
// than the join may have taken its outcome for old news, or missed it, so it
// is looked up and looks back again.
func (s *Service) answerForJoin(ctx context.Context, w *store.AgentWait, join branchJoin) (bool, error) {
	if w == nil {
		return false, nil
	}
	open := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockWait(ctx, w.ID)
		if isNoRows(err) || (err == nil && row.State != apigen.AgentWaitStateOpen.String()) {
			return nil
		}
		if err != nil {
			return err
		}
		open, w = true, &row
		return account(ctx, q, row.ID, &join)
	})
	if err != nil || !open || !occurredBefore(&join.at, w.CreatedAt) {
		return open, err
	}
	s.log().Info("a wait declared after its branch joined answers for the join", "holder", holderOf(*w), "label", w.Label,
		"repository", join.repository, "wait", w.ID)
	s.resolveSubject(ctx, w.ID, askedAfter(w.SubjectResolvedAt))
	if s.isOpen(ctx, w.ID) {
		sel, _ := storedSelection(w.Selection)
		s.catchUp(ctx, w.ID, sel, micros(s.now()), &join)
	}
	return true, nil
}
