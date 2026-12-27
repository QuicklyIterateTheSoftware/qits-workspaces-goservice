package agents

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The workers (qits-5421): agents that the platform creates and ends, bound to no project and no item. A
// worker is a standing agent in all else (isStanding): it has a workspace of its own, works on what is
// assigned to it, and hears of it by notices and goals. qits-projects decides how many there are and which
// item goes to whom (qits-5422).
//
// The table worker keeps the life of each: STARTED, WORKING once its harness ran, ENDING once somebody asked
// for its end, ENDED. All of it is in rows, so a restart of this service goes on where it was. A lost node
// ends nothing: whoever asks for the end by force does.
//
// Its workspace needs a repository until qits-5431: the platform's wrapper.

// The refusals of a new worker.
const (
	CodeWorkersOff    = "WORKERS_OFF"
	codeNoSpace       = "NO_SPACE_AVAILABLE"
	codeSpaceUnknown  = "CAPACITY_UNKNOWN"
	workerDescription = "A worker of the platform: it works on what is assigned to it, in any project."
)

const (
	// workerCheckPause is between two checks of an ending worker's worktrees while it says nothing new.
	workerCheckPause = time.Minute
	// workerQuiet is how long after its last sign of life a waiting worker counts as idle, though that sign
	// is newer than its last turn's end: what it was told may have begun a turn that is not reported yet.
	workerQuiet = time.Minute
	// forcedCheckWait bounds the look at what a worker leaves that is ended by force.
	forcedCheckWait = 15 * time.Second
)

// WorkerHandoverText is the last turn of a worker: whoever takes its items on has nothing but them.
const WorkerHandoverText = "You are being ended, and another agent takes your work items on. It gets neither this session nor " +
	"this workspace, only the items. Start nothing new. First push everything: every commit of every repository, and what is " +
	"not committed on the item's branch. Then write a comment on each item you hold (`qits work list --assigned-to-me`): what is " +
	"done and what is live, what is left and the very next step, what it waits for (release requests, CI runs, answers), its " +
	"branches in each repository, what you put or changed outside Git, and what you tried that did not work. What is true beyond " +
	"one item belongs in your memory files. Do not give the items back. Cancel your open waits, stop your subagents once they " +
	"have pushed, and end your turn when all of that is done."

// workerLeftoverText tells an ending worker what its worktrees still hold.
func workerLeftoverText(what string) string {
	return "You are being ended, but you cannot go yet. " + what + " Push it to the branch of its item, or remove it if nobody " +
		"needs it and say so on the item. Then end your turn; it is checked again."
}

func isWorker(a store.AgentWorktree) bool { return a.Kind == apigen.AgentKindWorker.String() }

// heldBy are the work items a named agent holds; a worker's name alone makes none its own.
func (s *Service) heldBy(ctx context.Context, a store.AgentWorktree) ([]WorkItem, error) {
	if isWorker(a) {
		return s.Projects.ListHeldWork(ctx, a.ID)
	}
	return s.Projects.ListAssignedWork(ctx, a.Project(), a.ID, deref(a.AgentName))
}

// Worker is one of GET /workspaces/api/workers.
type Worker = apigen.Worker

// CreateWorker makes a worker, which is placed and started after that. prompt is its first turn; "" is the
// configured one of its surface.
func (s *Service) CreateWorker(ctx context.Context, prompt, by string) (Worker, error) {
	if !s.Settings.Workers {
		return Worker{}, conflict(CodeWorkersOff, "This service creates no workers: QITS_WORKSPACES_WORKERS_ENABLED is off.")
	}
	// One at a time: the next one counts this one's room.
	s.workerLock.Lock()
	defer s.workerLock.Unlock()
	if err := s.workerFits(ctx); err != nil {
		return Worker{}, err
	}
	if s.Projects == nil {
		return Worker{}, projectsUnread("this service has no qits-projects")
	}
	wrapper, err := s.resolveWrapperRepo(ctx, desk.PlatformProject)
	if err != nil {
		return Worker{}, projectsUnread(err.Error())
	}
	if wrapper.Key() == "" {
		return Worker{}, projectsUnread("the project " + desk.PlatformProject + " has no wrapper repository")
	}
	project, name := wrapper.Names()
	var w store.Worker
	now := s.now().Truncate(time.Microsecond)
	err = s.tx(ctx, func(q *store.Queries) error {
		a, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: wrapper.RepositoryID,
			RepositoryProject: project, RepositoryName: name, Surface: ptr(DefaultStandingSurface), Description: ptr(workerDescription),
			Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, PendingText: trimmed(&prompt)})
		if err != nil {
			return err
		}
		w, err = q.InsertWorker(ctx, store.InsertWorkerParams{AgentID: a.ID, CreatedAt: now, CreatedBy: by})
		return err
	})
	if err != nil {
		return Worker{}, err
	}
	s.log().Info("a worker was created", "agent", w.AgentID, "by", by)
	s.Kick()
	return s.workerView(ctx, w)
}

