package agents

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// Branch-delivery notices (qits-4036; Java BranchDeliveryNotices, qits-1722
// and qits-1725). qits-release-service publishes BranchDeliveryChanged when
// a tracked branch takes a step in a release request. The ACTIVE agent that
// owns the branch is told, as a turn, of the steps that need it:
//
//   - FAILED with failure CI or AUTOMATION: `fyi: your <branch> failed its
//     build in <request>`. A RELEASE, PUBLISH or DEPLOYMENT failure is no
//     build of the branch's and is not said, as Java did not say it.
//   - FAILED with failure FOLD, to the branch the fold found missing only:
//     `fyi: your <branch> is missing on the git host; <request> cannot fold`.
//   - CONFLICTED: `fyi: your <branch> conflicts in <request>`. The event
//     names no conflict paths, so they are not said; read them with `qits
//     release-request steps`.
//   - MOVED: `fyi: your <branch> moved from <previous request> to <request>`.
//
// The owner is read by the git refs the agent may push (gitRefsFor): the
// ACTIVE agent whose wrapper branch is the branch, or whose `<wrapper>-` the
// branch starts with, the longest wrapper branch winning, in a repository of
// the event's project. A branch no agent may push but named for a work item
// (external/<id>[-…], a person's push) is the item's ACTIVE agent's, as
// qits-projects' desk counts it. None is nobody told.
//
// Each notice is given once: branch_delivery_notice is claimed under the
// notice's keys (the step, the request, the fold and the branch, not the
// event's id) in the transaction that appends the turn, so a redelivered or
// replayed event, or the same step announced again, tells nobody twice. As
// every platform turn, it never wakes a STOPPED agent.

// DeliveryNoticesID is the branch-delivery notice listener's consumer id:
// storage, never change it.
const DeliveryNoticesID = "qits-workspaces-goservice.BranchDeliveryNotices"

// NameBranchDeliveryChanged is the event the branch-delivery notices read.
const NameBranchDeliveryChanged = "BranchDeliveryChanged"

// deliveryNoticeFresh is how old a step may be and still be said: news a day
// late is noise (Java BranchDeliveryNotices.TOO_OLD).
const deliveryNoticeFresh = 24 * time.Hour

// The delivery steps and failures the notices say.
const (
	stepFailed     = "FAILED"
	stepConflicted = "CONFLICTED"
	stepMoved      = "MOVED"
	failureCI      = "CI"
	failureAuto    = "AUTOMATION"
	failureFold    = "FOLD"
)

// BranchDeliveryChanged is the part of qits-release-service's
// BranchDeliveryChanged the notices read.
type BranchDeliveryChanged struct {
	ProjectID           string  `json:"projectId"`
	ProjectSlug         string  `json:"projectSlug"`
	RepoID              string  `json:"repoId"`
	Repository          string  `json:"repository"`
	Branch              string  `json:"branch"`
	RequestID           string  `json:"requestId"`
	QualifiedID         string  `json:"qualifiedId"`
	FoldSha             *string `json:"foldSha"`
	FoldAttempt         *string `json:"foldAttempt"`
	Step                string  `json:"step"`
	PreviousRequestID   *string `json:"previousRequestId"`
	PreviousQualifiedID *string `json:"previousQualifiedId"`
	Failure             *string `json:"failure"`
}

// FailedText is `fyi: your <branch> failed its build in <request>`.
func FailedText(branch, request string) string {
	return "fyi: your " + branch + " failed its build in " + request
}

// MissingText is `fyi: your <branch> is missing on the git host; <request>
// cannot fold`.
func MissingText(branch, request string) string {
	return "fyi: your " + branch + " is missing on the git host; " + request + " cannot fold"
}

// ConflictedText is `fyi: your <branch> conflicts in <request>`.
func ConflictedText(branch, request string) string {
	return "fyi: your " + branch + " conflicts in " + request
}

// MovedText is `fyi: your <branch> moved from <previous> to <request>`.
func MovedText(branch, previous, request string) string {
	return "fyi: your " + branch + " moved from " + previous + " to " + request
}

