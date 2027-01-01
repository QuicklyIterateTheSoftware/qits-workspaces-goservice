package agents

import (
	"context"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// An agent whose harness stopped at a usage limit of its provider (qits-5716). It cannot go on until the reset, so it
// is shown as waiting for that, and nothing is typed into it: its terminal may show a menu, one row of which spends
// money. What it has to hear waits in pending_text. After the reset Claude Code mostly goes on by itself; an agent
// that does not is started again on its session, so no key goes into the menu.
//
// The wait is on the agent's row (usage_limit_*), so it outlives this service and the daemon.

const (
	// QuotaWakeText is the first turn of an agent that is started again after the reset and has nothing to hear.
	QuotaWakeText = "The usage limit at which you stopped has reset, and you were started again. Subagents and commands that ran " +
		"in the background are gone. Look at how far your work is and go on with it."

	// claudeGoesOn is how long after the reset Claude Code has to go on by itself. It took a minute.
	claudeGoesOn = 5 * time.Minute
	// otherWake is how long after the reset any other harness is started again.
	otherWake = time.Minute
	// errorRest is how long nothing is typed after a turn that ended with an error which may be the limit. A status
	// line reports once a minute at most, so the used-up limit may be known only then.
	errorRest = 90 * time.Second
	// blindWake is how long after the stop it is tried when the reset is not known. A harness that stops again has a
	// new wait, so it is tried each hour.
	blindWake = time.Hour
	// limitReplay is how long a daemon that has just connected may take to say how the agent is by now.
	limitReplay = time.Minute
	// limitAhead bounds a reset time that a daemon says: the longest window, and a day.
	limitAhead = 8 * 24 * time.Hour
)

// waitsForQuota: the agent's harness stopped at a usage limit, and has not gone on.
func waitsForQuota(a store.AgentWorktree) bool {
	return a.UsageLimitSince != nil && a.State != apigen.AgentStateRemoved.String() && a.RunState == apigen.AgentRunStateRunning.String()
}

// wokenAfterReset: nobody is at the agent's terminal, so the platform starts it again. A project's agent on Claude Code
// goes on by itself; Antigravity does not.
func wokenAfterReset(a store.AgentWorktree) bool {
	return !isAdhoc(a) && (!isProject(a) || agyWithoutPerson(a))
}

// restsAfterError: the agent's last turn ended just now with an error, and it is not known yet whether that was a limit.
func (s *Service) restsAfterError(a store.AgentWorktree) bool {
	at := s.activity.failedAt(a)
	return !at.IsZero() && s.now().Before(at.Add(errorRest))
}

// untold: the agent's terminal may show the menu of a limit, and its daemon does not know that, so it would type.
func (s *Service) untold(a store.AgentWorktree) bool {
	return (waitsForQuota(a) && a.UsageLimitCommand == nil) || s.restsAfterError(a)
}

func quotaWaitView(a store.AgentWorktree) *apigen.WaitsForQuota {
	if !waitsForQuota(a) {
		return nil
	}
	return &apigen.WaitsForQuota{Since: *a.UsageLimitSince, Until: a.UsageLimitUntil, Window: enum.Ptr(apigen.ParseQuotaWindow, a.UsageLimitWindow)}
}

// quotaLabel is what an agent waits on that stopped at a usage limit, "" for any other.
func quotaLabel(a store.AgentWorktree) string {
	if !waitsForQuota(a) {
		return ""
	}
	limit := "the usage limit"
	switch deref(a.UsageLimitWindow) {
	case apigen.QuotaWindowWeekly.String():
		limit = "the weekly limit"
	case apigen.QuotaWindowFiveHour.String():
		limit = "the 5-hour limit"
	}
	if a.UsageLimitUntil == nil {
		return "the reset of " + limit + ", whose time is not known"
	}
	return "the reset of " + limit + " at " + a.UsageLimitUntil.UTC().Format("2006-01-02 15:04") + " UTC"
}

// limitFrame is what a daemon's frame says of a usage limit.
type limitFrame struct {
	said *daemonproto.UsageLimit
	// failed: the turn ended with an error of which the daemon does not know whether it is a usage limit.
	failed bool
	// ended: the harness is gone.
	ended bool
}

func limitFrameOf(m daemonproto.AgentActivity) limitFrame {
	return limitFrame{said: m.UsageLimit, failed: m.StoppedOnError != nil && *m.StoppedOnError,
		ended: daemonproto.V(m.State) == apigen.AgentActivityStateEnded.String()}
}

// noteLimit moves the locked row's wait for quota as a frame of its harness says, when being the frame's time. began:
// a new wait, or one whose reset is known by now.
func (s *Service) noteLimit(ctx context.Context, q *store.Queries, a *store.AgentWorktree, f limitFrame, hook, commandID string, when time.Time) (began bool, _ error) {
	now := s.now()
	if f.said != nil {
		since := time.UnixMilli(f.said.Since).UTC()
		if a.UsageLimitOver != nil && !since.After(*a.UsageLimitOver) {
			return false, nil // the last word of a wait that is over
		}
		if a.UsageLimitSince != nil && since.Before(*a.UsageLimitSince) {
			return false, nil
		}
		var until *time.Time
		if f.said.ResetsAt != nil {
			if at := time.UnixMilli(*f.said.ResetsAt).UTC(); at.After(since) && at.Before(now.Add(limitAhead)) {
				until = &at
			}
		}
		same := a.UsageLimitSince != nil && a.UsageLimitSince.Equal(since)
		if same && (until == nil || sameTime(until, a.UsageLimitUntil)) {
			return false, nil
		}
		window := nonBlank(f.said.Window)
		if window != nil && quotaWindow(*window) == 0 {
			window = nil
		}
		if until == nil {
			used, err := s.usedUpLimit(ctx, q, *a, deref(window), false, now)
			if err != nil {
				return false, err
			}
			if used != nil {
				until, window = used.ResetsAt, &used.QuotaWindow
			}
		}
		return true, setLimit(ctx, q, a, since, until, window, &commandID)
	}
	if a.UsageLimitSince != nil {
		since := *a.UsageLimitSince
		switch {
		case f.ended || when.Before(since):
			return false, nil
		case a.UsageLimitCommand != nil && *a.UsageLimitCommand == commandID, // its daemon says it with each frame while it lasts
			hook == hookStop && !f.failed,
			isPromptHook(hook) && a.UsageLimitUntil != nil && !when.Before(*a.UsageLimitUntil):
			return false, endLimit(ctx, q, a)
		}
		return false, nil
	}
	if !f.failed || (a.UsageLimitOver != nil && !when.After(*a.UsageLimitOver)) {
		return false, nil
	}
	used, err := s.usedUpLimit(ctx, q, *a, "", true, now)
	if err != nil || used == nil {
		return false, err
	}
	return true, setLimit(ctx, q, a, when.Truncate(time.Microsecond), used.ResetsAt, &used.QuotaWindow, nil)
}

func setLimit(ctx context.Context, q *store.Queries, a *store.AgentWorktree, since time.Time, until *time.Time, window, command *string) error {
	a.UsageLimitSince, a.UsageLimitUntil, a.UsageLimitWindow, a.UsageLimitCommand = &since, until, window, command
	return q.SetAgentUsageLimit(ctx, store.SetAgentUsageLimitParams{ID: a.ID, Since: since, Until: until, QuotaWindow: window, Command: command})
}

func endLimit(ctx context.Context, q *store.Queries, a *store.AgentWorktree) error {
	a.UsageLimitOver = a.UsageLimitSince
	a.UsageLimitSince, a.UsageLimitUntil, a.UsageLimitWindow, a.UsageLimitCommand = nil, nil, nil, nil
	return q.EndAgentUsageLimit(ctx, a.ID)
}

// limitReached: the agent stopped at a usage limit just now. The limit it names is used up, whatever the status lines
// said last, so nobody else begins with it.
func (s *Service) limitReached(ctx context.Context, a store.AgentWorktree) {
	s.log().Info("an agent stopped at a usage limit", "agent", a.ID, "name", deref(a.AgentName), "harness", a.Harness,
		"window", deref(a.UsageLimitWindow), "until", a.UsageLimitUntil)
	if a.UsageLimitWindow != nil && a.UsageLimitCommand != nil {
		if group, ok := quotaGroupOf(a.Harness, deref(a.QuotaModel)); ok {
			s.warn("quota", s.writeQuotas(ctx, a, deref(a.SessionID), []apigen.ReportedLimit{{Group: &group, Window: *a.UsageLimitWindow,
				UsedPercent: 100, ResetsAt: a.UsageLimitUntil}}, s.now().Truncate(time.Microsecond)))
		}
	}
	s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
}

// wakeAt is when an agent that waits for quota is started again.
func wakeAt(a store.AgentWorktree) time.Time {
	switch {
	case a.UsageLimitUntil == nil:
		return a.UsageLimitSince.Add(blindWake)
	case a.Harness == apigen.AgentHarnessClaude.String():
		return a.UsageLimitUntil.Add(claudeGoesOn)
	}
	return a.UsageLimitUntil.Add(otherWake)
}

// lateLimit judges the agent's last turn again, if it ended with an error that was no usage limit then: the report
// that the limit is used up comes after the stop, and maybe from another agent.
func (s *Service) lateLimit(ctx context.Context, a store.AgentWorktree) error {
	at := s.activity.failedAt(a)
	if at.IsZero() || a.RunState != apigen.AgentRunStateRunning.String() {
		return nil
	}
	began := false
	err := s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || row.RunState != a.RunState || waitsForQuota(row) || !s.activity.failedAt(row).Equal(at) ||
			(row.UsageLimitOver != nil && !at.After(*row.UsageLimitOver)) {
			return err
		}
		used, err := s.usedUpLimit(ctx, q, row, "", true, s.now())
		if err != nil || used == nil {
			return err
		}
		a, began = row, true
		return setLimit(ctx, q, &a, at.UTC().Truncate(time.Microsecond), used.ResetsAt, &used.QuotaWindow, nil)
	})
	if err == nil && began {
		s.limitReached(ctx, a)
		s.tellLimit(ctx, a)
	}
	return err
}