func projectsUnread(why string) error {
	return &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
		Message: "The platform's wrapper repository could not be read (" + why + "); no worker was created. Try again."}
}

// workerFits refuses a worker that no node has room for. The room of those that are not up yet is taken.
func (s *Service) workerFits(ctx context.Context) error {
	room, err := s.Lifecycle.Capacity(ctx)
	if _, refused := lifecycle.AsRefusal(err); refused {
		return err
	}
	if err != nil {
		return &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Code: codeSpaceUnknown,
			Message: "The workspace capacity is unknown (" + err.Error() + "); no worker was created. Try again."}
	}
	coming, err := s.q.CountWorkersWithoutRoom(ctx)
	if err != nil {
		return err
	}
	if int64(room.Grantable) <= coming {
		return conflict(codeNoSpace, "No node has room for another worker: "+itoa(int64(room.Grantable))+" more workspace(s) can start, and "+
			itoa(coming)+" worker(s) wait for one.")
	}
	return nil
}

// Workers lists the workers, newest first; ended: the ended ones too.
func (s *Service) Workers(ctx context.Context, ended bool) (apigen.WorkerList, error) {
	out := apigen.WorkerList{Enabled: s.Settings.Workers, Workers: []Worker{}}
	rows, err := s.q.ListWorkers(ctx, ended)
	if err != nil {
		return out, err
	}
	for _, w := range rows {
		v, err := s.workerView(ctx, w)
		if err != nil {
			return out, err
		}
		out.Workers = append(out.Workers, v)
	}
	return out, nil
}

func workerState(w store.Worker) apigen.WorkerState {
	switch {
	case w.EndedAt != nil:
		return apigen.WorkerStateEnded
	case w.EndingAt != nil:
		return apigen.WorkerStateEnding
	case w.WorkingAt != nil:
		return apigen.WorkerStateWorking
	}
	return apigen.WorkerStateStarted
}

func (s *Service) workerView(ctx context.Context, w store.Worker) (Worker, error) {
	a, err := s.require(ctx, w.AgentID)
	if err != nil {
		return Worker{}, err
	}
	v := Worker{ID: a.ID.String(), Name: deref(a.AgentName), State: workerState(w), CreatedAt: w.CreatedAt, CreatedBy: w.CreatedBy,
		WorkingAt: w.WorkingAt, EndingAt: w.EndingAt, EndingBy: w.EndingBy, EndingReason: w.EndingReason, HeldBecause: w.HeldBecause,
		LeftOver: w.LeftOver, EndedAt: w.EndedAt, OpenItems: []string{}, WorkspaceID: w.WorkspaceID,
		RunState: enum.Of(apigen.ParseAgentRunState, a.RunState), WaitingSince: a.WaitingSince, LastActivityAt: a.LastActivityAt,
		StartRefusal: a.StartRefusal, Node: nil, RuntimeStatus: nil, Connected: false, Activity: nil}
	if w.EndedAt != nil {
		return v, nil
	}
	claims, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
	if err != nil {
		return Worker{}, err
	}
	for _, c := range claims {
		v.OpenItems = append(v.OpenItems, c.QualifiedID)
	}
	if w.WorkspaceID != nil {
		row, err := s.workspace(ctx, *w.WorkspaceID)
		if err != nil {
			return Worker{}, err
		}
		if row != nil {
			v.Node, v.RuntimeStatus = row.Node, enum.Ptr(apigen.ParseWorkspaceRuntimeStatus, &row.RuntimeStatus)
			v.Connected = s.daemonLive(row.ID)
		}
	}
	if state, ok := s.activity.reportedOf(a); ok {
		v.Activity = enum.Ptr(apigen.ParseAgentActivityState, &state)
	}
	return v, nil
}

