package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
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
	// busyPause is between two looks at a worker whose harness is being stopped.
	busyPause = 500 * time.Millisecond
)

// An end by force has to succeed, so what it asks the daemon is bounded. qits-projects waits 45 s for it, and of two
// workers of one workspace that end at once one is looked at twice.
var (
	// forcedLook is for one look at what the worker leaves, with the stop of its harness. The daemon alone asks the
	// origins for up to 15 s.
	forcedLook = 20 * time.Second
	// forcedStop is the part of it for the stop: the daemon kills a harness after 2 s and answers within 6 s.
	forcedStop = 8 * time.Second
)

// WorkerHandoverText is the last turn of a worker: whoever takes its items on has nothing but them.
const WorkerHandoverText = "You are being ended, and another agent takes your work items on. It gets neither this session nor " +
	"this workspace, only the items. Start nothing new. First push everything: every commit of every repository, and what is " +
	"not committed on the item's branch. Then write a comment on each item you hold (`qits work list --assigned-to-me`): what is " +
	"done and what is live, what is left and the very next step, what it waits for (release requests, CI runs, answers), its " +
	"branches in each repository, what you put or changed outside Git, and what you tried that did not work. What is true beyond " +
	"one item belongs in your memory files. Do not give the items back. Cancel your open waits, stop your subagents once they " +
	"have pushed, and end your turn when all of that is done."

// agyCancelGoalHint is appended to closing/handover prompts for Antigravity, where the daemon cannot clear /goal (qits-5987).
const agyCancelGoalHint = " If you have an active goal, cancel it (do not complete it) once handover is done, then end your turn."

func workerHandoverText(harness string) string {
	if harness == apigen.AgentHarnessAgy.String() {
		return WorkerHandoverText + agyCancelGoalHint
	}
	return WorkerHandoverText
}

// workerLeftoverText tells an ending worker what its worktrees still hold.
func workerLeftoverText(what string) string {
	return "You are being ended, but you cannot go yet. " + what + " Push it to the branch of its item, or remove it if nobody " +
		"needs it and say so on the item. Then end your turn; it is checked again."
}

func isWorker(a store.AgentWorktree) bool { return a.Kind == apigen.AgentKindWorker.String() }

// reconcileWorkerMemoryForAgent triggers a live container memory check for agentID when it is a live worker
// with an active workspace (qits-5866).
func (s *Service) reconcileWorkerMemoryForAgent(ctx context.Context, agentID uuid.UUID) {
	if s.Lifecycle == nil {
		return
	}
	w, err := s.q.GetWorker(ctx, agentID)
	if err != nil || w.EndedAt != nil || w.WorkspaceID == nil {
		return
	}
	s.Lifecycle.ReconcileWorkerMemory(ctx, *w.WorkspaceID)
}

// heldBy are the work items a named agent holds; a worker's name alone makes none its own.
func (s *Service) heldBy(ctx context.Context, a store.AgentWorktree) ([]WorkItem, error) {
	if isWorker(a) {
		return s.Projects.ListHeldWork(ctx, a.ID)
	}
	return s.Projects.ListAssignedWork(ctx, deref(a.ProjectSlug), a.ID, deref(a.AgentName))
}

// Worker is one of GET /workspaces/api/workers.
type Worker = apigen.Worker