// toldLimit is the stop that a daemon was told, and on which connection.
type toldLimit struct{ since, connected time.Time }

// tellLimit tells the agent's daemon, once on each connection, of a wait that this service found out: the daemon types by
// itself what it holds. An older daemon drops the frame, and types that as before.
func (s *Service) tellLimit(ctx context.Context, a store.AgentWorktree) {
	if s.TellDaemon == nil || a.UsageLimitCommand != nil || a.WorkspaceID == nil || !s.daemonLive(*a.WorkspaceID) {
		return
	}
	e, ok := s.activity.entryOf(a)
	if !ok {
		return // its daemon has not said yet which harness runs
	}
	now := toldLimit{*a.UsageLimitSince, s.daemonSeen(*a.WorkspaceID).connectedAt}
	s.mu.Lock()
	told := s.limitTold[a.ID]
	s.mu.Unlock()
	if told.since.Equal(now.since) && told.connected.Equal(now.connected) {
		return
	}
	limit := daemonproto.UsageLimit{Since: a.UsageLimitSince.UnixMilli(), Window: a.UsageLimitWindow}
	if a.UsageLimitUntil != nil {
		limit.ResetsAt = ptr(a.UsageLimitUntil.UnixMilli())
	}
	call, cancel := context.WithTimeout(ctx, sessionNameWait)
	defer cancel()
	if err := s.TellDaemon(call, *a.WorkspaceID, daemonproto.AgentUsageLimit{CommandID: &e.command, UsageLimit: limit}); err != nil {
		s.warn("quota", err) // the next pass tells it again
		return
	}
	s.mu.Lock()
	s.limitTold[a.ID] = now
	s.mu.Unlock()
}