// EndWorker asks for the worker's end; tendWorkers does the rest. With force its agent goes now, whatever it
// leaves: for one that does not answer.
func (s *Service) EndWorker(ctx context.Context, id uuid.UUID, reason string, force bool, by string) (Worker, error) {
	w, err := s.changeWorker(ctx, id, func(w *store.Worker) {
		if w.EndingAt == nil {
			w.EndingAt, w.EndingBy, w.EndingReason = ptr(s.now()), &by, trimmed(&reason)
			s.log().Info("the end of a worker was asked for", "agent", id, "by", by, "reason", reason, "force", force)
		}
	})
	if isNoRows(err) {
		return Worker{}, notFound("Worker not found: " + id.String())
	}
	if err != nil {
		return Worker{}, err
	}
	if force && w.EndedAt == nil {
		if w, err = s.forceEnd(context.WithoutCancel(ctx), w, by); err != nil {
			return Worker{}, err
		}
	}
	s.Kick()
	return s.workerView(ctx, w)
}

// forceEnd removes the worker's agent at once and keeps what it leaves. Its workspace follows with the next pass;
// the worktrees are not touched, so they are in the directory that stays on the node for a week.
func (s *Service) forceEnd(ctx context.Context, w store.Worker, by string) (store.Worker, error) {
	a, err := s.require(ctx, w.AgentID)
	if err != nil || a.State == apigen.AgentStateRemoved.String() {
		return w, err
	}
	if left := s.leftBy(ctx, a); left != "" {
		if w, err = s.changeWorker(ctx, a.ID, func(w *store.Worker) { w.LeftOver = &left }); err != nil {
			return w, err
		}
		s.log().Warn("a worker is ended by force and leaves work behind", "agent", a.ID, "workspace", deref(idOf(w.WorkspaceID)), "left", left)
	}
	return w, s.removeWorker(ctx, a.ID, "a worker was ended by force", by)
}

// leftBy is what the worktrees of the agent hold that never reached the git host, "" when that is nothing.
func (s *Service) leftBy(ctx context.Context, a store.AgentWorktree) string {
	if a.WorkspaceID == nil || a.StartedWorkspaceID == nil || s.Daemon == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, forcedCheckWait)
	defer cancel()
	switch answer := s.checkCleanup(ctx, *a.WorkspaceID, a.ID, ptr(true)); {
	case !answer.found && answer.unknownAgent:
		return ""
	case !answer.found:
		return "It is not known what it left: " + answer.detail + "."
	case answer.check.clean:
		return ""
	default:
		return describe(answer.check)
	}
}

// removeWorker is markRemoved, which qits-projects hears as the discard of any agent and takes the open items
// back. An error when the agent is still there.
func (s *Service) removeWorker(ctx context.Context, id uuid.UUID, detail, by string) error {
	s.markRemoved(ctx, id, RemovedDiscarded, false, detail, by)
	a, err := s.require(ctx, id)
	if err == nil && a.State != apigen.AgentStateRemoved.String() {
		err = &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "The worker could not be removed. Try again."}
	}
	return err
}

// changeWorker changes the worker's row, locked.
func (s *Service) changeWorker(ctx context.Context, id uuid.UUID, change func(w *store.Worker)) (w store.Worker, err error) {
	err = s.tx(ctx, func(q *store.Queries) error {
		if w, err = q.LockWorker(ctx, id); err != nil {
			return err
		}
		change(&w)
		return writeWorker(ctx, q, w)
	})
	return w, err
}

func writeWorker(ctx context.Context, q *store.Queries, w store.Worker) error {
	_, err := q.UpdateWorker(ctx, store.UpdateWorkerParams{AgentID: w.AgentID, WorkspaceID: w.WorkspaceID, WorkingAt: w.WorkingAt,
		EndingAt: w.EndingAt, EndingBy: w.EndingBy, EndingReason: w.EndingReason, ToldAt: w.ToldAt, ToldLeft: w.ToldLeft,
		CheckedAt: w.CheckedAt, HeldBecause: w.HeldBecause, LeftOver: w.LeftOver, EndedAt: w.EndedAt})
	return err
}