// CreateWorker makes a worker, which is placed and started after that. prompt is its first turn. key, when it is
// not "", names the request: sent again, it is answered with the worker that it made. perWorkspace is how many workers
// may share a workspace (shared_workers.go). harness is what it runs, for as long as it lives; the zero one is CLAUDE.
// perWorker (1..50, or 0 when omitted) is the initial work-item target captured for memory scaling (qits-5866).
func (s *Service) CreateWorker(ctx context.Context, prompt, key, by string, perWorkspace int, harness apigen.AgentHarness, perWorker ...int) (Worker, error) {
	if w, found, err := s.requestedWorker(ctx, key); err != nil || found {
		return w, err
	}
	if !s.Settings.Workers {
		return Worker{}, conflict(CodeWorkersOff, "This service creates no workers: QITS_WORKSPACES_WORKERS_ENABLED is off.")
	}
	// One at a time: the next one counts this one's room.
	s.workerLock.Lock()
	defer s.workerLock.Unlock()
	if w, found, err := s.requestedWorker(ctx, key); err != nil || found {
		return w, err // it came twice at once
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
	if harness.IsZero() {
		harness = apigen.AgentHarnessClaude
	}
	var w store.Worker
	var initialPerWorker, initialMemoryMb *int32
	if len(perWorker) > 0 && perWorker[0] > 0 {
		v := int32(perWorker[0])
		initialPerWorker = &v
	}
	if s.WorkerMemoryMb > 0 {
		v := int32(s.WorkerMemoryMb)
		initialMemoryMb = &v
	}
	initialPrompt := trimmed(&prompt)
	if initialPrompt != nil {
		wrapped := notify.WrapNotification(*initialPrompt)
		initialPrompt = &wrapped
	}
	now := s.now().Truncate(time.Microsecond)
	insert := func(q *store.Queries) error {
		a, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{ID: uuid.Must(uuid.NewV7()), RepositoryID: wrapper.RepositoryID,
			RepositoryProject: project, RepositoryName: name, Surface: ptr(DefaultStandingSurface), Description: ptr(workerDescription),
			Harness: harness.String(), CreatedAt: now, PendingText: initialPrompt})
		if err != nil {
			return err
		}
		w, err = q.InsertWorker(ctx, store.InsertWorkerParams{
			AgentID:          a.ID,
			CreatedAt:        now,
			CreatedBy:        by,
			RequestKey:       trimmed(&key),
			InitialPerWorker: initialPerWorker,
			InitialMemoryMb:  initialMemoryMb,
		})
		return err
	}
	joined, err := s.joinWorkspace(ctx, perWorkspace, insert, func() uuid.UUID { return w.AgentID })
	if err == nil && !joined {
		if err := s.workerFits(ctx, wrapper.Key()); err != nil {
			return Worker{}, err
		}
		err = s.tx(ctx, insert)
	}
	if uniqueViolation(err) { // another instance of this service had the request at the same time
		if w, found, err := s.requestedWorker(ctx, key); err != nil || found {
			return w, err
		}
	}
	if err != nil {
		return Worker{}, err
	}
	s.log().Info("a worker was created", "agent", w.AgentID, "harness", harness, "by", by, "shares", joined)
	s.Kick()
	if joined {
		if w, err = s.q.GetWorker(ctx, w.AgentID); err != nil {
			return Worker{}, err
		}
	}
	return s.workerView(ctx, w)
}

// requestedWorker is the worker that the request made.
func (s *Service) requestedWorker(ctx context.Context, key string) (v Worker, found bool, _ error) {
	if trimmed(&key) == nil {
		return v, false, nil
	}
	w, err := s.q.GetWorkerByRequestKey(ctx, strings.TrimSpace(key))
	if isNoRows(err) {
		return v, false, nil
	}
	if err == nil {
		v, err = s.workerView(ctx, w)
	}
	return v, err == nil, err
}

func projectsUnread(why string) error {
	return &lifecycle.Refusal{Status: http.StatusServiceUnavailable,
		Message: "The platform's wrapper repository could not be read (" + why + "); no worker was created. Try again."}
}

