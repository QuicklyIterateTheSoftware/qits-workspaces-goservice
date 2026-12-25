package waits

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// A join notice (qits-3651): a preset wait whose release request another
// branch joins tells its holder so, once, and stays OPEN. It is a notice, not
// a close: the membership wait (qits-3636) still ends on its branch's outcome.
//
//   - "Joins" is an add: a BranchDeliveryChanged JOINED that names who added
//     the branch (addedBy). A refold's JOINED names nobody and a MOVED is the
//     request's own branches handed on, so neither is a join.
//   - The waits told are the OPEN preset waits whose request it is: a release
//     request wait on that request (its qualified id or uuid), and a branch
//     wait whose branch qits-projects has in that request in the joined
//     branch's repository (its branch lookup). A branch wait narrowed to
//     another repository is never in it, and is not looked up.
//   - Never told: the wait's own branch, a branch its holder added itself, an
//     add from before the wait, a desk (it waits on outcomes only).
//   - Once per wait and joined branch (wait_notice), however often it refolds,
//     leaves or comes back, and however often the event is delivered.
//   - A workspace agent hears it as a turn appended to its pending_text in the
//     claiming transaction; a project agent through ProjectAgentWaitNotice
//     and direct standing-agent delivery in qits-workspaces (qits-4213).

// The notice events.
const (
	NameProjectAgentWaitNotice = "ProjectAgentWaitNotice"
	// NoticeJoined is the one kind of notice: another branch joined the
	// wait's request.
	NoticeJoined = "JOINED"
)

// projectAgentWaitNotice is a project agent's notice on an OPEN wait
// (qits-3651, folded into qits-workspaces by qits-4213).
type projectAgentWaitNotice struct {
	WaitID                    string  `json:"waitId"`
	ProjectID                 string  `json:"projectId"`
	ProjectSlug               string  `json:"projectSlug,omitempty"`
	AgentSubject              string  `json:"agentSubject"`
	WorkID                    string  `json:"workId"`
	WorkQualifiedID           *string `json:"workQualifiedId,omitempty"`
	Label                     string  `json:"label"`
	Kind                      string  `json:"kind"`
	Branch                    string  `json:"branch"`
	Repository                string  `json:"repository"`
	ReleaseRequestID          string  `json:"releaseRequestId,omitempty"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId,omitempty"`
	MatchedEventID            string  `json:"matchedEventId"`
}

// joined is an add's JOINED, as a join notice reads it.
type joined struct {
	eventID, branch, repository, requestID, qualifiedID, addedBy string
}

// request is how a notice names the request: its qualified id, else its uuid.
func (j joined) request() string {
	if j.qualifiedID != "" {
		return j.qualifiedID
	}
	return j.requestID
}

// joinedTurn is a workspace agent's notice.
func joinedTurn(called string, j joined) string {
	return `Your wait ` + called + ` is still open: ` + bounded(j.branch, maxValueShown) + " joined " +
		bounded(j.request(), maxValueShown) + "."
}

// readJoined reads an add's JOINED; false for anything else.
func readJoined(eventID string, obj map[string]any) (joined, bool) {
	if step, _ := text(obj, pathStep); step != stepJoined {
		return joined{}, false
	}
	j := joined{eventID: eventID}
	j.addedBy, _ = text(obj, pathAddedBy)
	j.branch, _ = text(obj, pathBranch)
	j.repository, _ = text(obj, pathRepo)
	j.requestID, _ = text(obj, "requestId")
	j.qualifiedID, _ = text(obj, "qualifiedId")
	j.addedBy, j.requestID, j.qualifiedID = javaTrim(j.addedBy), javaTrim(j.requestID), javaTrim(j.qualifiedID)
	if j.addedBy == "" || javaBlank(j.branch) || javaBlank(j.repository) || (j.requestID == "" && j.qualifiedID == "") {
		return joined{}, false
	}
	return j, true
}

// sameRequest tells whether ref names the request the add joined.
func (j joined) sameRequest(ref string) bool {
	ref = javaTrim(ref)
	return ref != "" && ((j.qualifiedID != "" && strings.EqualFold(ref, j.qualifiedID)) ||
		(j.requestID != "" && strings.EqualFold(ref, j.requestID)))
}

