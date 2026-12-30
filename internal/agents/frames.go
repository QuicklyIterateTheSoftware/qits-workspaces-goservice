package agents

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workids"
)

// The causes relayed to qits-projects with an agent-waiting report.
const (
	causeRemoved     = "AgentRemoved"
	causeStaleIdle   = "StaleIdle"
	causeHarnessDied = "HarnessDied"
	causeWait        = "Wait"
	harnessEndCauses = "SessionEnd Killed OomKilled KILLED OOM_KILLED"
	sigkillExitCode  = 137
	maxFrameText     = 500
)

// Listener is the daemonhost.Listener of the agent machinery: what the
// daemons report of their agents. It runs on the socket's read goroutine:
// it keeps the activity in memory and hands the rest to the sink.
func (s *Service) Listener() daemonhost.Listener { return frames{s} }

type frames struct{ s *Service }

func (f frames) DaemonConnected(i daemonhost.Info) {
	f.s.daemonConnected(i)
	f.s.sink.submit(func(ctx context.Context) { f.s.onDaemonConnection(i.WorkspaceID) })
}

func (f frames) DaemonDisconnected(rowID int64) {
	f.s.activity.drop(rowID)
	f.s.daemonGone(rowID)
	f.s.sink.submit(func(ctx context.Context) { f.s.onDaemonConnection(rowID) })
}

func (f frames) DaemonFrame(rowID int64, m daemonproto.Message) {
	switch m := m.(type) {
	case daemonproto.AgentActivity:
		f.s.onActivityFrame(rowID, m)
	case daemonproto.AgentBranchPushed:
		agentID, repo, branch := daemonproto.V(m.AgentID), daemonproto.V(m.Repository), daemonproto.V(m.Branch)
		sha, project := nonBlank(m.SHA), daemonproto.V(m.ProjectSlug)
		f.s.sink.submit(func(ctx context.Context) { f.s.onBranchPushed(ctx, rowID, agentID, project, repo, branch, sha) })
	case daemonproto.AgentPushRefused:
		f.s.sink.submit(func(ctx context.Context) { f.s.onPushRefused(ctx, rowID, m) })
	case daemonproto.AgentHarnessExit:
		if m.AgentID == nil {
			return
		}
		f.s.sink.submit(func(ctx context.Context) { f.s.onHarnessExited(ctx, rowID, m) })
	}
}

// onActivityFrame is Java's onAgentActivity: the agent's frame goes to the
// sink, a kill is recorded on the row, and the rollup is kept.
func (s *Service) onActivityFrame(rowID int64, m daemonproto.AgentActivity) {
	agentID := strings.TrimSpace(daemonproto.V(m.AgentID))
	state, command := daemonproto.V(m.State), daemonproto.V(m.CommandID)
	flipped := false
	if knownState(state) && command != "" {
		// First, because what is done with the frame asks for the agent's state.
		var awaiting *bool
		if m.AwaitingInput != nil {
			awaiting = ptr(*m.AwaitingInput)
		}
		if s.activity.isOutdated(rowID, cut(command, 200), cut(agentID, 64), m.At) {
			agentID = "" // the command's alone, not the agent's any more
		}
		said, background := state, m.BackgroundWork != nil && *m.BackgroundWork
		if m.UsageLimit != nil && state != apigen.AgentActivityStateEnded.String() {
			// A notice of a subagent begins no turn: it stands until the reset (usage_limit.go).
			said, background, awaiting = apigen.AgentActivityStateIdle.String(), false, ptr(true)
		}
		of := cut(agentID, 64)
		if s.saidOfEnded(agentID, nonBlank(m.SessionID), command) {
			of = "" // likewise
		}
		flipped = s.activity.record(rowID, cut(command, 200), of, said, daemonproto.V(m.HookEvent), background, awaiting, dialogSinceOf(m), m.At,
			limitFrameOf(m).failed)
	}
	if agentID != "" {
		asked := s.daemonSeen(rowID).takesIDs // such a daemon says itself what was taken
		s.sink.submit(func(ctx context.Context) {
			s.onActivity(ctx, rowID, agentID, asked, m.AwaitingInput, nonBlank(m.SessionID), daemonproto.V(m.HookEvent), command, m.At, limitFrameOf(m))
		})
	}
	if !knownState(state) {
		return
	}
	hook := daemonproto.V(m.HookEvent)
	oom := hook == daemonproto.EventOomKilled
	killed := state == apigen.AgentActivityStateEnded.String() && (oom || hook == daemonproto.EventKilled)
	if killed || state == apigen.AgentActivityStateBusy.String() {
		s.sink.submit(func(ctx context.Context) { s.recordKill(ctx, rowID, killed, oom, cut(command, 200)) })
	}
	if flipped {
		s.activityFlipped(rowID)
	}
}

