package waits

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// A branch's membership wait (qits-3636): an agent that puts its branch on a
// release request holds a wait on that branch's outcome without declaring
// one. qits-projects names who added the branch on the add's JOINED
// (BranchDeliveryChanged addedBy), and the listener declares, for that
// principal, exactly what `qits wait branch <branch> --repository <repo>
// --until live` declares: one BRANCH wait like any other, in the same table,
// listing, relay and notification path.
//
//   - It names no request, so a move or the hand-on after a failed release
//     (MOVED) leaves it open and pointing at the branch wherever it is.
//   - It closes on LIVE, which qits-projects writes at FINALIZED: after the
//     deployment for a deployable, at the release for anything else; and
//     early on FAILED (a red build, release, publish or deployment),
//     CONFLICTED and WITHDRAWN.
//   - It names the repository as the JOINED does, by name and project's slug
//     (qits-4928), and by its id only when qits-release knew no slug. A name
//     alone may be another project's too, so with neither none is declared.
//     The versions before stored the id always; their waits match by it. A
//     rename is followed (renames.go).
//   - It is declared once: not while the holder already has an OPEN BRANCH
//     wait on the branch in that repository or in every repository, whether
//     declared by hand or here. That wait then answers for the join.
//   - What occurred after the JOINED is news to the wait that answers for it,
//     however late either is handled (qits-5060, joinoutcome.go).
//   - A project agent's is cancelled when its item is DROPPED; a workspace
//     agent's ends with its agent, which leaves ACTIVE when its item drops.

// membershipFresh is how old a JOINED may be and still declare: a replayed or
// late delivery of an old add would declare a wait on news long past.
const membershipFresh = time.Hour

// projectAgentPrefix starts a project agent's token subject, as qits-projects'
// EntitiesPrincipal.PROJECT_AGENT_SUBJECT_PREFIX.
const projectAgentPrefix = "tok-project-agent-"

// itemOfBranch reads the work item a branch is worked for: ticket/<id> or
// epic/<id>, optionally followed by -<name> (a second branch of the item).
var itemOfBranch = regexp.MustCompile(`^(?:ticket|epic)/([A-Za-z][A-Za-z0-9-]*?-[0-9]+)(?:-.*)?$`)

// itemNamedBy is that item, "" for any other branch.
func itemNamedBy(branch string) string {
	if m := itemOfBranch.FindStringSubmatch(javaTrim(branch)); m != nil {
		return m[1]
	}
	return ""
}

const (
	stepJoined      = "JOINED"
	stepMoved       = "MOVED"
	pathAddedBy     = "addedBy"
	pathRepoID      = "repoId"
	pathProjectSlug = "projectSlug"
	pathBranch      = "branch"
	statDropped     = "DROPPED"
)

// derives tells whether the listener must take an event even when no OPEN
// wait names it: an add may declare a wait, a dropped item ends some, and a
// renamed repository is renamed in some.
func derives(name string) bool {
	return name == BranchDeliveryChanged || name == EntityTransitioned || name == ReleaseRequestThreadCommented ||
		name == RepositoryRenamed
}