// announceJoin tells the holders of the OPEN preset waits on the request the
// add joined. Only a lookup or a write that may work next time is returned;
// the claims make another delivery tell nobody twice.
func (s *Service) announceJoin(ctx context.Context, j joined, occurredAt *time.Time) error {
	open, err := s.q.ListOpenPresetWaits(ctx)
	if err != nil {
		return err
	}
	lookups := map[string]*Resolved{}
	var errs []error
	for _, w := range open {
		if w.IsDesk() || occurredBefore(occurredAt, w.CreatedAt) {
			continue
		}
		if w.WaiterSubject != nil && *w.WaiterSubject == j.addedBy {
			continue
		}
		in, err := s.inRequest(ctx, w, j, lookups)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if in {
			errs = append(errs, s.notifyJoined(ctx, w.ID, j))
		}
	}
	return errors.Join(errs...)
}

// inRequest tells whether the wait waits on the request the add joined, or on
// a branch other than the joined one that is in it.
func (s *Service) inRequest(ctx context.Context, w store.AgentWait, j joined, lookups map[string]*Resolved) (bool, error) {
	switch KindOf(w.SubjectKind) {
	case apigen.WaitSubjectKindReleaseRequest.String():
		return j.sameRequest(deref(w.SubjectRef)) || j.sameRequest(deref(w.SubjectID)) ||
			j.sameRequest(deref(w.SubjectQualifiedID)), nil
	case apigen.WaitSubjectKindBranch.String():
	default:
		return false, nil
	}
	branch := deref(w.SubjectRef)
	subject := subjectOfWait(w)
	if branch == "" || branch == j.branch || subject == nil ||
		(subject.Repository != "" && subject.Repository != j.repository) || s.Resolver == nil {
		return false, nil
	}
	found, looked := lookups[branch]
	if !looked {
		r, err := s.Resolver.Resolve(ctx, apigen.WaitSubjectKindBranch.String(), branch)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
		found, lookups[branch] = r, r
	}
	if found == nil || found.Branch == nil {
		return false, nil
	}
	for _, d := range BranchRows(subject, found.Branch) { // none of another project than the wait names
		if d.Repository == j.repository && d.Step != "WITHDRAWN" && j.sameRequest(d.QualifiedID) {
			return true, nil
		}
	}
	return false, nil
}

// notifyJoined claims the wait's notice of the joined branch and tells its
// holder, if the wait is still OPEN and was not told of it before.
func (s *Service) notifyJoined(ctx context.Context, waitID uuid.UUID, j joined) error {
	eventID := uuid.New()
	at := s.now()
	var told *store.AgentWait
	kick := false
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWait(ctx, waitID)
		if isNoRows(err) || (err == nil && w.State != apigen.AgentWaitStateOpen.String()) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := q.ClaimWaitNotice(ctx, store.ClaimWaitNoticeParams{WaitID: w.ID, Repository: j.repository,
			Branch: j.branch, EventID: eventID, NoticedAt: at})
		if err != nil || n == 0 {
			return err
		}
		switch {
		case w.ProjectAgentSubject != nil:
			told = &w
			a, err := s.wakeStandingBySubject(ctx, q, *w.ProjectAgentSubject, projectAgentJoinedTurn(w, j), &eventID)
			if err != nil {
				return err
			}
			if a != nil {
				kick = true
			}
		case w.AgentID != nil:
			a, err := s.wake(ctx, q, *w.AgentID, joinedTurn(calledBy(w), j))
			if err != nil {
				return err
			}
			kick = a != nil
		}
		s.log().Info("a wait's holder was told a branch joined its request", "holder", holderOf(w), "label", w.Label,
			"branch", j.branch, "request", j.request(), "event", j.eventID)
		return nil
	})
	if err != nil {
		return err
	}
	if told != nil {
		s.publish(ctx, projectAgentNoticeEvent(*told, eventID, at, j))
	}
	if kick && s.Agents != nil {
		s.Agents.Kick()
	}
	return nil
}

// projectAgentNoticeEvent is the ProjectAgentWaitNotice of a joined branch.
func projectAgentNoticeEvent(w store.AgentWait, id uuid.UUID, at time.Time, j joined) eventstream.Event {
	return eventstream.Event{ID: id.String(), Name: NameProjectAgentWaitNotice, OccurredAt: at,
		Payload: projectAgentWaitNotice{WaitID: w.ID.String(), ProjectID: w.HolderProject(),
			AgentSubject: deref(w.ProjectAgentSubject), WorkID: idOrNone(w.WorkID), WorkQualifiedID: w.WorkQualifiedID,
			Label: w.Label, Kind: NoticeJoined, Branch: j.branch, Repository: j.repository,
			ReleaseRequestID: j.requestID, ReleaseRequestQualifiedID: j.qualifiedID, MatchedEventID: j.eventID}}
}