// dialogSinceOf is the frame's dialogSince, zero for none.
func dialogSinceOf(m daemonproto.AgentActivity) time.Time {
	if m.DialogSince == nil || *m.DialogSince <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(*m.DialogSince)
}

func (s *Service) activityFlipped(rowID int64) {
	if s.OnChange == nil {
		return
	}
	repo := ""
	if w, err := s.workspace(s.background(), rowID); err == nil && w != nil {
		repo = w.Repository().Key()
	}
	s.OnChange(repo, rowID, TopicAgentActivity)
	s.OnChange(repo, 0, TopicAgentActivity)
	s.OnChange("", 0, TopicAgentActivity)
}

// killDescription is Java AgentKills.describe.
func killDescription(oom bool, commandID string) string {
	code, how := lifecycle.AgentKilled, "SIGKILL"
	if oom {
		code, how = lifecycle.AgentOomKilled, "the out-of-memory killer"
	}
	return code + ": the coding agent (command " + commandID + ") was killed by " + how +
		" (exit code " + itoa(sigkillExitCode) + ") before its turn finished"
}

// recordKill is Java AgentKills.record and clear: a killed agent is said on
// its ACTIVE row's runtimeError; a busy one clears only a kill.
func (s *Service) recordKill(ctx context.Context, rowID int64, killed, oom bool, commandID string) {
	var written *store.Workspace
	err := s.tx(ctx, func(q *store.Queries) error {
		w, err := q.LockWorkspace(ctx, rowID)
		if isNoRows(err) {
			return nil
		}
		if err != nil || w.Status != apigen.WorkspaceStatusActive.String() {
			return err
		}
		if killed {
			w.RuntimeError = ptr(cut(killDescription(oom, commandID), 2000))
		} else if lifecycle.IsAgentKill(w.RuntimeError) {
			w.RuntimeError = nil
		} else {
			return nil
		}
		written = &w
		_, err = q.UpdateWorkspace(ctx, w.UpdateParams())
		return err
	})
	if err != nil {
		s.log().Warn("could not update a workspace's row for its agent's activity", "workspace", rowID, "error", err)
		return
	}
	if written != nil {
		if killed {
			s.log().Warn("an agent was killed", "workspace", rowID, "error", deref(written.RuntimeError))
		}
		s.changed(written.Repository().Key(), &written.ID, TopicRuntime)
	}
}