// tendWorkers takes each worker's life one step on.
func (s *Service) tendWorkers(ctx context.Context) {
	workers, err := s.q.ListLiveWorkers(ctx)
	if err != nil {
		s.warn("workers", err)
		return
	}
	for _, w := range workers {
		s.warn("workers", s.tendWorker(ctx, w))
	}
}

func (s *Service) tendWorker(ctx context.Context, w store.Worker) error {
	a, err := s.require(ctx, w.AgentID)
	if err != nil {
		return err
	}
	if a.State == apigen.AgentStateRemoved.String() {
		return s.closeWorker(ctx, w)
	}
	if w.WorkingAt == nil && a.StartedAt != nil {
		if w, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) { w.WorkingAt = a.StartedAt }); err != nil {
			return err
		}
	}
	if w.EndingAt == nil {
		return nil
	}
	now, by := s.now().Truncate(time.Microsecond), deref(w.EndingBy)
	if w.WorkingAt == nil && a.StartedWorkspaceID == nil {
		if err := s.removeWorker(ctx, a.ID, "a worker was ended before it ever ran", by); err != nil {
			return err
		}
		return s.closeWorker(ctx, w)
	}
	switch a.RunState {
	case apigen.AgentRunStateQueued.String():
		return s.holdWorker(ctx, w, "It waits for a workspace, to hear of its end there.")
	case apigen.AgentRunStateRunning.String():
		switch {
		case a.WorkspaceID == nil || !s.daemonLive(*a.WorkspaceID):
			return s.holdWorker(ctx, w, "Its workspace's daemon is not connected.")
		case a.PendingText != nil || a.SaidID != nil:
			return s.holdWorker(ctx, w, "It has not taken yet what it was told last.")
		case w.ToldAt == nil:
			return s.tellWorker(ctx, w, WorkerHandoverText, nil, "It was told to hand its items over.")
		case !idleAfter(a, *w.ToldAt, now):
			return s.holdWorker(ctx, w, "It is still at work on what it was told for its end.")
		}
	}
	// A STOPPED one hears nothing: what it left decides.
	if w.CheckedAt != nil && w.CheckedAt.Add(workerCheckPause).After(now) && (a.WaitingSince == nil || !a.WaitingSince.After(*w.CheckedAt)) {
		return nil
	}
	if w, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) { w.CheckedAt = &now }); err != nil {
		return err
	}
	// The discard of any agent, with all its rules of what may not be lost.
	err = s.discard(ctx, a, false, by)
	refused, isRefusal := lifecycle.AsRefusal(err)
	switch {
	case err == nil:
		if a, err = s.require(ctx, a.ID); err != nil || a.State != apigen.AgentStateRemoved.String() {
			return err
		}
		return s.closeWorker(ctx, w)
	case !isRefusal:
		return err
	case refused.Code == CodeLeftoverWork && a.RunState == apigen.AgentRunStateRunning.String() && deref(w.ToldLeft) != refused.Message:
		return s.tellWorker(ctx, w, workerLeftoverText(refused.Message), &refused.Message, refused.Message)
	}
	return s.holdWorker(ctx, w, refused.Message)
}

// idleAfter: the agent ended a turn after at, and none has begun since.
func idleAfter(a store.AgentWorktree, at, now time.Time) bool {
	return a.WaitingSince != nil && a.WaitingSince.After(at) &&
		(a.LastActivityAt == nil || !a.LastActivityAt.After(*a.WaitingSince) || !a.LastActivityAt.Add(workerQuiet).After(now))
}

// holdWorker keeps why the worker has not ended yet.
func (s *Service) holdWorker(ctx context.Context, w store.Worker, why string) error {
	why = cut(why, 4000)
	if deref(w.HeldBecause) == why {
		return nil
	}
	s.log().Info("a worker has not ended yet", "agent", w.AgentID, "reason", why)
	_, err := s.changeWorker(ctx, w.AgentID, func(w *store.Worker) { w.HeldBecause = &why })
	return err
}