// wakeFromQuota starts the agents again whose usage limit has reset and that did not go on by themselves. Before that
// it finds those whose limit became known after their stop.
func (s *Service) wakeFromQuota(ctx context.Context) {
	placed, err := s.q.ListPlacedLiveAgents(ctx)
	if err != nil {
		s.warn("quota", err)
		return
	}
	for _, a := range placed {
		if !waitsForQuota(a) {
			s.warn("quota", s.lateLimit(ctx, a))
			continue
		}
		s.tellLimit(ctx, a)
		switch {
		case wokenAfterReset(a):
			s.warn("quota", s.wake(ctx, a))
		case isProject(a) && a.UsageLimitCommand == nil:
			s.warn("quota", s.wakeServiceLimit(ctx, a))
		}
	}
}

// wakeServiceLimit ends a usage-limit wait that only this service knows of on a project agent that nobody wakes
// (Claude Code). If its harness was launched after the stop (for example renewed or restarted before the reset), no
// limit menu is on screen, so the wait ends once the reset passes. Otherwise, once wakeAt is reached, the harness is
// started again without QuotaWakeText and the wait ends.
func (s *Service) wakeServiceLimit(ctx context.Context, a store.AgentWorktree) error {
	now := s.now()
	if a.UsageLimitUntil == nil || now.Before(*a.UsageLimitUntil) {
		return nil
	}
	if a.StartedAt != nil && a.StartedAt.After(*a.UsageLimitSince) {
		ended := false
		if err := s.changeLimit(ctx, a, func(q *store.Queries, row *store.AgentWorktree) error {
			ended = true
			return endLimit(ctx, q, row)
		}); err != nil {
			return err
		}
		if ended {
			s.changed(a.Repository().Key(), a.WorkspaceID, TopicAgents)
			s.Kick()
		}
		return nil
	}
	if now.Before(wakeAt(a)) {
		return nil
	}
	if s.daemonLive(*a.WorkspaceID) {
		if at := s.daemonSeen(*a.WorkspaceID).connectedAt; at.IsZero() || at.Add(limitReplay).After(now) {
			return nil // it may have gone on while its daemon was away
		}
	}
	if err := s.restartRunning(ctx, a, "the platform, as its usage limit has reset"); err != nil {
		s.log().Debug("an agent whose usage limit has reset could not be started again yet", "agent", a.ID, "error", err)
		return nil
	}
	return s.changeLimit(ctx, a, func(q *store.Queries, row *store.AgentWorktree) error {
		return endLimit(ctx, q, row)
	})
}