// onActivity is Java AgentService.onActivity: an agent's frame moves its row. asked: its daemon is
// asked what became of a message, so its frames do not decide that.
func (s *Service) onActivity(ctx context.Context, rowID int64, agentID string, asked bool, awaitingInput *bool, sessionID *string, hookEvent, commandID string, at int64, limit limitFrame) {
	id, err := uuid.Parse(agentID)
	if err != nil {
		return
	}
	when := s.now()
	if at > 0 {
		when = time.UnixMilli(at)
	}
	var row store.AgentWorktree
	var said *uuid.UUID
	goal := false
	var prevSession, nextSession string
	var collided *store.AgentWorktree
	var collidedSession string
	known, moved, anew, reached := false, false, false, false
	err = s.tx(ctx, func(q *store.Queries) error {
		prevSession, nextSession = "", ""
		collided, collidedSession = nil, ""
		a, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || a.State == apigen.AgentStateRemoved.String() || a.WorkspaceID == nil || *a.WorkspaceID != rowID ||
			isEnded(a, sessionID) || s.isEndedCommand(id, commandID) { // a late frame of the session that was ended (new_session.go)
			return err
		}
		known = true
		label := s.UnheardLabel(a)
		a.LastActivityAt = &when
		s.agyRuns(&a, commandID)
		if sessionID != nil {
			prev, next := deref(nonBlank(a.SessionID)), deref(nonBlank(sessionID))
			if next != "" && prev != next {
				other, err := q.FindOtherActiveAgentBySessionID(ctx, store.FindOtherActiveAgentBySessionIDParams{
					SessionID: next,
					ID:        id,
				})
				if err == nil {
					collided = &other
					collidedSession = next
				} else if !isNoRows(err) {
					return err
				}
			}
			if collided == nil {
				if !isAdhoc(a) && prev != "" && next != "" && prev != next {
					prevSession, nextSession = prev, next
				}
				a.SessionID = sessionID
			}
		}
		if reached, err = s.noteLimit(ctx, q, &a, limit, hookEvent, commandID, when); err != nil {
			return err
		}
		if waitsForQuota(a) && (awaitingInput != nil || a.WaitingSince == nil) {
			awaitingInput = ptr(true) // also with a notice that would begin a turn
		}
		if open, told := turnTold(a, awaitingInput, hookEvent, commandID, when); told {
			if err := setTurnOpen(ctx, q, &a, open); err != nil {
				return err
			}
		}
		if awaitingInput != nil && !(*awaitingInput && endedByThePlatform(a, hookEvent)) {
			was := a.WaitingSince != nil
			if *awaitingInput != was {
				if *awaitingInput {
					a.WaitingSince = &when
				} else {
					a.WaitingSince = nil
				}
				moved = true
			}
		}
		if !asked && heardByFrame(a, hookEvent, commandID, when) {
			said = a.SaidID
			heard(&a, when)
			if goal, err = goalTaken(ctx, q, id, *said); err != nil {
				return err
			}
			anew = !moved && label != "" && a.WaitingSince != nil
		}
		if err := s.noteRemovalTurn(ctx, q, &a, awaitingInput, when); err != nil {
			return err
		}
		if err := s.noteTransitionTurn(ctx, q, &a, awaitingInput, when); err != nil {
			return err
		}
		row = a
		return update(ctx, q, a)
	})
	if err != nil {
		s.log().Warn("could not record an agent's activity", "agent", id, "workspace", rowID, "error", err)
		return
	}
	if !known {
		return
	}
	if collided != nil {
		s.log().Error("an agent reported another active agent's conversation",
			"agent", row.ID,
			"name", deref(row.AgentName),
			"workspace", rowID,
			"harness", row.Harness,
			"command", commandID,
			"previousSession", deref(row.SessionID),
			"session", collidedSession,
			"ownerAgent", collided.ID,
			"ownerName", deref(collided.AgentName),
			"hook", hookEvent,
			"sameCommand", sameString(ptr(commandID), row.CommandID),
			"cause", "session_collision")
		s.audit(row, "reported another active agent's conversation ("+collidedSession+", owned by "+collided.ID.String()+"); kept "+deref(row.SessionID), "the platform", row.RunState, row.RunState)
	}
	if prevSession != "" {
		s.log().Error("an agent lost its conversation",
			"agent", row.ID,
			"name", deref(row.AgentName),
			"workspace", rowID,
			"harness", row.Harness,
			"command", commandID,
			"previousSession", prevSession,
			"session", nextSession,
			"hook", hookEvent,
			"sameCommand", sameString(ptr(commandID), row.CommandID),
			"cause", "session_changed")
		s.audit(row, "lost its conversation ("+prevSession+" -> "+nextSession+")", "the platform", row.RunState, row.RunState)
	}
	if reached {
		s.limitReached(ctx, row)
	}
	if said != nil {
		s.messageGone(ctx, row, *said, goal)
	}
	if moved {
		reportedSession := sessionID
		if collided != nil {
			reportedSession = row.SessionID
		}
		s.waitingMoved(ctx, row, *awaitingInput, hookEvent, reportedSession, when)
	} else if anew {
		s.relayAnew(ctx, row, s.now())
	}
	if (deref(row.AttentionCode) == apigen.AttentionCodeDialogOpen.String() && !s.dialogOpen(row)) || (reached && row.AttentionCode != nil) {
		s.reevaluate(ctx, id)
		s.Kick() // the message that the dialog held
	}
	// A prompt may be the message that waits to be confirmed.
	if (awaitingInput != nil && *awaitingInput) || (isPromptHook(hookEvent) && row.PendingText != nil) {
		s.Kick()
	}
}

// waitingMoved tells qits-projects and the event stream that the agent began or ended to wait for
// input at when, as its row says by now.
func (s *Service) waitingMoved(ctx context.Context, a store.AgentWorktree, waiting bool, cause string, sessionID *string, when time.Time) {
	s.relayActivity(ctx, a, waiting, cause, sessionID, when)
	s.announceActivity(ctx, a, waiting, when)
	s.reevaluate(ctx, a.ID)
}

