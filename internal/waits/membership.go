package waits

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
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
//   - It is declared once: not while the holder already has an OPEN BRANCH
//     wait on the branch in that repository or in every repository, whether
//     declared by hand or here.
//   - A project agent's is cancelled when its item is DROPPED; a workspace
//     agent's ends with its agent, which leaves ACTIVE when its item drops.

// The outcome steps a membership wait closes on, in the CLI's order.
var membershipSteps = []string{"LIVE", "FAILED", "CONFLICTED", "WITHDRAWN"}

// membershipFresh is how old a JOINED may be and still declare: a replayed or
// late delivery of an old add would declare a wait on news long past.
const membershipFresh = time.Hour

// projectAgentPrefix starts a project agent's token subject, as qits-projects'
// EntitiesPrincipal.PROJECT_AGENT_SUBJECT_PREFIX.
const projectAgentPrefix = "tok-project-agent-"

// itemOfBranch reads the work item a branch is worked for: ticket/<id> or
// epic/<id>, optionally followed by -<name> (a second branch of the item).
var itemOfBranch = regexp.MustCompile(`^(?:ticket|epic)/([A-Za-z][A-Za-z0-9-]*?-[0-9]+)(?:-.*)?$`)

const (
	stepJoined  = "JOINED"
	pathAddedBy = "addedBy"
	pathRepoID  = "repoId"
	pathBranch  = "branch"
	statDropped = "DROPPED"
)

// derives tells whether the listener must take an event even when no OPEN
// wait names it: an add may declare a wait, and a dropped item ends some.
func derives(name string) bool {
	return name == BranchDeliveryChanged || name == EntityTransitioned || name == ReleaseRequestThreadCommented
}

// derive is what an event does to membership waits. Only a failure worth
// another delivery is returned: a lookup or a write that may work next time.
func (s *Service) derive(ctx context.Context, name string, occurredAt *time.Time, payload string) error {
	obj, ok := selection.ParsePayload(payload).(map[string]any)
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
		repoID, _ := text(obj, pathRepoID)
		if javaBlank(addedBy) || javaBlank(branch) || javaBlank(repository) {
			return nil
		}
		return s.declareMembership(ctx, javaTrim(addedBy), branch, repository, repoID)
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
			id, _ := text(eo, "entityId")
			if workID, err := uuid.Parse(id); err == nil {
				if err := s.endMembershipOfItem(ctx, workID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// MembershipDeclaration is the wait an add declares: `qits wait branch
// <branch> --repository <repository> --until live`, narrowed to the
// repository's id when the event names it, with the platform's longest
// timeout.
func MembershipDeclaration(branch, repository, repoID string) Declaration {
	var groups [][]selection.Condition
	for _, step := range membershipSteps {
		g := []selection.Condition{
			{Path: pathBranch, Op: selection.Exact, Value: branch},
			{Path: pathRepo, Op: selection.Exact, Value: repository},
		}
		if repoID != "" {
			g = append(g, selection.Condition{Path: pathRepoID, Op: selection.Exact, Value: repoID})
		}
		groups = append(groups, append(g, selection.Condition{Path: pathStep, Op: selection.Exact, Value: step}))
	}
	timeout := fromDuration(MaxTimeout)
	return Declaration{Label: ptr("branch " + branch + " live in " + repository),
		Selection: &selection.Selection{Event: BranchDeliveryChanged, When: groups}, Timeout: &timeout}
}

// covers tells whether one of the waits already waits on the branch in the
// repository: an OPEN BRANCH wait on it there, or in every repository.
func covers(open []store.AgentWait, branch, repository string) bool {
	return slices.ContainsFunc(open, func(w store.AgentWait) bool {
		if w.State != store.WaitOpen || KindOf(w.SubjectKind) != KindBranch || deref(w.SubjectRef) != branch {
			return false
		}
		sel, _ := storedSelection(w.Selection)
		if sel == nil {
			return false
		}
		repo := ParseSubject(sel).Repository
		return repo == "" || repo == repository
	})
}

// declareMembership declares the membership wait for whoever added the
// branch: the ACTIVE agent whose own credential it is, or a project agent for
// the item the branch names. Anybody else (a person, a service) holds none.
func (s *Service) declareMembership(ctx context.Context, addedBy, branch, repository, repoID string) error {
	d := MembershipDeclaration(branch, repository, repoID)
	agent, err := s.q.FindActiveAgentByTokenSubject(ctx, addedBy)
	switch {
	case err == nil:
		open, err := s.q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: agent.ID, State: ptr(store.WaitOpen)})
		if err != nil {
			return err
		}
		if covers(open, branch, repository) {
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
	workID, err1 := uuid.Parse(item.ID)
	projectID, err2 := uuid.Parse(item.ProjectID)
	if err1 != nil || err2 != nil || item.QualifiedID == "" {
		return nil
	}
	open, err := s.q.ListWaitsOfProjectAgent(ctx, store.ListWaitsOfProjectAgentParams{Subject: addedBy,
		ProjectID: projectID, WorkID: &workID, State: ptr(store.WaitOpen)})
	if err != nil {
		return err
	}
	if covers(open, branch, repository) {
		return nil
	}
	_, err = s.CreateForProjectAgent(ctx, addedBy, projectID, workID, item.QualifiedID, d)
	return s.declared(err, addedBy, branch, repository)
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
func (s *Service) endMembershipOfItem(ctx context.Context, workID uuid.UUID) error {
	var closed []store.AgentWait
	err := s.tx(ctx, func(q *store.Queries) error {
		open, err := q.ListOpenProjectAgentWaitsOnItem(ctx, workID)
		if err != nil {
			return err
		}
		for _, o := range open {
			if KindOf(o.SubjectKind) != KindBranch && o.ExpiresAt != nil {
				continue
			}
			w, err := q.LockWait(ctx, o.ID)
			if err != nil {
				return err
			}
			if w.State != store.WaitOpen {
				continue
			}
			s.closeRecorded(&w, store.WaitCancelled, nil, nil)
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
		s.log().Info("a dropped item's branch wait was cancelled", "work", workID, "wait", w.ID)
		s.announceClosed(ctx, projectAgentClosedEvent(w), w.ID)
	}
	s.relayItem(ctx, workID, CauseCancelled)
	return nil
}