// tellWorker gives the ending worker its next turn, unless it has one by now. left is the leftover work it is about.
func (s *Service) tellWorker(ctx context.Context, w store.Worker, text string, left *string, held string) error {
	return s.tx(ctx, func(q *store.Queries) error {
		row, err := q.LockWorker(ctx, w.AgentID)
		if err != nil {
			return err
		}
		a, found, err := lockAgent(ctx, q, w.AgentID)
		if err != nil || !found || a.State != apigen.AgentStateActive.String() || a.PendingText != nil || a.SaidID != nil {
			return err
		}
		a.PendingText = &text
		if err := update(ctx, q, a); err != nil {
			return err
		}
		row.ToldAt, row.ToldLeft, row.HeldBecause = ptr(s.now()), left, ptr(cut(held, 4000))
		return writeWorker(ctx, q, row)
	})
}

// closeWorker: the worker's agent is removed; its workspace goes, and then it is ENDED.
func (s *Service) closeWorker(ctx context.Context, w store.Worker) error {
	if w.WorkspaceID != nil {
		row, err := s.activeWorkspace(ctx, *w.WorkspaceID)
		if err != nil {
			return err
		}
		if row != nil {
			if err := s.Lifecycle.Discard(ctx, row.ID, workerEndedResult(w)); err != nil {
				return s.holdWorker(ctx, w, "Its workspace could not be discarded: "+err.Error())
			}
		}
	}
	_, err := s.changeWorker(ctx, w.AgentID, func(w *store.Worker) {
		now := s.now()
		if w.EndingAt == nil { // removed by another way than its end
			w.EndingAt, w.EndingBy = &now, ptr(provisionFailedBy)
		}
		w.EndedAt, w.HeldBecause = &now, nil
	})
	if err == nil {
		s.log().Info("a worker ended", "agent", w.AgentID, "workspace", deref(idOf(w.WorkspaceID)))
	}
	return err
}

func workerEndedResult(w store.Worker) string {
	if why := strings.TrimSpace(deref(w.EndingReason)); why != "" {
		return "Its worker ended: " + why
	}
	return "Its worker ended."
}

// workerSlotFor is the QUEUED worker's own workspace, a new one when it has none. One that failed before the
// worker ran there holds nothing and is discarded first.
func (s *Service) workerSlotFor(ctx context.Context, a store.AgentWorktree) *int64 {
	w, err := s.q.GetWorker(ctx, a.ID)
	if err != nil {
		s.warn("place", err)
		return nil
	}
	if w.WorkspaceID != nil {
		row, err := s.activeWorkspace(ctx, *w.WorkspaceID)
		if err != nil {
			s.warn("place", err)
			return nil
		}
		if row != nil {
			if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || mayHoldWorktree(a, row.ID) {
				return &row.ID
			}
			if err := s.Lifecycle.Discard(ctx, row.ID, "It failed to start; its worker gets another workspace."); err != nil {
				s.log().Warn("a worker's failed workspace could not be discarded; the worker stays queued", "agent", a.ID, "workspace", row.ID, "error", err)
				return nil
			}
		}
	}
	made, err := s.Lifecycle.CreateWorkerSlot(ctx, a.Repository().Key(), a.ID)
	if err != nil {
		s.log().Warn("could not create a workspace for a worker; it stays queued", "agent", a.ID, "error", err)
		return nil
	}
	return &made.ID
}

// reconcileWorkerClaims makes good what a missed event left of the workers' items and Git refs.
func (s *Service) reconcileWorkerClaims(ctx context.Context) {
	workers, err := s.q.ListLiveWorkers(ctx)
	if err != nil {
		s.warn("worker claims", err)
		return
	}
	for _, w := range workers {
		a, found, err := s.getAgent(ctx, w.AgentID)
		if err != nil || !found || a.State != apigen.AgentStateActive.String() {
			s.warn("worker claims", err)
			continue
		}
		changed, err := s.settleStandingClaims(ctx, a, "", "")
		if err != nil {
			s.log().Warn("a worker's claims could not be settled", "agent", a.ID, "name", deref(a.AgentName), "error", err)
			continue
		}
		refs, err := s.standingRefs(ctx, a.ID)
		if err != nil {
			s.warn("worker claims", err)
		} else if !sameGitRefsJSON(a.GitRefs, refs) {
			s.syncStandingAgentByID(ctx, a.ID) // nothing while it holds no token
		}
		if changed {
			s.bringWorktrees(ctx, a.ID, nil)
		}
	}
	if len(workers) > 0 {
		s.Kick()
	}
}
