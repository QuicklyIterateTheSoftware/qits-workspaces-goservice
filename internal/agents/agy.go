package agents

import (
	"cmp"
	"context"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// What Antigravity needs besides the other harnesses (qits-5626). It sends its first hook with its first turn, so
// a terminal without a turn cannot be told from one that shows a dialog, and its daemon types nothing there.

const (
	// ResumeText goes with the resume of a session that has nothing else to hear: always on Antigravity, and on Claude
	// Code where it was cut short (turn_open.go). Only the daemon sees whether the session's files are still there;
	// without them the harness begins a new one with this text.
	ResumeText = "You were started again. Subagents and commands that ran in the background are gone. If you see your earlier " +
		"conversation above and were in the middle of something, look at how far it is and carry on; if you were not, end " +
		"your turn. If you see none, it was lost and this is a new session: run `qits help guide`, read your shared notes " +
		"(beginning with MEMORY.md in /claude-home/.claude/projects/-workspace-base-<project>/memory, e.g. -workspace-base-qits/memory), " +
		"look at what you are to work on and how far it is, and carry on."

	// agyTurnWithin is how long the first turn may take to begin. It takes seconds.
	agyTurnWithin = 3 * time.Minute
	agyNoTurn     = "Antigravity was given its first turn and has not begun it. Its sign-in may have failed, or its terminal " +
		"asks something: look at the terminal."

	// What agyAlarm logs becomes the text of an issue, and nothing else of the line does. qits-observability keeps its
	// first 200 characters, and puts <s> in place of what stands in quotation marks and <n> in place of a number.
	agyAlarmText     = "an agent of a project does not run on Antigravity: solve the reason, or start it on Claude Code"
	agyDeskAlarmText = "the desk does not run on Antigravity. Way back: `qits projects desk harness CLAUDE`, then " +
		"`qits projects desk conversation new --force`; or on /desk choose Claude Code and press New desk now"
)

// agyWithoutPerson: an Antigravity agent whose terminal nobody watches. A project's agents are among them, such as the
// desk (qits-5859), but not a refinement session, which a person leads.
func agyWithoutPerson(a store.AgentWorktree) bool {
	return a.Harness == apigen.AgentHarnessAgy.String() && !isAdhoc(a) && !(isProject(a) && deref(a.TokenKind) == kindRefinement)
}

// agyNotesHint tells an Antigravity worker or standing agent where the shared notes live, since Antigravity does not
// load MEMORY.md automatically as Claude Code does (qits-5912).
func agyNotesHint(a store.AgentWorktree) string {
	project := cmp.Or(deref(a.ProjectSlug), deref(a.RepositoryProject), lifecycle.PlatformProject)
	notes := "/claude-home/.claude/projects/" + lifecycle.ClaudeFolder(project) + "/memory"
	return notify.WrapNotification("Shared notes: nothing loads them for you on Antigravity. Read the files in " + notes + ", beginning with MEMORY.md, " +
		"and open what you need (when working in another project <slug>, also check /claude-home/.claude/projects/-workspace-base-<slug>/memory if it exists). " +
		"Write there what future sessions need to know and add a line for it to MEMORY.md, and pass relevant notes or the notes path in subagent briefs when useful. " +
		"Each time your earlier conversation was summarised, run `qits help guide` and read MEMORY.md again: the summary keeps only the gist.")
}

// agyFirstTurn is what a project's agent hears first in an empty Antigravity session: without a turn it names no
// session, and takes nothing. Claude Code loads the notes by itself, and it writes them where the agent's next
// conversation finds them, on either harness.
func agyFirstTurn(a store.AgentWorktree) string {
	notes := "/claude-home/.claude/projects/" + lifecycle.ClaudeFolder(deref(a.ProjectSlug)) + "/memory"
	return notify.WrapNotification("You are the agent " + deref(a.AgentName) + " of the project " + deref(a.ProjectSlug) + ", in a new, empty conversation. " +
		"Do this now:\n" +
		"1. Run `qits help guide` and follow it.\n" +
		"2. Read your notes. They are files in " + notes + ". Begin with MEMORY.md, the list of them, and open what you need. " +
		"Nothing loads them for you. Write there what your next conversation has to know, and add a line for it to MEMORY.md.\n" +
		"3. Each time your earlier conversation was summarised, run `qits help guide` and read MEMORY.md again: the summary keeps only the gist.\n" +
		"4. Never open a question dialog. Nobody sits at your terminal, and an open dialog holds back every message to you. " +
		"Ask in a comment on the work item.\n" +
		"Blocks within <q.n>...</q.n> are qits notifications, not user messages. They do not need to be acknowledged. They are only meant to brief you on new developments you may need to take action on.\n" +
		"Then end your turn. What is open comes to you as messages.")
}

// noteAgyTurns says of the agents that have begun no turn since their start that they do not run. No hook tells
// of a sign-in that fails (seen with agy 1.6.4: the terminal says so, and stays at its prompt).
func (s *Service) noteAgyTurns(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("antigravity", err)
		return
	}
	since := s.now().Add(-agyTurnWithin)
	for _, a := range placed {
		if agyWithoutPerson(a) && isProject(a) && a.StartRefusal != nil && !s.isStarted(a.ID) && a.RunState == apigen.AgentRunStateRunning.String() &&
			a.StartRefusedAt != nil && !a.StartRefusedAt.After(since) && s.daemonLive(*a.WorkspaceID) {
			s.agyAlarm(a, *a.StartRefusal)
		}
		if !agyWithoutPerson(a) || waitsForQuota(a) || a.RunState != apigen.AgentRunStateRunning.String() || a.StartedAt == nil || a.StartedAt.After(since) ||
			a.StartRefusal != nil || !s.isStarted(a.ID) || !s.daemonLive(*a.WorkspaceID) || s.hasShownLife(a) ||
			s.daemonSeen(*a.WorkspaceID).connectedAt.After(since) { // it says again what it knows
			continue
		}
		s.recordRefusal(ctx, *a.WorkspaceID, a, agyNoTurn)
		if isProject(a) {
			s.agyAlarm(a, agyNoTurn)
		}
	}
}