// workerFits refuses a worker that no node has room for, or whose workspace would not be filled. The room of those
// that are not up yet is taken.
func (s *Service) workerFits(ctx context.Context, repositoryID string) error {
	room, err := s.Lifecycle.WorkerRoom(ctx, repositoryID)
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
	if int64(room) <= coming {
		return conflict(codeNoSpace, "No node has room for another worker: "+itoa(int64(room))+" more can start, and "+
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
	v := Worker{ID: a.ID.String(), Name: deref(a.AgentName), Harness: harnessOrDefault(a.Harness), HarnessPinned: a.HarnessPinned, State: workerState(w), CreatedAt: w.CreatedAt, CreatedBy: w.CreatedBy,
		WorkingAt: w.WorkingAt, EndingAt: w.EndingAt, EndingBy: w.EndingBy, EndingReason: w.EndingReason, HeldBecause: w.HeldBecause,
		LeftOver: w.LeftOver, EndedAt: w.EndedAt, OpenItems: []string{}, WorkspaceID: w.WorkspaceID,
		RunState: enum.Of(apigen.ParseAgentRunState, a.RunState), WaitingSince: a.WaitingSince, LastActivityAt: a.LastActivityAt,
		StartRefusal: a.StartRefusal, Node: nil, RuntimeStatus: nil, Connected: false, Activity: nil, WaitsForQuota: quotaWaitView(a),
		InitialMemoryMb: w.InitialMemoryMb, MemoryMb: nil, MemoryTargetMb: nil, OomKills: nil, LastOomMemoryMb: nil, LastOomAt: nil}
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
	if grants, err := s.q.ListActiveGrantsByAgent(ctx, a.ID); err == nil && len(grants) > 0 && grants[0].GrantedMb != nil {
		v.MemoryGrantMb = grants[0].GrantedMb
		v.MemoryGrantItem = ptr(grants[0].ItemQualifiedID)
	} else if err != nil {
		return Worker{}, err
	}
	if w.WorkspaceID != nil {
		row, err := s.workspace(ctx, *w.WorkspaceID)
		if err != nil {
			return Worker{}, err
		}
		if row != nil {
			v.Node, v.RuntimeStatus = row.Node, enum.Ptr(apigen.ParseWorkspaceRuntimeStatus, &row.RuntimeStatus)
			v.Connected = s.daemonLive(row.ID)
			v.MemoryMb = row.ContainerMemoryMb
			v.MemoryTargetMb = row.ContainerMemoryTargetMb
			v.OomKills = row.OomKills
			v.LastOomMemoryMb = row.LastOomMemoryMb
			v.LastOomAt = row.LastOomAt
			if a.State == apigen.AgentStateActive.String() && row.RuntimeStatus == apigen.WorkspaceRuntimeStatusFailed.String() &&
				!mayHoldWorktree(a, row.ID) && s.othersWorkedIn(ctx, a.ID, row.ID) { // see workerSlotFor
				v.StartRefusal = ptr("Its workspace failed to start" + inBrackets(row.RuntimeError) + ". It holds the work of another worker, so it is not " +
					"replaced: this worker waits until the other one is started again or has ended.")
			}
		}
	}
	if state, ok := s.reportedOf(a); ok {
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

// forceEnd removes the worker's agent and keeps what it leaves. Its harness is stopped first: a daemon does not look at the
// whole workspace for one that is at work. Its workspace follows with the next pass; the worktrees are not touched, so they
// are in the directory that stays on the node for a week.
func (s *Service) forceEnd(ctx context.Context, w store.Worker, by string) (store.Worker, error) {
	a, err := s.require(ctx, w.AgentID)
	if err != nil || a.State == apigen.AgentStateRemoved.String() {
		return w, err
	}
	defer s.keepFromPass(a.ID)() // which would start a stopped worker again, to hand its items over
	for {
		left, ownPart := s.leftBy(ctx, a)
		if left != "" {
			left += s.whereItStays(ctx, a.ID, *a.WorkspaceID)
			if w, err = s.changeWorker(ctx, a.ID, func(w *store.Worker) { w.LeftOver = &left }); err != nil {
				return w, err
			}
			s.log().Warn("a worker is ended by force and leaves work behind", "agent", a.ID, "workspace", deref(idOf(w.WorkspaceID)), "left", left)
		}
		var may mayRemove
		if ownPart {
			may = s.othersGoOn
		}
		// Refused when the others were ended meanwhile: then it answers for the whole workspace.
		if refused, err := s.removeWorker(ctx, a.ID, endedDetail("a worker was ended by force", w), by, may); err != nil || !refused {
			return w, err
		}
	}
}

// whereItStays says how long somebody can still save what an ended worker left, "" when that is not known.
func (s *Service) whereItStays(ctx context.Context, id uuid.UUID, rowID int64) string {
	// Not whether the others answer for it: one that never started does not, but the workspace goes on for it.
	shares, err := s.sharesWorkspace(ctx, id, rowID)
	if err != nil {
		return ""
	}
	if shares {
		return " Its files stay in the workspace, in which other workers go on."
	}
	d, err := s.q.FindUsedWorkspaceDirectory(ctx, rowID)
	if err != nil { // also when it has a volume, which goes with it
		return ""
	}
	return " The workspace's directory stays on the node " + d.Node + " for a week."
}

// stopForced stops the harness of a worker that is ended by force, and nobody else's. Its row is STOPPED first, or the
// scheduler would start it again. It announces nothing: the removal follows at once. When the stop fails, the
// look that follows says so.
func (s *Service) stopForced(ctx, bounded context.Context, a store.AgentWorktree) {
	err := s.tx(ctx, func(q *store.Queries) error {
		row, err := lockedLive(ctx, q, a.ID)
		if err != nil || row.RunState == apigen.AgentRunStateStopped.String() {
			return err
		}
		row.RunState = apigen.AgentRunStateStopped.String()
		unplaced(&row)
		return update(ctx, q, row)
	})
	if err != nil {
		s.warn("workers", err)
		return
	}
	s.forget(a.ID)
	bounded, cancel := context.WithTimeout(bounded, forcedStop)
	defer cancel()
	if o := s.yieldOn(bounded, *a.WorkspaceID, a.ID); o != outcomeOK {
		s.log().Warn("the harness of a worker that is ended by force was not stopped", "agent", a.ID, "workspace", *a.WorkspaceID, "outcome", o)
	}
}

// onceIdle asks look again while the worker's harness is at work, as long as ctx lasts.
func onceIdle(ctx context.Context, look func() (cleanupAnswer, error)) (cleanupAnswer, error) {
	var busy *cleanupAnswer
	for {
		answer, err := look()
		if busy != nil && ctx.Err() != nil {
			return *busy, nil // rather than that the time was over
		}
		if err != nil || !answer.check.busy {
			return answer, err
		}
		busy = &answer
		select {
		case <-ctx.Done():
			return answer, nil
		case <-time.After(busyPause):
		}
	}
}

// leftBy stops the agent's harness and is what its worktrees hold that never reached the git host, "" when that is
// nothing. ownPart: only its own was looked at, as others answer for the rest of the workspace.
func (s *Service) leftBy(ctx context.Context, a store.AgentWorktree) (left string, ownPart bool) {
	if a.WorkspaceID == nil || a.StartedWorkspaceID == nil || s.Daemon == nil {
		return "", false
	}
	shares, err := s.othersAnswer(ctx, s.q, a.ID, *a.WorkspaceID)
	if err != nil {
		return "It is not known what it left: " + err.Error() + ".", false
	}
	bounded, cancel := context.WithTimeout(ctx, forcedLook)
	defer cancel()
	s.stopForced(ctx, bounded, a)
	answer, err := onceIdle(bounded, func() (cleanupAnswer, error) {
		if shares {
			return s.checkOwnPart(bounded, a)
		}
		return s.checkCleanup(bounded, *a.WorkspaceID, a.ID, ptr(true)), nil
	})
	if err != nil {
		return "It is not known what it left: " + err.Error() + ".", shares
	}
	switch {
	case !answer.found && !answer.unknownAgent:
		return "It is not known what it left: " + answer.detail + ".", shares
	case answer.found && !answer.check.clean:
		return describe(answer.check) + ".", shares
	case !answer.check.whole || (shares && answer.check.cut):
		return "It is not known what it left: " + notWhole(answer) + ".", shares
	default:
		return "", shares
	}
}

// removeWorker is markRemoved, which qits-projects hears as the discard of any agent and takes the open items
// back. An error when the agent is still there, unless may refused.
func (s *Service) removeWorker(ctx context.Context, id uuid.UUID, detail, by string, may mayRemove) (refused bool, err error) {
	if s.markRemovedWhen(ctx, id, RemovedDiscarded, false, detail, by, may) {
		return true, nil
	}
	a, err := s.require(ctx, id)
	if err == nil && a.State != apigen.AgentStateRemoved.String() {
		err = &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "The worker could not be removed. Try again."}
	}
	return false, err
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
		CheckedAt: w.CheckedAt, HeldBecause: w.HeldBecause, LeftOver: w.LeftOver, AnnouncedAt: w.AnnouncedAt, EndedAt: w.EndedAt})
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
	if s.isChecking(w.AgentID) {
		return nil // what the check finds decides
	}
	a, err := s.require(ctx, w.AgentID)
	if err != nil {
		return err
	}
	if a.State == apigen.AgentStateRemoved.String() {
		return s.closeRemoved(ctx, w, a)
	}
	if w.WorkingAt == nil && a.StartedAt != nil && (!agyWithoutPerson(a) || s.hasShownLife(a)) {
		if w, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) { w.WorkingAt = a.StartedAt }); err != nil {
			return err
		}
	}
	if w.EndingAt == nil {
		return nil
	}
	now, by := s.now().Truncate(time.Microsecond), deref(w.EndingBy)
	if w.WorkingAt == nil && a.StartedWorkspaceID == nil {
		// It has nothing to answer for: whoever left the workspace before it was checked for all of it (othersAnswer).
		if refused, err := s.removeWorker(ctx, a.ID, endedDetail("a worker was ended before it ever ran", w), by, neverStarted); err != nil || refused {
			return err
		}
		return s.closeWorker(ctx, w)
	}
	own, err := s.workspaceOf(ctx, w)
	if err != nil {
		return err
	}
	if own == nil { // no new one only to hear of its end
		if w, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) {
			w.LeftOver = ptr("Its workspace was gone before its end, so it is not known what it left there, nor did it hand its items over.")
		}); err != nil {
			return err
		}
		if _, err := s.removeWorker(ctx, a.ID, endedDetail("a worker was ended whose workspace is gone", w), by, nil); err != nil {
			return err
		}
		return s.closeWorker(ctx, w)
	}
	switch a.RunState {
	case apigen.AgentRunStateStopped.String():
		holds, err := s.q.ListOpenStandingClaimsByAgent(ctx, a.ID)
		if err != nil {
			return err
		}
		if len(holds) > 0 { // its successor has nothing but the items, so it has to write on them
			if _, err := s.Restart(ctx, a.ID, by); err != nil {
				return s.holdWorker(ctx, w, "It is stopped, and could not be started to hand its items over: "+err.Error())
			}
			return s.holdWorker(ctx, w, "It was stopped, and is started to hand its items over.")
		}
	case apigen.AgentRunStateQueued.String():
		return s.holdWorker(ctx, w, "It waits for a workspace, to hear of its end there.")
	case apigen.AgentRunStateRunning.String():
		switch {
		case waitsForQuota(a):
			return s.holdWorker(ctx, w, "It waits for "+quotaLabel(a)+", and hands its items over after that.")
		case a.WorkspaceID == nil || !s.daemonLive(*a.WorkspaceID):
			return s.holdWorker(ctx, w, "Its workspace's daemon is not connected.")
		case !s.isStarted(a.ID) && (w.ToldAt == nil || !idleAfter(a, *w.ToldAt, now)):
			return s.holdWorker(ctx, w, cmp.Or(deref(a.StartRefusal), "Its harness is not started."))
		case w.WorkingAt == nil && neverBegan(a):
			// It hears nothing and has nothing to hand over: what the workspace holds decides.
		case a.PendingText != nil || a.SaidID != nil:
			return s.holdWorker(ctx, w, cmp.Or(deref(a.StartRefusal), "It has not taken yet what it was told last."))
		case w.ToldAt == nil || (a.StartedAt != nil && a.StartedAt.After(*w.ToldAt)):
			// Also when its harness was started again since: a turn that died with the last one is not taken up.
			return s.tellWorker(ctx, w, workerHandoverText(a.Harness), nil, "It was told to hand its items over.")
		case !idleAfter(a, *w.ToldAt, now):
			return s.holdWorker(ctx, w, "It is still at work on what it was told for its end.")
		}
	}
	// A STOPPED one that holds nothing has nothing to hand over: what it left decides.
	if w.CheckedAt != nil && w.CheckedAt.Add(workerCheckPause).After(now) && (a.WaitingSince == nil || !a.WaitingSince.After(*w.CheckedAt)) {
		return nil
	}
	if w, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) { w.CheckedAt = &now }); err != nil {
		return err
	}
	s.besideThePass(a.ID, func(ctx context.Context) error { return s.checkWorker(ctx, w, a, by) })
	return nil
}