// derive is what an event does to membership waits. Only a failure worth
// another delivery is returned: a lookup or a write that may work next time.
func (s *Service) derive(ctx context.Context, eventID, name string, occurredAt *time.Time, payload string) error {
	event, err := s.itemEventOf(ctx, name, selection.ParsePayload(payload))
	if err != nil {
		return err
	}
	obj, ok := event.technical.(map[string]any)
	if !ok {
		return nil
	}
	switch name {
	case BranchDeliveryChanged:
		if step, _ := text(obj, pathStep); step != stepJoined {
			return nil
		}
		if occurredAt != nil && s.now().Sub(*occurredAt) > membershipFresh {
			return nil
		}
		addedBy, _ := text(obj, pathAddedBy)
		branch, _ := text(obj, pathBranch)
		repository, _ := text(obj, pathRepo)
		projectSlug, _ := text(obj, pathProjectSlug)
		repoID, _ := text(obj, pathRepoID)
		if javaBlank(addedBy) || javaBlank(branch) || javaBlank(repository) {
			return nil
		}
		join := branchJoin{repository: repository, at: micros(s.now())}
		if occurredAt != nil {
			join.at = micros(*occurredAt)
		}
		of := Delivery{Repository: repository, ProjectSlug: javaTrim(projectSlug), repoID: javaTrim(repoID)}
		err := s.declareMembership(ctx, javaTrim(addedBy), branch, of, join)
		// The other waits on the request this add joined hear of it (qits-3651).
		if j, ok := readJoined(eventID, obj); ok {
			err = errors.Join(err, s.announceJoin(ctx, j, occurredAt))
		}
		return err
	case RepositoryRenamed:
		return s.followRename(ctx, obj, occurredAt)
	case ReleaseRequestThreadCommented:
		if occurredAt != nil && s.now().Sub(*occurredAt) > membershipFresh {
			return nil
		}
		return s.declareThreadWait(ctx, obj)
	case EntityTransitioned:
		entities, _ := obj["entities"].([]any)
		for _, e := range entities {
			eo, ok := e.(map[string]any)
			if !ok {
				continue
			}
			if st, _ := text(eo, "status"); st != statDropped {
				continue
			}
			id, _ := text(eo, pathEntityID)
			qualified, _ := text(eo, pathQualifiedID)
			item, err := s.workIDs.Ref(ctx, id, qualified)
			if err != nil {
				return err
			}
			if item.QualifiedID != "" || uuidPtr(item.WorkID) != nil {
				if err := s.endMembershipOfItem(ctx, item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// MembershipDeclaration is the wait an add declares: the create door's branch
// preset (`qits wait branch <branch> --repository <repository> --until
// live`), narrowed to the repository's project, or to its id when the event
// names no project, with the platform's longest timeout.
func MembershipDeclaration(branch, repository, projectSlug, repoID string) (Declaration, error) {
	d, err := BranchDeclaration(BranchPreset{Branch: branch, Repository: repository, ProjectSlug: projectSlug, RepoID: repoID, Until: UntilLive})
	if err != nil {
		return d, err
	}
	timeout := fromDuration(MaxTimeout)
	d.Timeout = &timeout
	return d, nil
}

// covering is the one of the waits, newest first, that already waits on the
// branch in the repository of: an OPEN BRANCH wait on it there, or in every
// repository; nil when none does. One of another project's repository of the
// same name does not. Of several it is the oldest, which hears of
// the join's outcome first.
func covering(open []store.AgentWait, branch string, of Delivery) *store.AgentWait {
	for _, w := range slices.Backward(open) {
		if w.State != apigen.AgentWaitStateOpen.String() || KindOf(w.SubjectKind) != apigen.WaitSubjectKindBranch.String() || deref(w.SubjectRef) != branch {
			continue
		}
		sel, _ := storedSelection(w.Selection)
		if mayBeOf(sel, of) && slices.ContainsFunc(BranchScopes(sel), func(s Subject) bool { return s.Repository == "" || s.Repository == of.Repository }) {
			return &w
		}
	}
	return nil
}

// declareMembership declares the membership wait for whoever added the
// branch: the ACTIVE agent whose own credential it is, or a project agent for
// the item the branch names. Anybody else (a person, a service) holds none.
// A join a wait of theirs accounts for already, open or closed, declares
// nothing: its JOINED came twice, or after its outcome was told.
func (s *Service) declareMembership(ctx context.Context, addedBy, branch string, of Delivery, join branchJoin) error {
	repository := join.repository
	accounted, err := s.q.HolderAccountsForDelivery(ctx, store.HolderAccountsForDeliveryParams{Holder: addedBy,
		Branch: branch, Repository: repository, At: join.at})
	if err != nil || accounted {
		return err
	}
	d, err := MembershipDeclaration(branch, repository, of.ProjectSlug, of.repoID)
	if err != nil {
		// A name the preset refuses (too long, a branch the ledger never follows) will not change.
		return s.declared(err, addedBy, branch, repository)
	}
	d.join = &join
	agent, err := s.q.FindActiveAgentByTokenSubject(ctx, addedBy)
	switch {
	case err == nil:
		open, err := s.q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: agent.ID, State: ptr(apigen.AgentWaitStateOpen.String())})
		if err != nil {
			return err
		}
		if done, err := s.answerForJoin(ctx, covering(open, branch, of), join); err != nil || done {
			return err
		}
		if s.namesNoProject(of, addedBy, branch) {
			return nil
		}
		_, err = s.Create(ctx, agent.ID, d)
		return s.declared(err, addedBy, branch, repository)
	case !isNoRows(err):
		return err
	}
	if !strings.HasPrefix(addedBy, projectAgentPrefix) {
		return nil
	}
	m := itemOfBranch.FindStringSubmatch(branch)
	if m == nil || s.WorkItems == nil {
		return nil
	}
	item, found, err := s.WorkItems.FindWorkItem(ctx, m[1])
	if err != nil {
		return err
	}
	if !found || (item.Archetype != "EPIC" && item.Archetype != "TICKET") {
		return nil
	}
	workID, err1 := item.uuid()
	projectID, err2 := uuid.Parse(item.ProjectID)
	if err1 != nil || err2 != nil {
		return nil
	}
	open, err := s.ListForProjectAgent(ctx, addedBy, projectID, &workids.Ref{QualifiedID: item.QualifiedID, WorkID: item.ID}, ptr(apigen.AgentWaitStateOpen.String()))
	if err != nil {
		return err
	}
	if done, err := s.answerForJoin(ctx, covering(open, branch, of), join); err != nil || done {
		return err
	}
	if s.namesNoProject(of, addedBy, branch) {
		return nil
	}
	_, err = s.CreateForProjectAgent(ctx, addedBy, projectID, workID, item.QualifiedID, item.ProjectSlug, d)
	return s.declared(err, addedBy, branch, repository)
}

// namesNoProject tells, and logs, that the add says neither the project nor
// the id of its repository: a wait on the name alone would take another
// project's outcome for the branch's.
func (s *Service) namesNoProject(of Delivery, addedBy, branch string) bool {
	if of.ProjectSlug != "" || of.repoID != "" {
		return false
	}
	s.log().Warn("a branch's membership wait was not declared: its event names no project", "holder", addedBy, "branch", branch,
		"repository", of.Repository)
	return true
}

// declared logs a declaration a refusal stopped (a full cap, an agent that
// stopped meanwhile), which another delivery would not change; any other
// failure is returned.
func (s *Service) declared(err error, addedBy, branch, repository string) error {
	var refused *Error
	if errors.As(err, &refused) {
		s.log().Warn("a branch's membership wait was refused", "holder", addedBy, "branch", branch,
			"repository", repository, "reason", refused.Message)
		return nil
	}
	if err == nil {
		s.log().Info("a branch's membership wait was declared", "holder", addedBy, "branch", branch,
			"repository", repository)
	}
	return err
}

// endMembershipOfItem cancels the OPEN BRANCH waits project agents hold for a
// dropped item: nobody is waiting on that delivery any more. Their lifetime
// waits (a review thread's, qits-3639) go too: with no expiry, nothing else
// would end them for a holder that is gone.
func (s *Service) endMembershipOfItem(ctx context.Context, item workids.Ref) error {
	var closed []store.AgentWait
	err := s.tx(ctx, func(q *store.Queries) error {
		open, err := q.ListOpenProjectAgentWaitsOnItem(ctx,
			store.ListOpenProjectAgentWaitsOnItemParams{QualifiedID: item.QualifiedID, WorkID: uuidPtr(item.WorkID)})
		if err != nil {
			return err
		}
		for _, o := range open {
			if KindOf(o.SubjectKind) != apigen.WaitSubjectKindBranch.String() && o.ExpiresAt != nil {
				continue
			}
			w, err := q.LockWait(ctx, o.ID)
			if err != nil {
				return err
			}
			if w.State != apigen.AgentWaitStateOpen.String() {
				continue
			}
			s.closeRecorded(&w, apigen.AgentWaitStateCancelled.String(), nil, nil)
			if err := writeWait(ctx, q, w); err != nil {
				return err
			}
			closed = append(closed, w)
		}
		return nil
	})
	if err != nil || len(closed) == 0 {
		return err
	}
	s.refreshNames(ctx)
	for _, w := range closed {
		s.log().Info("a dropped item's branch wait was cancelled", "work", item, "wait", w.ID)
		s.announceClosed(ctx, projectAgentClosedEvent(w), w.ID)
	}
	s.relayItem(ctx, *closed[0].WorkQualifiedID, closed[0].Item(), CauseCancelled)
	return nil
}