// announceActivity tells what the agent does now. That a turn began concerns the open pages alone: the
// event says that one ended (qits-5603).
func (s *Service) announceActivity(ctx context.Context, a store.AgentWorktree, waiting bool, when time.Time) {
	word := s.activityWord(a, waiting)
	if word == apigen.AgentActivityStateBusy.String() {
		s.Feed.AgentsChanged(a.ID.String())
		return
	}
	e := &ActivityChanged{AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: idOf(a.WorkspaceID),
		RepositoryID: deref(a.RepositoryID), Activity: word, At: instant(when)}
	e.ProjectID = s.projectSlugOf(ctx, a.Repository().Key())
	if waiting {
		e.WaitingSince = ptr(instant(when))
	}
	s.announce(ctx, EventActivityChanged, when, a.Repository().Key(), a.Item(), e)
}

// endedByThePlatform: a harness the platform stopped reports the end of its
// session, which is no wait (qits-1716).
func endedByThePlatform(a store.AgentWorktree, hookEvent string) bool {
	return endsHarness(hookEvent) && a.RunState == apigen.AgentRunStateStopped.String()
}

// endsHarness: the hook says that the harness ended.
func endsHarness(hookEvent string) bool {
	return hookEvent != "" && strings.Contains(" "+harnessEndCauses+" ", " "+hookEvent+" ")
}

// activityWord is what the agent does. One that waits for input is not BUSY, whatever was reported last.
func (s *Service) activityWord(a store.AgentWorktree, awaitingInput bool) string {
	if st, ok := s.reportedOf(a); ok && !(awaitingInput && st == apigen.AgentActivityStateBusy.String()) {
		return st
	}
	if awaitingInput {
		return apigen.AgentActivityStateIdle.String()
	}
	return apigen.AgentActivityStateBusy.String()
}

// onHarnessExited is Java onHarnessExited: the exit is announced, and a
// harness that died unasked is put back on its session.
func (s *Service) onHarnessExited(ctx context.Context, rowID int64, m daemonproto.AgentHarnessExit) {
	id, err := uuid.Parse(daemonproto.V(m.AgentID))
	if err != nil {
		return
	}
	a, found, err := s.getAgent(ctx, id)
	if err != nil || !found {
		return
	}
	if !worksIn(a, rowID) {
		s.notItsAgent(rowID, a, "a harness exit")
		return
	}
	at := s.now()
	if m.At != nil {
		at = *m.At
	}
	stoppedBy := nonBlank(m.StoppedBy)
	s.announce(ctx, EventHarnessExited, at, a.Repository().Key(), a.Item(), &HarnessExited{
		AgentID: a.ID.String(), WorkID: deref(a.WorkID), WorkspaceID: ptr(itoa(rowID)), RepositoryID: deref(a.RepositoryID),
		CommandID: nonBlank(m.CommandID), Status: nonBlank(m.Status), ExitCode: m.ExitCode, StoppedBy: stoppedBy,
		RemoteSession: nonBlank(m.RemoteSession), RemoteArchive: nonBlank(m.RemoteArchive)})
	if isAdhoc(a) {
		if !halted(a) {
			s.adhocExited(ctx, a, m)
		}
		return
	}
	if a.RunState == apigen.AgentRunStateRunning.String() && a.State != apigen.AgentStateRemoved.String() && a.WorkspaceID != nil &&
		*a.WorkspaceID == rowID && unasked(deref(stoppedBy), m.ExitCode) {
		s.diedUnasked(ctx, id, rowID, deref(stoppedBy), m.ExitCode)
	}
}

// worksIn: the agent is placed in the row, or last started there. A daemon is
// believed about no other agent.
func worksIn(a store.AgentWorktree, rowID int64) bool {
	return (a.WorkspaceID != nil && *a.WorkspaceID == rowID) || (a.StartedWorkspaceID != nil && *a.StartedWorkspaceID == rowID)
}

func (s *Service) notItsAgent(rowID int64, a store.AgentWorktree, what string) {
	s.log().Warn("a daemon reported "+what+" of an agent of another workspace; ignored", "workspace", rowID, "agent", a.ID)
}