// DeliveryNotice is the notice a step owes the branch's agent, under the keys
// that say it once; ok = false for a step that owes none.
//
// The first key names the requests by their qualified ids (qits-4928). Such an
// id is one request's of one repository, whose rename does not change it, so the
// key names no repository. The second is the key of the versions before, while
// the event has the ids for it: they claimed it alone, and look for it alone.
// A notice is given when neither was claimed.
func DeliveryNotice(e BranchDeliveryChanged) (keys []string, text string, ok bool) {
	branch, request := trimSpace(e.Branch), trimSpace(e.QualifiedID)
	if branch == "" || request == "" {
		return nil, "", false
	}
	named := func(step, fold string) []string {
		keys := []string{step + ":" + request + ":" + fold + ":" + branch}
		if trimSpace(e.RequestID) != "" {
			keys = append(keys, step+":"+e.RequestID+":"+fold+":"+e.RepoID+":"+branch)
		}
		return keys
	}
	switch e.Step {
	case stepFailed:
		switch deref(e.Failure) {
		case failureCI, failureAuto:
			if deref(e.FoldSha) == "" {
				return nil, "", false
			}
			return named("FAILED", deref(e.FoldSha)), FailedText(branch, request), true
		case failureFold:
			// qits-release-service's attempt is "missing:<detail>", the detail
			// naming the missing branch: "… <branch> is not in the githost. …".
			attempt := deref(e.FoldAttempt)
			if !strings.HasPrefix(attempt, "missing:") || !strings.Contains(attempt, " "+branch+" is not in the githost") {
				return nil, "", false
			}
			return named("FAILED", attempt), MissingText(branch, request), true
		}
	case stepConflicted:
		if deref(e.FoldAttempt) == "" {
			return nil, "", false
		}
		return named("CONFLICTED", deref(e.FoldAttempt)), ConflictedText(branch, request), true
	case stepMoved:
		from, previous := trimSpace(deref(e.PreviousRequestID)), trimSpace(deref(e.PreviousQualifiedID))
		if previous == "" || previous == request {
			return nil, "", false
		}
		keys = []string{"MOVED:" + branch + ":" + previous + ":" + request}
		if from != "" && trimSpace(e.RequestID) != "" {
			keys = append(keys, "MOVED:"+e.RepoID+":"+branch+":"+from+":"+e.RequestID)
		}
		return keys, MovedText(branch, previous, request), true
	}
	return nil, "", false
}

// noticedStep tells whether a frame is a step a notice may be owed for, so
// only those are claimed and stored.
func noticedStep(f eventstream.Frame) bool {
	var e struct {
		Step string `json:"step"`
	}
	if json.Unmarshal([]byte(f.Payload), &e) != nil {
		return true // Handle settles it.
	}
	return e.Step == stepFailed || e.Step == stepConflicted || e.Step == stepMoved
}

func (s *Service) deliveryListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: DeliveryNoticesID,
		Names:      []string{NameBranchDeliveryChanged},
		Selects:    noticedStep,
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e BranchDeliveryChanged
			if err := f.Decode(&e); err != nil {
				// A payload that does not bind is settled, not retried.
				s.log().Debug("a BranchDeliveryChanged did not bind; ignored", "event", f.ID, "error", err)
				return nil
			}
			return s.OnBranchDeliveryChanged(ctx, f.ID, e, f.OccurredAt)
		},
	}
}

// OnBranchDeliveryChanged tells the branch's ACTIVE agent of the step, once.
// A lookup or a write that failed is returned, so the event is delivered
// again; what was told already is not told again.
func (s *Service) OnBranchDeliveryChanged(ctx context.Context, eventID string, e BranchDeliveryChanged, occurredAt time.Time) error {
	keys, text, ok := DeliveryNotice(e)
	if !ok {
		return nil
	}
	if !occurredAt.IsZero() && s.now().Sub(occurredAt) > deliveryNoticeFresh {
		return nil
	}
	owner, found, err := s.branchOwner(ctx, trimSpace(e.Branch), projectRefOf(e.ProjectID, e.ProjectSlug))
	if err != nil || !found {
		if err == nil {
			s.log().Debug("no ACTIVE agent owns the branch; nobody was told of its step", "branch", e.Branch,
				"step", e.Step, "request", e.QualifiedID)
		}
		return err
	}
	return s.deliverBranchNotice(ctx, owner, keys, eventID, text, func(a store.AgentWorktree) bool { return a.State == apigen.AgentStateActive.String() })
}