func (s *Service) wake(ctx context.Context, a store.AgentWorktree) error {
	now := s.now()
	if a.UsageLimitUntil == nil { // a status line may have said it since
		used, err := s.usedUpLimit(ctx, s.q, a, deref(a.UsageLimitWindow), false, now)
		if err != nil {
			return err
		}
		if used != nil {
			if err := s.changeLimit(ctx, a, func(q *store.Queries, row *store.AgentWorktree) error {
				return setLimit(ctx, q, row, *row.UsageLimitSince, used.ResetsAt, &used.QuotaWindow, row.UsageLimitCommand)
			}); err != nil {
				return err
			}
			a.UsageLimitUntil = used.ResetsAt
		}
	}
	if now.Before(wakeAt(a)) {
		return nil
	}
	if s.daemonLive(*a.WorkspaceID) {
		if at := s.daemonSeen(*a.WorkspaceID).connectedAt; at.IsZero() || at.Add(limitReplay).After(now) {
			return nil // it may have gone on while its daemon was away
		}
	}
	if err := s.restartRunning(ctx, a, "the platform, as its usage limit has reset"); err != nil {
		s.log().Debug("an agent whose usage limit has reset could not be started again yet", "agent", a.ID, "error", err)
		return nil
	}
	return s.changeLimit(ctx, a, func(q *store.Queries, row *store.AgentWorktree) error {
		if row.PendingText == nil && row.State == apigen.AgentStateActive.String() {
			row.PendingText = ptr(notify.WrapNotification(QuotaWakeText))
		}
		if err := endLimit(ctx, q, row); err != nil {
			return err
		}
		return update(ctx, q, *row)
	})
}

// changeLimit changes the locked row while it has the wait that a has.
func (s *Service) changeLimit(ctx context.Context, a store.AgentWorktree, change func(q *store.Queries, row *store.AgentWorktree) error) error {
	return s.tx(ctx, func(q *store.Queries) error {
		row, found, err := lockAgent(ctx, q, a.ID)
		if err != nil || !found || !waitsForQuota(row) || !sameTime(row.UsageLimitSince, a.UsageLimitSince) {
			return err
		}
		return change(q, &row)
	})
}

// launchedAnew ends the locked row's wait of an agent that nobody wakes (wokenAfterReset): a new harness runs, which
// shows no menu, and the limit has reset or its session is an empty one. So it hears again what it is told.
func (s *Service) launchedAnew(ctx context.Context, q *store.Queries, row *store.AgentWorktree, emptySession bool) error {
	if !waitsForQuota(*row) || wokenAfterReset(*row) || !(emptySession || (row.UsageLimitUntil != nil && !s.now().Before(*row.UsageLimitUntil))) {
		return nil
	}
	return endLimit(ctx, q, row)
}