func unasked(stoppedBy string, exitCode *int) bool {
	return stoppedBy == StoppedByKilled || (stoppedBy == StoppedBySelf && exitCode != nil && *exitCode != 0)
}

func (s *Service) diedUnasked(ctx context.Context, id uuid.UUID, rowID int64, stoppedBy string, exitCode *int) {
	now := s.now()
	var row *store.AgentWorktree
	wasWaiting := false
	var pause backoff
	err := s.tx(ctx, func(q *store.Queries) error {
		a, found, err := lockAgent(ctx, q, id)
		if err != nil || !found || a.State == apigen.AgentStateRemoved.String() || a.RunState != apigen.AgentRunStateRunning.String() ||
			a.WorkspaceID == nil || *a.WorkspaceID != rowID {
			return err
		}
		if isWorker(a) {
			pause = s.workerCrashed(a, now)
			if a.WaitingSince != nil {
				a.WaitingSince, wasWaiting = nil, true
			}
			row = &a
			return update(ctx, q, a)
		}
		s.mu.Lock()
		last, ok := s.unaskedExits[id]
		if ok && sameString(ptr(last.sessionID), a.SessionID) && last.at.Add(s.Settings.UnaskedExitWindow).After(now) {
			s.mu.Unlock()
			s.log().Warn("an agent's harness died unasked again within the window: left RUNNING, not put back again",
				"agent", id, "stoppedBy", stoppedBy, "session", deref(a.SessionID))
			return nil
		}
		s.unaskedExits[id] = unaskedExit{sessionID: deref(a.SessionID), at: now}
		s.mu.Unlock()
		if a.WaitingSince != nil {
			a.WaitingSince = nil
			wasWaiting = true
		}
		row = &a
		return update(ctx, q, a)
	})
	if err != nil || row == nil {
		return
	}
	s.forget(id)
	if pause.notBefore.After(now) {
		s.recordRefusal(ctx, rowID, *row, crashText(pause, stoppedBy, exitCode))
	}
	s.audit(*row, "put back on its session: its harness died unasked ("+stoppedBy+")", "the platform", apigen.AgentRunStateRunning.String(), row.RunState)
	if wasWaiting {
		s.relayActivity(ctx, *row, false, causeHarnessDied, row.SessionID, now)
		s.announceActivity(ctx, *row, false, now)
	}
	s.settled(ctx, *row)
	s.Kick()
}

// onBranchPushed records a branch an agent pushed, by the repository's name and its project's slug;
// a name qits-projects cannot map yet is tried again for an hour.
func (s *Service) onBranchPushed(ctx context.Context, rowID int64, agentID, project, repositoryName, branch string, sha *string) {
	id, err := uuid.Parse(agentID)
	if err != nil || repositoryName == "" || strings.TrimSpace(branch) == "" {
		return
	}
	p := pendingPush{agentID: id, rowID: rowID, repositoryName: cut(repositoryName, 200), branch: cut(branch, 255), sha: sha,
		project: cut(workids.Slug(project), 100), pushedAt: s.now()}
	if !s.recordPush(ctx, p) {
		s.mu.Lock()
		if len(s.unresolvedPushes) < maxQueued {
			s.unresolvedPushes = append(s.unresolvedPushes, p)
		}
		s.mu.Unlock()
	}
}

func (s *Service) recordPush(ctx context.Context, p pendingPush) bool {
	a, found, err := s.getAgent(ctx, p.agentID)
	if err != nil {
		return false
	}
	if !found {
		return true
	}
	if !worksIn(a, p.rowID) {
		s.notItsAgent(p.rowID, a, "a push")
		return true
	}
	repository, err := s.pushedRepository(ctx, a.Repository().Key(), p.project, p.repositoryName)
	if err != nil {
		s.log().Info("could not map a pushed repository yet; trying again", "agent", p.agentID, "project", p.project, "repository", p.repositoryName, "error", err)
		return false
	}
	if repository.Key() == "" {
		s.log().Warn("an agent pushed a branch of a repository its project does not list; not recorded",
			"agent", p.agentID, "project", cmp.Or(p.project, deref(a.RepositoryProject)), "repository", p.repositoryName, "branch", p.branch)
		return true
	}
	if err := s.q.UpsertAgentBranch(ctx, store.UpsertAgentBranchParams{AgentID: p.agentID, RepositoryID: repository.RepositoryID,
		RepositoryProject: repository.RepositoryProject, RepositoryName: repository.RepositoryName,
		Branch: p.branch, Sha: p.sha, PushedAt: p.pushedAt}); err != nil {
		return false
	}
	s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
	return true
}