// branchOwner is the ACTIVE agent that may push the branch, in a repository
// of the project: the longest wrapper branch that claims it.
func (s *Service) branchOwner(ctx context.Context, branch string, project projectRef) (uuid.UUID, bool, error) {
	if branch == "" {
		return uuid.Nil, false, nil
	}
	candidates, err := s.q.ListActiveAgentsOwningBranch(ctx, branch)
	if err != nil {
		return uuid.Nil, false, err
	}
	if len(candidates) > 0 {
		if project, err = s.project(ctx, project.id, project.slug); err != nil {
			return uuid.Nil, false, err
		}
	}
	for _, a := range candidates {
		if !project.isZero() && s.Repositories != nil {
			of, err := s.isRepositoryOf(ctx, a.Repository().Key(), project)
			if err != nil {
				return uuid.Nil, false, err
			}
			if !of {
				continue
			}
		}
		return a.ID, true, nil
	}
	return s.itemOwner(ctx, branch, project)
}

// workBranch is a branch named for a work item, as qits-projects' desk reads
// one: ticket/, epic/ or external/, the item's qualified id, then optionally
// "-<anything>".
var workBranch = regexp.MustCompile(`^(?:ticket|epic|external)/([A-Za-z][A-Za-z0-9-]*?-[0-9]+)(?:-.+)?$`)

// itemOwner is the ACTIVE agent of the work item a branch no agent may push
// is named for (an external/ branch a person pushed for the item): the
// agent qits-projects' desk counts as owning the failure, so it does not
// tell the desk either.
func (s *Service) itemOwner(ctx context.Context, branch string, project projectRef) (uuid.UUID, bool, error) {
	m := workBranch.FindStringSubmatch(branch)
	if m == nil {
		return uuid.Nil, false, nil
	}
	item, err := s.eventRef(ctx, "", m[1])
	if err != nil || item.IsZero() {
		return uuid.Nil, false, err
	}
	of, err := s.isOfProject(ctx, item, project)
	if err != nil {
		return uuid.Nil, false, err
	}
	if of {
		a, err := s.q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(item))
		if err == nil {
			return a.ID, true, nil
		}
		if !isNoRows(err) {
			return uuid.Nil, false, err
		}
	}
	if !project.isZero() {
		claims, err := s.q.ListOpenStandingClaimsByEntityInProject(ctx, store.ListOpenStandingClaimsByEntityInProjectParams{
			QualifiedID: item.QualifiedID, EntityID: item.WorkID, ProjectSlug: project.slug, ProjectID: project.id})
		if err != nil {
			return uuid.Nil, false, err
		}
		if len(claims) > 0 {
			return claims[0].AgentID, true, nil
		}
	}
	return uuid.Nil, false, nil
}

// isOfProject tells whether the item, which has a qualified id, is one of the project; every item is of
// none. The slug is the first part of the qualified id. Only when this service does not know the
// project's is qits-projects asked, for the item's project.
func (s *Service) isOfProject(ctx context.Context, item workids.Ref, project projectRef) (bool, error) {
	if project.isZero() {
		return true, nil
	}
	p, err := s.project(ctx, project.id, project.slug)
	if err != nil {
		return false, err
	}
	if p.slug != "" {
		return item.QualifiedID[:strings.LastIndexByte(item.QualifiedID, '-')] == p.slug, nil
	}
	if s.Projects == nil {
		return false, nil
	}
	w, found, err := s.Projects.WorkItem(ctx, item.QualifiedID)
	return found && strings.EqualFold(w.ProjectID, p.id), err
}

// deliverBranchNotice appends the turn to the pending_text of an agent that
// may takes, once per notice: the claims and the append commit together. Every
// key is claimed, so each version finds the one it looks for.
func (s *Service) deliverBranchNotice(ctx context.Context, id uuid.UUID, keys []string, eventID, text string, may func(store.AgentWorktree) bool) error {
	var a store.AgentWorktree
	said := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || !may(row) {
			return err
		}
		first := true
		for _, key := range keys {
			n, err := q.ClaimBranchDeliveryNotice(ctx, store.ClaimBranchDeliveryNoticeParams{NoticeKey: key, AgentID: id,
				EventID: eventID, NoticedAt: s.now()})
			if err != nil {
				return err
			}
			first = first && n > 0
		}
		if !first {
			return nil
		}
		s.appendTurn(&row, text, false)
		a, said = row, true
		return update(ctx, q, row)
	})
	if err != nil || !said {
		return err
	}
	s.log().Info("an agent was told of its branch", "agent", id, "notice", keys[0])
	if a.RunState != apigen.AgentRunStateStopped.String() {
		s.bringUp(ctx, a)
		s.Kick()
	}
	return nil
}