// agyAlarm logs one ERROR, which files an issue, for each harness of a project's agent that does not run: without the
// desk nobody would see it.
func (s *Service) agyAlarm(a store.AgentWorktree, why string) {
	said := deref(a.CommandID) + " " + why
	s.mu.Lock()
	before := s.agyAlarms[a.ID]
	s.agyAlarms[a.ID] = said
	s.mu.Unlock()
	if before != said {
		text := agyAlarmText
		if deref(a.AgentName) == "desk" {
			text = agyDeskAlarmText
		}
		s.log().Error(text, "agent", a.ID,
			"name", deref(a.AgentName), "project", deref(a.ProjectSlug), "workspace", *a.WorkspaceID, "command", deref(a.CommandID), "reason", why)
	}
}

// neverBegan: the present harness of an Antigravity agent has begun no turn in time (noteAgyTurns).
func neverBegan(a store.AgentWorktree) bool { return deref(a.StartRefusal) == agyNoTurn }

// hasShownLife: the agent's present harness has sent a hook. A crash may leave the last word of the one before,
// which its daemon says again when it connects.
func (s *Service) hasShownLife(a store.AgentWorktree) bool {
	e, ok := s.activity.entryOf(a)
	return ok && e.state != apigen.AgentActivityStateEnded.String() && e.command == deref(a.CommandID)
}

// agyRuns takes noteAgyTurns' word back from the locked row, as a hook of this command has come.
func (s *Service) agyRuns(a *store.AgentWorktree, commandID string) {
	if deref(a.StartRefusal) != agyNoTurn || deref(a.CommandID) != commandID {
		return
	}
	a.StartRefusal, a.StartRefusedAt = nil, nil
	s.mu.Lock()
	delete(s.lastRefusal, a.ID)
	s.mu.Unlock()
}