// retryPushes tries the pushes not mapped yet again.
func (s *Service) retryPushes(ctx context.Context) {
	s.mu.Lock()
	pending := s.unresolvedPushes
	s.unresolvedPushes = nil
	s.mu.Unlock()
	giveUp := s.now().Add(-pushRetryLimit)
	var kept []pendingPush
	for _, p := range pending {
		if s.recordPush(ctx, p) {
			continue
		}
		if p.pushedAt.Before(giveUp) {
			s.log().Warn("gave up mapping a pushed repository; not recorded", "agent", p.agentID, "project", p.project, "repository", p.repositoryName)
			continue
		}
		kept = append(kept, p)
	}
	s.mu.Lock()
	s.unresolvedPushes = append(kept, s.unresolvedPushes...)
	s.mu.Unlock()
}

// pushedRepository maps a pushed repository's name: the agent's own
// repository, whose Key is wrapper, else one of its project's. project, when a daemon says it, is the slug
// of the repository's project: a name alone may be one of two projects.
func (s *Service) pushedRepository(ctx context.Context, wrapper, project, name string) (none store.Repository, _ error) {
	if s.Repositories == nil {
		return none, nil
	}
	w, found, err := s.Repositories.Find(ctx, wrapper)
	if err != nil || !found {
		return none, err
	}
	other := project != "" && project != workids.Slug(w.ProjectSlug)
	if !other && name == w.Name {
		return w.Ref(), nil
	}
	if !other {
		project = w.ProjectSlug
	}
	if project == "" || s.Projects == nil {
		return none, nil
	}
	all, err := s.Projects.Repositories(ctx, project)
	if err != nil {
		return none, err
	}
	for _, r := range all {
		if r.Name == name {
			if other {
				r.ProjectSlug = cmp.Or(r.ProjectSlug, project)
			}
			return r.Ref(), nil
		}
	}
	return none, nil
}

// onDaemonConnection: a row's daemon connected or went; what was started on
// it is forgotten, and a pass runs. The pause of its starts stays: the workspace
// may still fail with its daemon there (qits-5949).
func (s *Service) onDaemonConnection(rowID int64) {
	s.mu.Lock()
	for id, row := range s.started {
		if row == rowID {
			delete(s.started, id)
		}
	}
	s.mu.Unlock()
	s.Kick()
}

// --- the agent-waiting relay to qits-projects ------------------------------------------------

// relayActivity is Java AgentWaits.relayActivity. An agent that waits and has not heard the
// platform's message waits on that too.
func (s *Service) relayActivity(ctx context.Context, a store.AgentWorktree, waiting bool, cause string, sessionID *string, at time.Time) {
	on := s.waitingOnLabels(ctx, a.ID)
	label := ""
	if waiting {
		if label = s.UnheardLabel(a); label != "" {
			on = ptr(joinLabels(deref(on), label))
		}
	}
	s.setLabelled(a.ID, label)
	if waiting && on != nil {
		cause = causeWait
	}
	s.relay(ctx, a.Item(), waiting, cause, on, sessionID, at)
}

// relayEnded is Java AgentWaits.relayEnded.
func (s *Service) relayEnded(ctx context.Context, workID, cause string, sessionID *string, at time.Time) {
	s.relay(ctx, workID, false, cause, nil, sessionID, at)
}

func (s *Service) relay(ctx context.Context, workID string, waiting bool, cause string, on, sessionID *string, at time.Time) {
	if s.Projects == nil || strings.TrimSpace(workID) == "" {
		return
	}
	if err := s.Projects.ReportWaiting(ctx, workID, Waiting{Waiting: waiting, Cause: cause, SessionID: sessionID,
		At: at.UnixMilli(), WaitingOn: on}); err != nil {
		s.log().Warn("could not relay a work item's waiting to qits-projects", "work", workID, "waiting", waiting, "cause", cause, "error", err)
	}
}

func (s *Service) waitingOnLabels(ctx context.Context, id uuid.UUID) *string {
	open, err := s.q.ListOpenWaitsOfAgents(ctx, []uuid.UUID{id})
	if err != nil {
		return nil
	}
	if w, ok := waitingOnOf(open)[id]; ok {
		return &w.labels
	}
	return nil
}
