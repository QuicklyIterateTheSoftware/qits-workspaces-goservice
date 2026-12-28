package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// branchPattern is a branch git and the daemon both take.
var branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$`)

// Facts are a work item's title, status and block, as a dispatch or a mark
// states them (Java EntityFacts).
type Facts struct {
	Title, Status *string
	Blocked       bool
}

func (f Facts) normalized() Facts {
	return Facts{Title: trimmed(f.Title), Status: trimmed(f.Status), Blocked: f.Blocked}
}

// Request is a dispatch (Java AgentRequest, admin left out).
type Request struct {
	RepositoryID, WrapperBranch, WorkID string
	EntityID, TicketID, EpicID          *string
	// Harness is CLAUDE, KIMI or AGY; CLAUDE when empty.
	Harness     string
	Instruction *string
	Facts       *Facts
}

// Dispatch is a dispatch's answer.
type Dispatch = apigen.Dispatch

// Delivery is a turn's answer.
type Delivery = apigen.Delivery

// Interrupt is an interrupt's answer.
type Interrupt = apigen.Interrupt

// EntityMark is a mark's answer.
type EntityMark = apigen.EntityMark

// Resolution is resolveReleasedBranch's answer.
type Resolution = apigen.Resolution

// Dispatch creates the work item's agent, or finds it, and has it placed:
// Java AgentService.dispatch.
func (s *Service) Dispatch(ctx context.Context, r Request) (Dispatch, error) {
	workID := trimSpace(r.WorkID)
	if workID == "" {
		return Dispatch{}, badRequest("A work item is required: every agent works on one (D24).")
	}
	branch := trimSpace(r.WrapperBranch)
	if !branchPattern.MatchString(branch) {
		return Dispatch{}, badRequest("Invalid wrapper branch: " + cut(r.WrapperBranch, 200))
	}
	if r.Harness != "" && r.Harness != apigen.AgentHarnessClaude.String() && r.Harness != apigen.AgentHarnessKimi.String() && r.Harness != apigen.AgentHarnessAgy.String() {
		return Dispatch{}, badRequest("Unknown harness: " + cut(r.Harness, 40))
	}
	repo, err := s.requireRepository(ctx, r.RepositoryID)
	if err != nil {
		return Dispatch{}, err
	}
	main := defaultBranchOf(repo)
	if branch == main {
		return Dispatch{}, badRequest("'" + branch + "' is the repository's default branch; an agent never works on it.")
	}
	entityID, away, unverified := s.qualifiedID(ctx, workID, trimmed(r.EntityID))
	if _, refused := lifecycle.AsRefusal(unverified); refused {
		return Dispatch{}, unverified
	}
	work := workids.RefOf(workID, deref(entityID))
	if s.Projects != nil && unverified == nil {
		// An agent whose row has only the item's other id is the item's too.
		if both, err := s.workIDs.Refs(ctx, []workids.Ref{work}); err != nil {
			unverified = err
		} else {
			work = both[0]
		}
	}
	stored := entityID // qits-projects' answer, or nil for the background pass (qits-4935)
	if q := workids.Qualified(workID); away && q != "" {
		stored = &q // which finds the agent whichever id the next dispatch has
	}
	if found, ok, err := s.activeOrRevived(ctx, work, branch, repo.Ref()); err != nil || ok {
		if err != nil {
			return Dispatch{}, err
		}
		return s.found(ctx, found, r)
	}
	if unverified != nil {
		s.log().Warn("an agent was not created: its item's qualified id could not be checked", "work", workID, "error", unverified)
		return Dispatch{}, &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
			Message: "qits-projects could not be asked for work item " + cut(workID, 64) + "; try again shortly."}
	}
	id := uuid.Must(uuid.NewV7())
	harness := r.Harness
	if harness == "" {
		harness = apigen.AgentHarnessClaude.String()
	}
	refs, _ := json.Marshal(gitRefsFor(branch, main))
	now := s.now()
	a := store.AgentWorktree{}
	s.applyFacts(&a, r.Facts, nil, nil)
	repoProject, repoName := repo.Ref().Names()
	_, err = s.q.InsertAgent(ctx, store.InsertAgentParams{ID: id, RepositoryID: repo.ID,
		RepositoryProject: repoProject, RepositoryName: repoName, WorkID: &workID,
		EntityID: entityID, TicketID: trimmed(r.TicketID), EpicID: trimmed(r.EpicID),
		WrapperBranch: &branch, Harness: harness, PendingText: trimmed(r.Instruction), GitRefs: ptr(string(refs)),
		EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus, EntityBlocked: a.EntityBlocked,
		BlockedAt: a.BlockedAt, CreatedAt: now, QueuedAt: &now, CausationID: causation(ctx),
		WorkQualifiedID: stored})
	if err != nil {
		found, ok, again := s.activeOrRevived(ctx, work, branch, repo.Ref())
		if _, refused := lifecycle.AsRefusal(again); refused {
			return Dispatch{}, again
		}
		if again != nil || !ok {
			return Dispatch{}, err
		}
		return s.found(ctx, found, r)
	}
	s.log().Info("an agent was created", "agent", id, "work", workID, "branch", branch)
	s.relayActivity(ctx, store.AgentWorktree{ID: id, WorkID: &workID}, false, causeDispatched, nil, s.now())
	s.mintToken(ctx, id)
	s.placeQueued(ctx)
	s.Kick()
	placed, err := s.require(ctx, id)
	if err != nil {
		return Dispatch{}, err
	}
	v, err := s.view(ctx, placed)
	if err != nil {
		return Dispatch{}, err
	}
	launch := apigen.AgentLaunchScheduled.String()
	if placed.RunState == apigen.AgentRunStateQueued.String() {
		launch = apigen.AgentLaunchQueued.String()
	}
	return Dispatch{Agent: v, Fresh: true, AgentLaunch: enum.Of(apigen.ParseAgentLaunch, launch), AgentIdentity: placed.CommissionedTokenSubject}, nil
}

// qualifiedID is the qualified id qits-projects gives the work item. A
// dispatch that names another one is refused: its agent would pass as the
// other item's. One for an item qits-projects does not know is left out, and
// one that cannot be checked is an error, unless no agent can be missed by it: then it is away.
func (s *Service) qualifiedID(ctx context.Context, workID string, given *string) (qualified *string, away bool, _ error) {
	if s.Projects == nil {
		return nil, false, nil
	}
	item, found, err := s.Projects.WorkItem(ctx, workID)
	if err != nil {
		if given == nil {
			// The item may have an agent that only its qualified id finds: not a second one for it.
			if missing, unread := s.q.AreWorkIDsMissing(ctx); unread == nil && !missing {
				return nil, true, nil
			}
		}
		return nil, false, err
	}
	if !found || item.QualifiedID == "" {
		return nil, false, nil
	}
	if given != nil && !strings.EqualFold(*given, item.QualifiedID) {
		return nil, false, badRequest("Work item " + cut(workID, 64) + " is " + item.QualifiedID + ", not " + cut(*given, 200) + ".")
	}
	return &item.QualifiedID, false, nil
}

func causation(ctx context.Context) *uuid.UUID { return nil }

func (s *Service) requireRepository(ctx context.Context, id string) (lifecycle.Repository, error) {
	if s.Repositories == nil || strings.TrimSpace(id) == "" {
		return lifecycle.Repository{}, notFound("Repository not found: " + cut(id, 64))
	}
	r, found, err := s.Repositories.Find(ctx, id)
	if err != nil {
		return r, err
	}
	if !found {
		return r, notFound("Repository not found: " + cut(id, 64))
	}
	return r, nil
}

// repositoryRef is how the rows of the repository are found: also by its project and name, for a row
// without the UUID (qits-4935). One that is not there or cannot be looked up has the id alone.
func (s *Service) repositoryRef(ctx context.Context, key string) store.Repository {
	ref := store.Repository{RepositoryID: store.RepositoryID(key)}
	if s.Repositories == nil || strings.TrimSpace(key) == "" {
		return ref
	}
	r, found, err := s.Repositories.Find(ctx, key)
	if err != nil {
		s.log().Warn("a repository's name could not be read; its agents are looked for by its id alone", "repository", key, "error", err)
	}
	if err != nil || !found {
		return ref
	}
	of := r.Ref()
	of.RepositoryID = cmp.Or(of.RepositoryID, ref.RepositoryID)
	return of
}

func defaultBranchOf(r lifecycle.Repository) string {
	if strings.TrimSpace(r.MainBranch) == "" {
		return "master"
	}
	return r.MainBranch
}

// gitRefsFor are an agent's Git refs: its branch and the branches under it,
// never the default branch.
func gitRefsFor(branch, main string) []string {
	refs := []string{"refs/heads/" + branch, "refs/heads/" + branch + "-*"}
	if main == "" {
		return refs
	}
	ref := "refs/heads/" + main
	out := []string{}
	for _, e := range refs {
		if !covers(e, ref) {
			out = append(out, e)
		}
	}
	return out
}

// covers tells whether a ref entry lets a push to ref through.
func covers(entry, ref string) bool {
	if p, ok := strings.CutSuffix(entry, "*"); ok {
		return strings.HasPrefix(ref, p)
	}
	return entry == ref
}

type foundAgent struct {
	id      uuid.UUID
	revived bool
}

// activeOrRevived is the work item's ACTIVE agent, or its OBSOLETE one on the
// same branch made ACTIVE again. Both must work in repository: an ACTIVE
// agent in another repository is refused (409), an OBSOLETE one there is
// not revived. Java answers either: a caller bound to the repository's
// project would reach another project's agent through its work id.
func (s *Service) activeOrRevived(ctx context.Context, work workids.Ref, branch string, repository store.Repository) (foundAgent, bool, error) {
	workID := cmp.Or(work.WorkID, work.QualifiedID)
	active, err := s.q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(work))
	if err == nil {
		if !active.Repository().Is(repository) {
			return foundAgent{}, false, otherRepository(workID)
		}
		return foundAgent{id: active.ID}, true, nil
	}
	if !isNoRows(err) {
		return foundAgent{}, false, err
	}
	var revived *uuid.UUID
	err = s.tx(ctx, func(q *store.Queries) error {
		live, err := q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(work))
		if err != nil || len(live) == 0 {
			return err
		}
		a, found, err := lockAgent(ctx, q, live[0].ID)
		if err != nil || !found || a.State != apigen.AgentStateObsolete.String() || deref(a.WrapperBranch) != branch || !a.Repository().Is(repository) {
			return err
		}
		a.State = apigen.AgentStateActive.String()
		a.ObsoleteAt, a.CleanupPromptedAt = nil, nil
		clearConsumed(&a)
		if isDropped(a.EntityStatus) {
			a.EntityStatus = nil
		}
		revived = &a.ID
		return update(ctx, q, a)
	})
	if err != nil {
		winner, again := s.q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams(work))
		if again != nil {
			return foundAgent{}, false, err
		}
		if !winner.Repository().Is(repository) {
			return foundAgent{}, false, otherRepository(workID)
		}
		return foundAgent{id: winner.ID}, true, nil
	}
	if revived == nil {
		return foundAgent{}, false, nil
	}
	s.log().Info("an agent is ACTIVE again: dispatched again after its item closed", "agent", *revived, "work", workID, "branch", branch)
	return foundAgent{id: *revived, revived: true}, true, nil
}

func otherRepository(workID string) error {
	return conflict(CodeOtherRepository, "Work item "+cut(workID, 200)+"'s agent works in another repository; "+
		"a dispatch names the repository its agent works in.")
}

// found is a dispatch's answer for an agent that already works on the item.
func (s *Service) found(ctx context.Context, f foundAgent, r Request) (Dispatch, error) {
	instruction := trimmed(r.Instruction)
	wasStopped := false
	launch := apigen.AgentLaunchScheduled.String()
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, f.id)
		if err != nil || !found {
			return err
		}
		s.applyFacts(&a, r.Facts, nil, nil)
		if b := trimSpace(r.WrapperBranch); b != "" && b == deref(a.WrapperBranch) {
			clearConsumed(&a)
		}
		if isDropped(a.EntityStatus) {
			a.EntityStatus = nil
		}
		switch {
		case a.RunState == apigen.AgentRunStateStopped.String():
			wasStopped = true
			if instruction != nil {
				s.appendTurn(&a, *instruction, false)
			}
			a.RunState = resumeState(a)
			s.resumedAt(&a)
		case f.revived:
			if instruction != nil {
				s.appendTurn(&a, *instruction, false)
			}
		case a.RunState == apigen.AgentRunStateRunning.String() && s.isStarted(f.id):
			launch = apigen.AgentLaunchSkippedRunning.String()
			return nil
		case instruction != nil && a.PendingText == nil:
			a.PendingText = instruction
			a.NudgeCount = 0
		}
		if a.RunState == apigen.AgentRunStateQueued.String() {
			launch = apigen.AgentLaunchQueued.String()
		}
		return update(ctx, q, a)
	})
	if err != nil {
		return Dispatch{}, err
	}
	a, err := s.require(ctx, f.id)
	if err != nil {
		return Dispatch{}, err
	}
	if wasStopped {
		s.audit(a, "dispatched", "the dispatch API", apigen.AgentRunStateStopped.String(), a.RunState)
		if a.RunState == apigen.AgentRunStateQueued.String() {
			s.placeQueued(ctx)
			if a, err = s.require(ctx, f.id); err != nil {
				return Dispatch{}, err
			}
			launch = apigen.AgentLaunchScheduled.String()
			if a.RunState == apigen.AgentRunStateQueued.String() {
				launch = apigen.AgentLaunchQueued.String()
			}
		}
		s.bringUp(ctx, a)
		s.settled(ctx, a)
	} else if launch != apigen.AgentLaunchSkippedRunning.String() {
		s.bringUp(ctx, a)
	}
	s.Kick()
	v, err := s.view(ctx, a)
	if err != nil {
		return Dispatch{}, err
	}
	return Dispatch{Agent: v, Fresh: false, AgentLaunch: enum.Of(apigen.ParseAgentLaunch, launch), AgentIdentity: a.CommissionedTokenSubject}, nil
}

// resumeState is where a stopped agent goes back to: RUNNING in its slot,
// else QUEUED. A RUNNING agent whose slot is stopped waits there until a
// turn restarts it (startSlotForTurn).
func resumeState(a store.AgentWorktree) string {
	if a.WorkspaceID == nil {
		return apigen.AgentRunStateQueued.String()
	}
	return apigen.AgentRunStateRunning.String()
}

func (s *Service) appendTurn(a *store.AgentWorktree, said string, compactFirst bool) {
	if a.PendingText == nil {
		a.PendingText = &said
	} else {
		a.PendingText = ptr(*a.PendingText + "\n\n" + said)
	}
	a.PendingCompact = a.PendingCompact || (compactFirst && s.Settings.CompactBeforeTurn)
	a.NudgeCount = 0
}

// turnWindowPhrase is the launch window as Deliver's detail says it.
func (s *Service) turnWindowPhrase() string {
	ms := s.Settings.LaunchWindow.Milliseconds()
	if ms < 60_000 {
		sec := (ms + 999) / 1000
		if sec == 1 {
			return "1 second"
		}
		return itoa(sec) + " seconds"
	}
	min := (ms + 59_999) / 60_000
	if min == 1 {
		return "1 minute"
	}
	return itoa(min) + " minutes"
}

// DeliverToWork says a turn to the live agent of the work item, named by either id.
func (s *Service) DeliverToWork(ctx context.Context, workID, text string, compactFirst bool) (Delivery, error) {
	if trimSpace(text) == "" {
		return Delivery{}, badRequest("A turn needs text.")
	}
	work, err := s.workRef(ctx, workID)
	if err != nil {
		return Delivery{}, err
	}
	live, err := s.q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(work))
	if err != nil {
		return Delivery{}, err
	}
	if len(live) == 0 {
		return Delivery{Detail: "No agent works on work item " + workID + "; nothing was said.", AgentID: nil, Delivered: false, Launched: false, Resumed: false}, nil
	}
	return s.Deliver(ctx, live[0].ID, text, compactFirst, "")
}

// Deliver says a turn to an agent. by is the person who prompts it; "" for
// the platform, which never wakes a STOPPED agent.
func (s *Service) Deliver(ctx context.Context, id uuid.UUID, text string, compactFirst bool, by string) (Delivery, error) {
	said := trimSpace(text)
	if said == "" {
		return Delivery{}, badRequest("A turn needs text.")
	}
	var before string
	var a store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil {
			return err
		}
		if !found {
			return notFound("Agent not found: " + id.String())
		}
		if row.State == apigen.AgentStateRemoved.String() {
			return conflict(CodeRemoved, "The agent was removed; nothing was said.")
		}
		before = row.RunState
		s.appendTurn(&row, said, compactFirst)
		if row.RunState == apigen.AgentRunStateStopped.String() && by != "" && !isAdhoc(row) {
			row.RunState = resumeState(row)
			s.resumedAt(&row)
		}
		a = row
		return update(ctx, q, row)
	})
	if err != nil {
		return Delivery{}, err
	}
	agentID := ptr(id.String())
	if a.RunState == apigen.AgentRunStateStopped.String() && isAdhoc(a) {
		return Delivery{AgentID: agentID, Delivered: true, Detail: "This ad-hoc agent is stopped. It gets this turn when its leader starts it.",
			Launched: false, Resumed: false}, nil
	}
	if a.RunState == apigen.AgentRunStateStopped.String() {
		return Delivery{AgentID: agentID, Delivered: true, Detail: "The agent is STOPPED; this turn waits on it until a person " +
			"prompts or restarts it, or its item is dispatched again.",
			Launched: false, Resumed: false}, nil
	}
	if by != "" {
		s.audit(a, "prompted", by, before, a.RunState)
	}
	s.bringUp(ctx, a)
	s.Kick()
	if before == apigen.AgentRunStateStopped.String() {
		return Delivery{AgentID: agentID, Launched: a.RunState == apigen.AgentRunStateQueued.String(), Resumed: a.RunState == apigen.AgentRunStateRunning.String(),
			Detail:    "The agent was stopped; it starts again with this turn.",
			Delivered: false}, nil
	}
	switch a.RunState {
	case apigen.AgentRunStateRunning.String():
		if s.isStarted(id) {
			return Delivery{AgentID: agentID, Delivered: true, Detail: "Queued: said at once if the agent is idle, else when its " +
				"current turn ends, and after " + s.turnWindowPhrase() + " regardless.",
				Launched: false, Resumed: false}, nil
		}
		return Delivery{AgentID: agentID, Launched: true,
			Detail:    "The agent starts with this as its turn once its workspace's daemon answers.",
			Delivered: false, Resumed: false}, nil
	case apigen.AgentRunStateQueued.String():
		return Delivery{AgentID: agentID, Launched: true,
			Detail:    "The agent waits for a workspace slot; this is part of its first turn.",
			Delivered: false, Resumed: false}, nil
	}
	return Delivery{AgentID: agentID, Detail: "The agent was stopped; it starts again with this turn.", Delivered: false, Launched: false, Resumed: false}, nil
}

// Stop stops the agent: its harness stops, its worktree and slot stay.
func (s *Service) Stop(ctx context.Context, id uuid.UUID, by string) (Agent, error) {
	if a, found, err := s.getAgent(ctx, id); err != nil {
		return Agent{}, err
	} else if err := refuseAdhoc(a, "Use: qits agents adhoc stop NAME"); found && err != nil {
		return Agent{}, err
	}
	if _, err := s.stopWhen(ctx, id, by, nil); err != nil {
		return Agent{}, err
	}
	return s.Get(ctx, id)
}

// stopWhen stops the agent's harness and writes it STOPPED, when may (nil:
// always) still holds for its row under the lock. It tells whether the agent
// was stopped.
func (s *Service) stopWhen(ctx context.Context, id uuid.UUID, by string, may func(store.AgentWorktree) bool) (bool, error) {
	var before string
	var a store.AgentWorktree
	refused := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, id)
		if err != nil {
			return err
		}
		if may != nil && !may(row) {
			refused = true
			return nil
		}
		before = row.RunState
		row.RunState = apigen.AgentRunStateStopped.String()
		unplaced(&row)
		a = row
		return update(ctx, q, row)
	})
	if err != nil || refused {
		return false, err
	}
	s.forget(id)
	if before != apigen.AgentRunStateStopped.String() && before != apigen.AgentRunStateQueued.String() && a.WorkspaceID != nil {
		if s.yieldOn(ctx, *a.WorkspaceID, id) == outcomeUnreachable {
			s.log().Warn("an agent is STOPPED, but its daemon did not stop its harness: no daemon answered", "agent", id, "workspace", *a.WorkspaceID)
		}
	}
	s.audit(a, "stopped", by, before, apigen.AgentRunStateStopped.String())
	if before != apigen.AgentRunStateStopped.String() {
		s.announce(ctx, EventStopped, s.now(), a.Repository().Key(), a.Item(), &Stopped{AgentID: id.String(), WorkID: deref(a.WorkID),
			WorkspaceID: idOf(a.WorkspaceID), RepositoryID: deref(a.RepositoryID), By: by, Previous: before})
		s.settled(ctx, a)
	}
	return true, nil
}

// Restart starts the agent's harness again.
func (s *Service) Restart(ctx context.Context, id uuid.UUID, by string) (Agent, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return Agent{}, err
	}
	if a.State == apigen.AgentStateRemoved.String() {
		return Agent{}, conflict(CodeRemoved, "The agent was removed.")
	}
	if err := refuseAdhoc(a, "Use: qits agents adhoc stop NAME, then: qits agents adhoc restore NAME"); err != nil {
		return Agent{}, err
	}
	switch a.RunState {
	case apigen.AgentRunStateQueued.String():
		return Agent{}, conflict(CodeNotStarted, "The agent is not started yet; there is nothing to restart.")
	case apigen.AgentRunStateRunning.String():
		s.mu.Lock()
		delete(s.crashes, id) // whoever asks does not wait for the pause
		s.mu.Unlock()
		if err := s.restartRunning(ctx, a, by); err != nil {
			return Agent{}, err
		}
	default:
		var before string
		var row store.AgentWorktree
		if err := s.tx(ctx, func(q *store.Queries) error {
			locked, err := lockedLive(ctx, q, id)
			if err != nil {
				return err
			}
			before = locked.RunState
			if locked.RunState == apigen.AgentRunStateStopped.String() {
				locked.RunState = resumeState(locked)
				s.resumedAt(&locked)
			}
			row = locked
			return update(ctx, q, locked)
		}); err != nil {
			return Agent{}, err
		}
		s.audit(row, "restarted", by, before, row.RunState)
		s.bringUp(ctx, row)
		s.settled(ctx, row)
	}
	s.Kick()
	return s.Get(ctx, id)
}

// restartRunning starts a RUNNING agent's harness again on its session: the
// daemon stops it and the scheduler's next start, which reads the row again
// (its session and its token), starts it. A parked agent's workspace is
// brought up instead. An unreachable daemon is the refusal, nothing changed.
func (s *Service) restartRunning(ctx context.Context, a store.AgentWorktree, by string) error {
	id := a.ID
	if s.parked(ctx, a) {
		// Its workspace stopped under it (qits-4237): the restart brings that workspace up.
		s.forget(id)
		s.audit(a, "restarted", by, apigen.AgentRunStateRunning.String(), apigen.AgentRunStateRunning.String())
		s.bringUp(ctx, a)
		s.settled(ctx, a)
		return nil
	}
	if a.WorkspaceID == nil || s.yieldOn(ctx, *a.WorkspaceID, id) == outcomeUnreachable {
		return unreachable(a)
	}
	s.mu.Lock()
	delete(s.started, id)
	s.mu.Unlock()
	if err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found {
			return err
		}
		row.StartedAt = nil
		return update(ctx, q, row)
	}); err != nil {
		return err
	}
	s.audit(a, "restarted", by, apigen.AgentRunStateRunning.String(), apigen.AgentRunStateRunning.String())
	return nil
}

// Interrupt sends ESC to the agent's harness.
func (s *Service) Interrupt(ctx context.Context, id uuid.UUID, by string) (Interrupt, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return Interrupt{}, err
	}
	if err := refuseAdhoc(a, "Press Esc in its terminal."); err != nil {
		return Interrupt{}, err
	}
	if a.State == apigen.AgentStateRemoved.String() || a.RunState != apigen.AgentRunStateRunning.String() || a.CommandID == nil || a.WorkspaceID == nil {
		state := a.RunState
		if a.State == apigen.AgentStateRemoved.String() {
			state = apigen.AgentStateRemoved.String()
		}
		return Interrupt{}, conflict(CodeNotRunning, "The agent has no running session (runState "+state+").")
	}
	if s.Daemon == nil {
		return Interrupt{}, unreachable(a)
	}
	o, detail := s.interruptOn(ctx, *a.WorkspaceID, id)
	switch o {
	case outcomeOK:
	case outcomeRefused:
		return Interrupt{}, conflict(CodeNotInterruptible, detail)
	case outcomeUnknownAgent:
		return Interrupt{}, conflict(CodeNotInterruptible, "The agent's workspace daemon does not know it: it has no running harness.")
	default:
		return Interrupt{}, unreachable(a)
	}
	s.audit(a, "interrupted", by, a.RunState, a.RunState)
	return Interrupt{AgentID: id.String(), Interrupted: true, Detail: ptr("ESC was sent to the agent's harness.")}, nil
}

func lockedLive(ctx context.Context, q *store.Queries, id uuid.UUID) (store.AgentWorktree, error) {
	a, found, err := lockAgent(ctx, q, id)
	if err != nil {
		return a, err
	}
	if !found {
		return a, notFound("Agent not found: " + id.String())
	}
	if a.State == apigen.AgentStateRemoved.String() {
		return a, conflict(CodeRemoved, "The agent was removed.")
	}
	return a, nil
}

func unreachable(a store.AgentWorktree) error {
	where := ""
	if a.WorkspaceID != nil {
		where = " (workspace " + itoa(*a.WorkspaceID) + ")"
	}
	return &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Code: CodeUnreachable,
		Message: "The agent's workspace daemon does not answer" + where + "; try again once it is connected."}
}

// settled: an agent's run state moved; the hint goes out and its attention
// is evaluated again.
func (s *Service) settled(ctx context.Context, a store.AgentWorktree) {
	if a.WorkspaceID != nil {
		s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
	}
	s.reevaluate(ctx, a.ID)
}

func (s *Service) audit(a store.AgentWorktree, verb, by, before, after string) {
	if by == "" {
		by = "an unnamed caller"
	}
	s.log().Info("Agent "+a.ID.String()+" "+verb+" by "+by, "agent", a.ID, "workspace", deref(idOf(a.WorkspaceID)), "before", before, "after", after)
}

// --- the entity marks ------------------------------------------------------------------------

// MarkEntity records the item's facts on its agents and tells the running one. The item's refinement
// session is told them too, for its name alone: it is in no answer and no row (room_name.go).
func (s *Service) MarkEntity(ctx context.Context, workID string, f Facts, blockSource, blockedBy *string) (EntityMark, error) {
	work, err := s.workRef(ctx, workID)
	if err != nil {
		return EntityMark{}, err
	}
	m, err := s.mark(ctx, work, f, blockSource, blockedBy, false)
	if err == nil {
		s.tellRooms(ctx, work, f, blockSource)
	}
	return m, err
}

// MarkBlocked records only whether the item is blocked.
func (s *Service) MarkBlocked(ctx context.Context, workID string, blocked bool, blockSource, blockedBy *string) (EntityMark, error) {
	work, err := s.workRef(ctx, workID)
	if err != nil {
		return EntityMark{}, err
	}
	return s.mark(ctx, work, Facts{Blocked: blocked}, blockSource, blockedBy, true)
}

func (s *Service) mark(ctx context.Context, work workids.Ref, f Facts, blockSource, blockedBy *string, blockedOnly bool) (EntityMark, error) {
	var live []store.AgentWorktree
	err := s.tx(ctx, func(q *store.Queries) error {
		rows, err := q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(work))
		if err != nil {
			return err
		}
		removed, err := q.ListRemovedAgentsByWork(ctx, store.ListRemovedAgentsByWorkParams(work))
		if err != nil {
			return err
		}
		for i, r := range append(append([]store.AgentWorktree{}, rows...), removed...) {
			a, found, err := lockAgent(ctx, q, r.ID)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			if blockedOnly {
				a.EntityBlocked = ptr(f.Blocked)
				a.BlockSource, a.BlockAuthor = trimmed(blockSource), trimmed(blockedBy)
				s.stampBlockTime(&a)
			} else {
				s.applyFacts(&a, &f, blockSource, blockedBy)
			}
			if err := update(ctx, q, a); err != nil {
				return err
			}
			if i < len(rows) {
				live = append(live, a)
			}
		}
		return nil
	})
	if err != nil {
		return EntityMark{}, err
	}
	if len(live) == 0 {
		return EntityMark{AgentID: nil, Applied: false}, nil
	}
	for _, a := range live {
		s.reevaluate(ctx, a.ID)
	}
	a := live[0]
	applied := false
	if a.WorkspaceID != nil && s.isStarted(a.ID) && s.Daemon != nil {
		s.noteFacts(a.ID) // before and after: the daemon may type the /rename during the call
		applied = s.entity(ctx, *a.WorkspaceID, a.ID, a.EntityTitle, a.EntityStatus,
			a.EntityBlocked != nil && *a.EntityBlocked, a.BlockSource) == outcomeOK
		s.noteFacts(a.ID)
	}
	s.Kick()
	return EntityMark{AgentID: ptr(a.ID.String()), Applied: applied}, nil
}

func (s *Service) applyFacts(a *store.AgentWorktree, f *Facts, blockSource, blockedBy *string) {
	if f == nil {
		return
	}
	n := f.normalized()
	if n.Title != nil {
		a.EntityTitle = n.Title
	}
	if n.Status != nil {
		a.EntityStatus = n.Status
	}
	a.EntityBlocked = ptr(n.Blocked)
	a.BlockSource, a.BlockAuthor = trimmed(blockSource), trimmed(blockedBy)
	s.stampBlockTime(a)
}

// stampBlockTime keeps when an explicit block began.
func (s *Service) stampBlockTime(a *store.AgentWorktree) {
	if explicitlyBlockedForAttention(*a) {
		if a.BlockedAt == nil {
			a.BlockedAt = ptr(s.now().Truncate(time.Microsecond))
		}
	} else {
		a.BlockedAt = nil
	}
}

// ResolveReleasedBranch records that a release consumed a wrapper branch:
// its agents whose items are closed are OBSOLETE (qits-3347's API), one that
// still works, or holds another open item, once it is done
// (obsoleteReleasedClosed).
func (s *Service) ResolveReleasedBranch(ctx context.Context, repositoryID, branch string, target, commit *string) (Resolution, error) {
	if trimSpace(branch) == "" {
		return Resolution{}, badRequest("A branch is required to resolve a released branch.")
	}
	version, sha := trimmed(target), trimmed(commit)
	repository := s.repositoryRef(ctx, repositoryID)
	var obsolete []*Obsolete
	var open []string
	now := s.now()
	on := store.ListActiveAgentsByWrapperBranchParams{RepositoryID: repository.RepositoryID,
		RepositoryProject: repository.RepositoryProject, RepositoryName: repository.RepositoryName, Branch: branch}
	asked, err := s.q.ListActiveAgentsByWrapperBranch(ctx, on)
	if err != nil {
		return Resolution{}, err
	}
	held := map[uuid.UUID]heldItems{} // one that is not in it is not known, and stays
	for _, a := range asked {
		if isClosed(a.EntityStatus) && !isAdhoc(a) {
			held[a.ID] = s.heldItemsOf(ctx, a)
		}
	}
	err = s.tx(ctx, func(q *store.Queries) error {
		rows, err := q.ListActiveAgentsByWrapperBranch(ctx, on)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if isAdhoc(r) {
				continue // its person goes on with the branch, or removes it
			}
			a, found, err := lockAgent(ctx, q, r.ID)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			a.BranchConsumedAt, a.ConsumedVersion, a.ConsumedCommit = &now, version, sha
			stays := !held[a.ID].mayEnd()
			if !stays {
				if stays, err = claimedSince(ctx, q, a.ID, held[a.ID]); err != nil {
					return err
				}
			}
			if stays || !isClosed(a.EntityStatus) || (!isDropped(a.EntityStatus) && s.stillWorks(ctx, q, a)) {
				open = append(open, a.ID.String())
			} else {
				a.State, a.ObsoleteAt = apigen.AgentStateObsolete.String(), &now
				obsolete = append(obsolete, &Obsolete{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
					RepositoryID: deref(a.RepositoryID), Branch: branch, Version: version, CommitSha: sha,
					repository: a.Repository().Key(), item: a.Item()})
			}
			if err := update(ctx, q, a); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Resolution{}, err
	}
	marked := []string{}
	for _, e := range obsolete {
		marked = append(marked, e.AgentID)
		s.announce(ctx, EventObsolete, now, e.repository, e.item, e)
	}
	if len(open) > 0 {
		s.log().Info("a release consumed a branch: its agents stay active, an item of theirs is open or they still work", "branch", branch, "agents", open)
	}
	if len(marked) > 0 || len(open) > 0 {
		s.Kick()
		return Resolution{Resolved: true, AgentIds: marked}, nil
	}
	return Resolution{Resolved: false, AgentIds: []string{}}, nil
}

// Discard removes the agent; without force only when its worktrees hold no
// work that never reached the git host.
func (s *Service) Discard(ctx context.Context, id uuid.UUID, force bool, by string) (Agent, error) {
	a, err := s.require(ctx, id)
	if err != nil {
		return Agent{}, err
	}
	if a.State == apigen.AgentStateRemoved.String() {
		if isStanding(a) && !isWorker(a) && a.WorkspaceID != nil {
			if err := s.discardStandingSlotOf(ctx, a, force, by); err != nil {
				return Agent{}, err
			}
			return s.Get(ctx, id)
		}
		return s.view(ctx, a)
	}
	if isWorker(a) {
		if _, err := s.EndWorker(ctx, id, "", force, by); err != nil {
			return Agent{}, err
		}
		return s.Get(ctx, id)
	}
	if isStanding(a) && a.State == apigen.AgentStateActive.String() && !force {
		return Agent{}, conflict(CodeStandingAgent, "Cannot discard an active standing agent without force=true.")
	}
	if err := refuseAdhoc(a, "Use: qits agents adhoc remove NAME"); err != nil {
		return Agent{}, err
	}
	if err := s.discard(ctx, a, force, by); err != nil {
		return Agent{}, err
	}
	if isStanding(a) && !isWorker(a) && force && a.WorkspaceID != nil {
		if err := s.discardStandingSlotOf(ctx, a, true, by); err != nil {
			return Agent{}, err
		}
	}
	return s.Get(ctx, id)
}

// discardStandingSlotOf discards a removed standing agent's dedicated standing workspace when no
// live agent remains there, checking for leftover work unless force is set (qits-5680).
func (s *Service) discardStandingSlotOf(ctx context.Context, a store.AgentWorktree, force bool, by string) error {
	if a.WorkspaceID == nil {
		return nil
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || !w.Standing {
		return err
	}
	worker, err := s.q.IsWorkerWorkspace(ctx, w.ID)
	if err != nil || worker {
		return err
	}
	live, err := s.q.ListLiveAgentsByWorkspace(ctx, w.ID)
	if err != nil || len(live) > 0 {
		return err
	}
	if !force && mayHoldWorktree(a, w.ID) {
		if _, err := s.mayDiscard(ctx, a, false); err != nil {
			return err
		}
	}
	if s.Lifecycle == nil {
		return nil
	}
	result := removedStandingAgent
	if force {
		result = "Removed: its standing agent was discarded by force."
	}
	if err := s.Lifecycle.Discard(ctx, w.ID, result); err != nil {
		if r, ok := lifecycle.AsRefusal(err); ok && r.Status == http.StatusNotFound {
			return nil
		}
		return err
	}
	s.mu.Lock()
	delete(s.lastStandingSkip, w.ID)
	delete(s.lastSlotRemovalFailure, w.ID)
	delete(s.inPlace, w.ID)
	s.mu.Unlock()
	s.Lifecycle.AnnounceRemoved(context.WithoutCancel(ctx), w.ID, w.Repository().Key(), lifecycle.RemovedNoAgentLeft)
	s.audit(a, "discarded workspace "+itoa(w.ID), by, a.RunState, a.RunState)
	return nil
}

// discard is Discard past its checks of who may.
func (s *Service) discard(ctx context.Context, a store.AgentWorktree, force bool, by string) error {
	answer, err := s.mayDiscard(ctx, a, force)
	if err != nil {
		return err
	}
	s.discardNow(ctx, a, answer, "discarded by a person", by)
	return nil
}

// mayDiscard asks the daemon what the agent leaves, and refuses, without force, what would be lost.
func (s *Service) mayDiscard(ctx context.Context, a store.AgentWorktree, force bool) (cleanupAnswer, error) {
	id := a.ID
	if a.WorkspaceID != nil && s.Daemon != nil {
		whole, shares := ptr(false), false // with force only whether the daemon knows the agent counts
		if !force {
			if isWorker(a) {
				var err error
				if shares, err = s.othersAnswer(ctx, s.q, a.ID, *a.WorkspaceID); err != nil {
					return cleanupAnswer{}, err
				}
			}
			whole = s.endsWith(ctx, a)
		}
		var answer cleanupAnswer
		if shares {
			var err error
			if answer, err = s.checkOwnPart(ctx, a); err != nil {
				return answer, err
			}
		} else {
			answer = s.checkCleanup(ctx, *a.WorkspaceID, id, whole)
		}
		if !force {
			switch {
			case answer.unread:
				return answer, conflict(CodeUnreachable, "The agent's worktrees cannot be checked: "+answer.detail+
					". Discard with force to remove the agent anyway.")
			case !answer.found && !answer.unknownAgent && !s.leftOnAStoppedSlot(ctx, a):
				return answer, conflict(CodeUnreachable, "The agent's workspace daemon does not answer, so its worktrees cannot be "+
					"checked; discard with force to remove the agent anyway.")
			case answer.found && answer.check.busy:
				return answer, conflict(CodeBusy, "The agent "+s.activity.workOf(a).String()+"; discard with force to stop it anyway.")
			case answer.found && !answer.check.clean:
				where := "The agent's worktrees hold"
				if answer.shared {
					where = "The worktrees and branches of the worker's items hold"
				} else if answer.check.whole {
					where = "The agent's worktrees, or the rest of the workspace, which ends with this agent, hold"
				}
				return answer, conflict(CodeLeftoverWork, where+" work that never reached the git host: "+
					describe(answer.check)+". Discard with force to throw it away.")
			case answer.shared && (!answer.check.whole || answer.check.cut):
				return answer, conflict(CodeUnreachable, "It is not known what the worker leaves in the workspace that it shares: "+
					notWhole(answer)+". End it by force to remove it anyway.")
			case isWorker(a) && !answer.check.whole:
				return answer, conflict(CodeUnreachable, "It is not known what the rest of the worker's workspace holds, which ends with it: "+
					notWhole(answer)+". End it by force to remove it anyway.")
			case isStanding(a) && !answer.check.whole:
				return answer, conflict(CodeUnreachable, "It is not known what the rest of the standing agent's workspace holds, which ends with it: "+
					notWholeOf(answer, "agent")+". Discard with force to remove it anyway.")
			}
		}
		return answer, nil
	}
	return cleanupAnswer{}, nil
}

// notWhole says why the answer to a check of the whole workspace, which found nothing left, does not tell of all of it.
func notWhole(answer cleanupAnswer) string { return notWholeOf(answer, "worker") }

func notWholeOf(answer cleanupAnswer, kind string) string {
	if answer.unknownAgent {
		return "its daemon does not know the " + kind
	}
	if answer.check.cut {
		return "its daemon found too much to read all of it"
	}
	if answer.check.busy {
		return "its harness was still at work, and until it stops its daemon does not look at the whole workspace"
	}
	return "its daemon is of a version that looks at the agent's own worktrees alone" // before qits-5499
}

// discardNow removes the agent, whatever it leaves. answer is mayDiscard's, detail what AgentRemoved says of it.
func (s *Service) discardNow(ctx context.Context, a store.AgentWorktree, answer cleanupAnswer, detail, by string) {
	id, harnessStopped := a.ID, false
	if answer.shared { // closeWorker stops its harness, once it is certain that others go on there
		s.markRemovedWhen(ctx, id, RemovedDiscarded, false, detail, by, s.othersGoOn)
		s.Kick()
		return
	}
	if answer.found || answer.unread {
		harnessStopped = s.removeOn(ctx, *a.WorkspaceID, id, true, nil) == outcomeOK
	}
	s.markRemoved(ctx, id, RemovedDiscarded, harnessStopped, detail, by)
	s.Kick()
}

// leftOnAStoppedSlot: an OBSOLETE agent whose slot is down, which nothing
// starts again for it (qits-3965), so no daemon is there to answer a check.
func (s *Service) leftOnAStoppedSlot(ctx context.Context, a store.AgentWorktree) bool {
	if a.State != apigen.AgentStateObsolete.String() || a.WorkspaceID == nil || s.daemonLive(*a.WorkspaceID) {
		return false
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil {
		return false
	}
	return w == nil || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusStopped.String() || w.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String()
}

// markRemoved makes the agent REMOVED: its token, drafts and attachments go.
func (s *Service) markRemoved(ctx context.Context, id uuid.UUID, reason string, harnessStopped bool, detail, by string) {
	s.markRemovedWhen(ctx, id, reason, harnessStopped, detail, by, nil)
}

// mayRemove is asked in the transaction of a removal, with the agent's row locked.
type mayRemove func(ctx context.Context, q *store.Queries, a store.AgentWorktree) (bool, error)

// markRemovedWhen is markRemoved, but nothing happens when may says no: refused.
func (s *Service) markRemovedWhen(ctx context.Context, id uuid.UUID, reason string, harnessStopped bool, detail, by string,
	may mayRemove) (refused bool) {
	var event *Removed
	var repository, work string
	var token string
	var relay, worker, stays bool
	var unheard, name string
	var sessionID *string
	now := s.now()
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || a.State == apigen.AgentStateRemoved.String() {
			return err
		}
		if may != nil {
			if ok, err := may(ctx, q, a); err != nil || !ok {
				stays = true
				return err
			}
		}
		token = deref(a.CommissionedTokenID)
		subject := deref(a.CommissionedTokenSubject)
		if a.WaitingSince != nil && a.Item() != "" {
			others, err := q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams(workOf(a)))
			if err != nil {
				return err
			}
			relay = true
			for _, o := range others {
				if o.ID != id && o.WaitingSince != nil {
					relay = false
				}
			}
		}
		a.WaitingSince = nil
		a.State, a.RemovedAt = apigen.AgentStateRemoved.String(), &now
		if a.RunState == apigen.AgentRunStateRunning.String() {
			a.RunState = apigen.AgentRunStateStopped.String()
		}
		unheard, name = trimSpace(deref(a.PendingText)), deref(a.AgentName)
		a.CommissionedTokenID, a.CommissionedTokenSubject, a.CommissionedToken, a.PendingText = nil, nil, nil, nil
		clearSaid(&a)
		if err := q.DeletePromptAttachmentsOfAgent(ctx, id); err != nil {
			return err
		}
		if err := q.DeletePromptDraft(ctx, id); err != nil {
			return err
		}
		sessionID = a.SessionID
		repository, work = a.Repository().Key(), a.Item()
		event = &Removed{AgentID: id.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID), RepositoryID: deref(a.RepositoryID),
			Reason: reason, HarnessStopped: harnessStopped, Detail: detail, DiscardedBy: by, TokenSubject: subject}
		if worker = isWorker(a); worker {
			if err := keepRemoval(ctx, q, id, event); err != nil {
				return err
			}
		}
		return update(ctx, q, a)
	})
	if stays {
		s.warn("remove", err)
		return err == nil
	}
	s.mu.Lock()
	delete(s.started, id)
	delete(s.pendingSince, id)
	delete(s.requeued, id)
	delete(s.gaveUp, id)
	delete(s.firstStarts, id)
	delete(s.lastSkip, id)
	delete(s.told, id)
	delete(s.labelled, id)
	delete(s.unheardRaised, id)
	delete(s.worktreesIn, id)
	delete(s.crashes, id)
	s.mu.Unlock()
	if err != nil {
		s.log().Warn("could not remove an agent", "agent", id, "error", err)
		return false
	}
	if event == nil {
		return false
	}
	s.log().Info("an agent was removed: "+detail, "agent", id, "reason", reason)
	if worker && unheard != "" { // who sent it is in no row; the log has "prompted by" of a person's or an agent's
		s.log().Warn("a worker ended before it heard what waited for it: that is dropped", "agent", id, "name", name,
			"characters", utf8.RuneCountInString(unheard))
	}
	if worker { // its items go back by the event, so a later pass repeats it until it is out
		if err := s.announceRemoval(ctx, id); err != nil {
			s.log().Warn("the removal of a worker was not published yet", "agent", id, "error", err)
		}
	} else {
		s.announce(ctx, EventRemoved, now, repository, work, event)
	}
	if token != "" && s.Tokens != nil {
		s.Tokens.Delete(context.WithoutCancel(ctx), token)
	}
	if relay {
		s.relayEnded(ctx, work, causeRemoved, sessionID, s.now())
	}
	return false
}

// workTokenKind is the kind of a dispatched or an ad-hoc agent's token.
func workTokenKind(a store.AgentWorktree) string {
	if isAdhoc(a) {
		return lifecycle.TokenAdhoc
	}
	return lifecycle.TokenWork
}

// namesNoProject: the token of a dispatched or an ad-hoc agent, or of a worker, that is minted now has no claim
// project. A worker is of none, whatever the toggle says (qits-5421).
func (s *Service) namesNoProject(ctx context.Context, a store.AgentWorktree) bool {
	return isWorker(a) || s.WithoutProject.For(ctx, workTokenKind(a))
}

// mintToken commissions the agent's own token at qits-idp: its project, its
// Git refs, agent-<id> as its context, and an ad-hoc agent's leader. gone: the
// leader was deleted, so there is no token for the agent, now or later.
func (s *Service) mintToken(ctx context.Context, id uuid.UUID) (gone bool) {
	if s.Tokens == nil || !edgeConfigured(s.Domain) {
		return false
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found || holdsToken(a) || a.State == apigen.AgentStateRemoved.String() {
		return false
	}
	refs, err := s.agentRefs(ctx, a)
	if err != nil {
		s.warn("mint", err)
		return false
	}
	named := a.GitRefs
	if isAdhoc(a) || !sameGitRefsJSON(named, refs) {
		raw, _ := json.Marshal(refs)
		named = ptr(string(raw))
	}
	// Never without the project or the leader for a failed read: the token would lack it for its whole life.
	project := ""
	person, err := s.personOf(ctx, a)
	if err == nil && !s.namesNoProject(ctx, a) {
		project, err = s.projectOf(ctx, a.Repository().Key())
	}
	var tok lifecycle.Token
	if err == nil {
		tok, err = s.Tokens.CommissionAgent(ctx, id.String(), project, refs, a.AdminAgent, person)
	}
	if errors.Is(err, lifecycle.ErrPersonGone) {
		s.log().Info("an agent gets no token: its leader was deleted", "agent", id, "leader", person)
		return true
	}
	if err != nil {
		s.log().Warn("could not mint an agent's token; it is tried again", "agent", id, "error", err)
		return false
	}
	stored := false
	err = s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || holdsToken(row) || row.State == apigen.AgentStateRemoved.String() {
			return err
		}
		row.CommissionedTokenID, row.CommissionedTokenSubject, row.CommissionedToken = &tok.ID, &tok.Subject, &tok.Value
		row.GitRefs = named
		stored = true
		return update(ctx, q, row)
	})
	if err != nil || !stored {
		s.Tokens.Delete(context.WithoutCancel(ctx), tok.ID)
	} else if isWork(a) {
		s.settleWorkRefs(ctx, id) // an item assigned meanwhile found no token to add its refs to
	}
	return false
}

// gitRefsOf is the Git refs an ordinary agent's token states: its row's
// gitRefs, none when they cannot be read.
func gitRefsOf(a store.AgentWorktree) []string {
	var refs []string
	if a.GitRefs != nil {
		if err := json.Unmarshal([]byte(*a.GitRefs), &refs); err != nil {
			refs = []string{}
		}
	}
	return refs
}

// edgeConfigured: a blank or local domain has no edge, so no agent can use a
// token (Java EdgePlaneUnconfigured).
func edgeConfigured(domain string) bool {
	d := strings.ToLower(trimSpace(domain))
	return d != "" && d != "local" && d != "localhost" && !strings.HasSuffix(d, ".local")
}

// deskProjectEnv tells the qits CLI in a session that it is the desk of this
// project, so the waits it declares are the desk's, as those its token says on
// the MCP server are, and not this agent's.
const deskProjectEnv = "QITS_DESK_PROJECT"

// agentEnv is the agent's environment: its token and its Git identity.
func (s *Service) agentEnv(a store.AgentWorktree) map[string]string {
	env := map[string]string{}
	if holdsToken(a) && a.CommissionedToken != nil {
		env["QITS_TOKEN"] = *a.CommissionedToken
		if a.CommissionedTokenSubject != nil {
			env["QITS_TOKEN_SUBJECT"] = *a.CommissionedTokenSubject
		}
	}
	if isAdhoc(a) {
		env[guideVariantEnv] = guideVariant
	}
	if isProject(a) && strings.HasPrefix(deref(a.TokenKind), "desk-") {
		env[deskProjectEnv] = cmp.Or(deref(a.TokenContext), deref(a.ProjectSlug)) // a desk's context is its project
	}
	domain := "local"
	if d := trimSpace(s.Domain); edgeConfigured(d) {
		domain = "qits." + d
	}
	user := "agent-" + a.ID.String()
	env["GIT_AUTHOR_NAME"], env["GIT_COMMITTER_NAME"] = user, user
	env["GIT_AUTHOR_EMAIL"], env["GIT_COMMITTER_EMAIL"] = user+"@"+domain, user+"@"+domain
	return env
}