// besideThePass does what asks the worker's daemon, which may take 30 s to answer: every other agent waits for the end
// of the pass. Until it is done tendWorker leaves the worker alone.
func (s *Service) besideThePass(id uuid.UUID, do func(ctx context.Context) error) {
	release := s.keepFromPass(id)
	base, st := s.background(), s.state()
	st.starts.Add(1)
	go func() {
		defer st.starts.Add(-1)
		defer s.Kick()
		defer release()
		defer func() { // the pass, which recovers for its steps, does not cover this one
			if r := recover(); r != nil {
				s.log().Warn("the check of a worker failed", "agent", id, "panic", r)
			}
		}()
		s.warn("workers", do(base))
	}()
}

// keepFromPass has tendWorker leave the worker alone until release. An end by force can be beside a check.
func (s *Service) keepFromPass(id uuid.UUID) (release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checking[id]++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.checking[id]--; s.checking[id] <= 0 {
			delete(s.checking, id)
		}
	}
}

func (s *Service) isChecking(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checking[id] > 0
}

// checkWorker ends the idle worker unless it leaves something. That is the discard of any agent, with all its rules of
// what may not be lost.
func (s *Service) checkWorker(ctx context.Context, w store.Worker, a store.AgentWorktree, by string) error {
	answer, err := s.mayDiscard(ctx, a, false)
	refused, isRefusal := lifecycle.AsRefusal(err)
	switch {
	case err == nil:
		// The passes went on meanwhile, so it may have begun a turn, or been ended by force.
		is, err := s.require(ctx, a.ID)
		if err != nil || is.State != a.State || is.RunState != a.RunState || !sameTime(is.WaitingSince, a.WaitingSince) ||
			neverBegan(is) != neverBegan(a) || (!neverBegan(a) && (is.PendingText != nil || is.SaidID != nil)) {
			return err
		}
		s.discardNow(ctx, a, answer, endedDetail("a worker was ended in order", w), by)
		if a, err = s.require(ctx, a.ID); err != nil || a.State != apigen.AgentStateRemoved.String() {
			return err
		}
		return s.closeWorker(ctx, w)
	case !isRefusal:
		return err
	case refused.Code == CodeLeftoverWork && a.RunState == apigen.AgentRunStateRunning.String() && !neverBegan(a) && deref(w.ToldLeft) != refused.Message:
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
	text = notify.WrapNotification(text)
	return s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, w.AgentID) // before the worker, as markRemoved does
		if err != nil || !found || a.State != apigen.AgentStateActive.String() || a.PendingText != nil || a.SaidID != nil {
			return err
		}
		row, err := q.LockWorker(ctx, w.AgentID)
		if err != nil || !sameTime(row.ToldAt, w.ToldAt) { // another instance of this service told it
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

// closeWorker: the worker's agent is removed; once that is published its workspace goes, unless others go on in it, and
// then it is ENDED.
func (s *Service) closeWorker(ctx context.Context, w store.Worker) error {
	a, err := s.require(ctx, w.AgentID)
	if err != nil {
		return err
	}
	endedGrants := s.endWorkerMemoryForAgent(ctx, w.AgentID, "worker ended")
	if err := s.announceRemoval(ctx, w.AgentID); err != nil {
		return s.holdWorker(ctx, w, "Its removal could not be published, by which its items go back: "+err.Error())
	}
	// The agent's own too, should it be in another one.
	for i, id := range []*int64{w.WorkspaceID, a.WorkspaceID} {
		if id == nil || (i > 0 && sameInt(id, w.WorkspaceID)) {
			continue
		}
		row, err := s.activeWorkspace(ctx, *id)
		if err != nil {
			return err
		}
		if row != nil {
			// Once none goes on there, none can join it any more: ListWorkerPlaces.
			if others, err := s.sharesWorkspace(ctx, a.ID, row.ID); err != nil {
				return err
			} else if others {
				if why := s.stopLeaving(ctx, a, *row); why != "" {
					return s.holdWorker(ctx, w, why)
				}
				if endedGrants && s.Lifecycle != nil {
					s.Lifecycle.ReconcileWorkerMemory(ctx, row.ID)
				}
				continue
			}
			if err := s.discardWorkerSlot(ctx, *row, workerEndedResult(w)); err != nil {
				return s.holdWorker(ctx, w, "Its workspace could not be discarded: "+err.Error())
			}
		}
	}
	_, err = s.changeWorker(ctx, w.AgentID, func(w *store.Worker) {
		now := s.now()
		if w.EndingAt == nil { // removed by another way than its end
			w.EndingAt, w.EndingBy = &now, ptr(provisionFailedBy)
		}
		w.EndedAt, w.HeldBecause = &now, nil
	})
	s.mu.Lock()
	delete(s.leaving, w.AgentID)
	s.mu.Unlock()
	if err == nil {
		s.log().Info("a worker ended", "agent", w.AgentID, "workspace", deref(idOf(w.WorkspaceID)))
	}
	return err
}

// keepRemoval keeps the worker's AgentRemoved with its removal, until announceRemoval has published it.
func keepRemoval(ctx context.Context, q *store.Queries, id uuid.UUID, event *Removed) error {
	raw, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return q.KeepWorkerRemoval(ctx, store.KeepWorkerRemovalParams{AgentID: id, RemovedEvent: string(raw)})
}

// announceRemoval publishes the AgentRemoved of a removed worker, unless it is out. Two instances of this service
// may both do it: whoever hears it twice finds nothing left to take back.
func (s *Service) announceRemoval(ctx context.Context, id uuid.UUID) error {
	w, err := s.q.GetWorker(ctx, id)
	if err != nil || w.AnnouncedAt != nil {
		return err
	}
	a, err := s.require(ctx, id)
	if err != nil {
		return err
	}
	event := &Removed{AgentID: id.String(), WorkspaceID: idOf(a.WorkspaceID), RepositoryID: deref(a.RepositoryID), Reason: RemovedDiscarded,
		DiscardedBy: deref(w.EndingBy)}
	if w.RemovedEvent != nil {
		if err := json.Unmarshal([]byte(*w.RemovedEvent), event); err != nil {
			return err
		}
	}
	at := s.now()
	if a.RemovedAt != nil {
		at = *a.RemovedAt
	}
	if err := s.publish(ctx, EventRemoved, at, a.Repository().Key(), "", event); err != nil {
		return err
	}
	_, err = s.changeWorker(context.WithoutCancel(ctx), id, func(w *store.Worker) { w.AnnouncedAt = ptr(s.now()) })
	return err
}

// workspaceOf is the worker's workspace, nil when it has none any more.
func (s *Service) workspaceOf(ctx context.Context, w store.Worker) (*store.Workspace, error) {
	if w.WorkspaceID == nil {
		return nil, nil
	}
	return s.activeWorkspace(ctx, *w.WorkspaceID)
}

// workerCrashed counts a harness of the worker that died unasked. The first is started again at once, each further
// one after a longer pause (again), until one lived for UnaskedExitWindow.
func (s *Service) workerCrashed(a store.AgentWorktree, now time.Time) backoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	before, crashed := s.crashes[a.ID]
	next := backoff{times: 1, notBefore: now}
	if crashed && (a.StartedAt == nil || a.StartedAt.Add(s.Settings.UnaskedExitWindow).After(now)) {
		next = again(before, now)
	}
	s.crashes[a.ID] = next
	return next
}

func (s *Service) pausesAfterCrash(id uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.crashes[id].notBefore.After(s.now())
}

func crashText(pause backoff, stoppedBy string, exitCode *int) string {
	how := stoppedBy
	if exitCode != nil {
		how += ", exit code " + itoa(int64(*exitCode))
	}
	return "Its harness died " + itoa(int64(pause.times)) + " times in a row (" + how + "); it is started again after " + instant(pause.notBefore) + "."
}

// discardWorkerSlot ends the workspace of workers and announces that, as removeEmptyWorkspaces does. Of two that try at
// once only one succeeds, so it is said once.
func (s *Service) discardWorkerSlot(ctx context.Context, row store.Workspace, result string) error {
	if err := s.Lifecycle.Discard(ctx, row.ID, result); err != nil {
		return err
	}
	s.Lifecycle.AnnounceRemoved(context.WithoutCancel(ctx), row.ID, row.Repository().Key(), lifecycle.RemovedNoAgentLeft)
	return nil
}

// endedDetail is what AgentRemoved says of a worker that was ended: how, and why whoever asked for it did.
func endedDetail(how string, w store.Worker) string {
	if why := strings.TrimSpace(deref(w.EndingReason)); why != "" {
		return how + ": " + why
	}
	return how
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
	row, err := s.workspaceOf(ctx, w)
	if err != nil {
		s.warn("place", err)
		return nil
	}
	if row == nil && w.EndingAt != nil {
		return nil // tendWorkers closes it
	}
	if row != nil {
		if row.RuntimeStatus != apigen.WorkspaceRuntimeStatusFailed.String() || mayHoldWorktree(a, row.ID) {
			return &row.ID
		}
		if s.holdsForDaemon(*row) {
			return nil
		}
		if s.othersWorkedIn(ctx, a.ID, row.ID) {
			return nil // it is started again for them, and this one waits for it
		}
		if err := s.discardWorkerSlot(ctx, *row, "It failed to start; its worker gets another workspace."); err != nil {
			s.log().Warn("a worker's failed workspace could not be discarded; the worker stays queued", "agent", a.ID, "workspace", row.ID, "error", err)
			return nil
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
		s.sessionNameDue(a.ID)
		if _, err := s.settleStandingClaims(ctx, a, "", ""); err != nil {
			s.log().Warn("a worker's claims could not be settled", "agent", a.ID, "name", deref(a.AgentName), "error", err)
			continue
		}
		refs, err := s.standingRefs(ctx, a.ID)
		if err != nil {
			s.warn("worker claims", err)
		} else if !sameGitRefsJSON(a.GitRefs, refs) {
			s.syncStandingAgentByID(ctx, a.ID) // nothing while it holds no token
		}
	}
	if len(workers) > 0 {
		s.Kick()
	}
}
