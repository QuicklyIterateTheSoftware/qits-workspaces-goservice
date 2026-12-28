package config

import (
	"fmt"
	"strconv"
	"time"
)

// Agents is what the agent machinery reads (qits-3344): the Java keys
// qits.workspace.agent.*, qits.workspace.agent-dispatch.*,
// qits.workspace.agent-activity.*, qits.workspace.agent-config.* and
// qits.workspaces.attention.*, with the Java defaults. Each is set by its
// QITS_WORKSPACES_ name below.
type Agents struct {
	SweepInterval           time.Duration // QITS_WORKSPACES_AGENT_SWEEP_INTERVAL, 5s
	StoppedSlotReleaseAfter time.Duration // QITS_WORKSPACES_AGENT_STOPPED_SLOT_RELEASE_AFTER, 2m
	NudgeAfter              time.Duration // QITS_WORKSPACES_AGENT_NUDGE_AFTER, 20m
	NudgeLimit              int           // QITS_WORKSPACES_AGENT_NUDGE_LIMIT, 3
	StaleIdleAfter          time.Duration // QITS_WORKSPACES_AGENT_STALE_IDLE_AFTER, 65m
	UnaskedExitWindow       time.Duration // QITS_WORKSPACES_AGENT_UNASKED_EXIT_REQUEUE_WINDOW, 10m
	ClosedBranchCheckEvery  time.Duration // QITS_WORKSPACES_AGENT_CLOSED_BRANCH_CHECK_EVERY, 5m
	CleanupIdle             time.Duration // QITS_WORKSPACES_AGENT_CLEANUP_IDLE, 30s
	FailedSlotCleanupAfter  time.Duration // QITS_WORKSPACES_AGENT_FAILED_SLOT_CLEANUP_AFTER, 24h
	ProvisionFailureLimit   int           // QITS_WORKSPACES_AGENT_PROVISION_FAILURE_LIMIT, 3
	ProvisionAlarmCount     int           // QITS_WORKSPACES_PROVISION_FAILURE_ALARM_COUNT, 5
	ProvisionAlarmWindow    time.Duration // QITS_WORKSPACES_PROVISION_FAILURE_ALARM_WINDOW, 1h
	LaunchWindow            time.Duration // QITS_WORKSPACES_AGENT_DISPATCH_LAUNCH_WINDOW, 15m
	SettleBeforeTurn        time.Duration // QITS_WORKSPACES_AGENT_SETTLE_BEFORE_TURN, 2s
	UnheardAfter            time.Duration // QITS_WORKSPACES_AGENT_UNHEARD_AFTER, 5m; 0 is never
	CompactBeforeTurn       bool          // QITS_WORKSPACES_AGENT_DISPATCH_COMPACT_BEFORE_TURN, false
	RequestTimeout          time.Duration // QITS_WORKSPACES_AGENT_DISPATCH_REQUEST_TIMEOUT, 30s
	ActivityEndedTTL        time.Duration // QITS_WORKSPACES_AGENT_ACTIVITY_ENDED_TTL, 30m
	ActivitySweepInterval   time.Duration // QITS_WORKSPACES_AGENT_ACTIVITY_SWEEP_INTERVAL, 60s
	// The agent-config repository handed to every start; both or neither.
	AgentConfigRepositoryID   string        // QITS_WORKSPACES_AGENT_CONFIG_REPOSITORY_ID
	AgentConfigRepositoryPath string        // QITS_WORKSPACES_AGENT_CONFIG_REPOSITORY_PATH
	AttentionIdleAfter        time.Duration // QITS_WORKSPACES_ATTENTION_IDLE_AFTER, 30m
	AttentionBlockedAfter     time.Duration // QITS_WORKSPACES_ATTENTION_BLOCKED_AFTER, 30m
	AttentionRequestOverdue   time.Duration // QITS_WORKSPACES_ATTENTION_REQUEST_OVERDUE_AFTER, 3h
	StandingReconcileInterval time.Duration // QITS_WORKSPACES_STANDING_RECONCILE_INTERVAL, 2m
	Goals                     bool          // QITS_WORKSPACES_AGENT_GOALS, true
	GoalSettle                time.Duration // QITS_WORKSPACES_AGENT_GOAL_SETTLE, 10s
	GoalQuiet                 time.Duration // QITS_WORKSPACES_AGENT_GOAL_QUIET, 5m: how long an agent is idle before it gets a goal
	Workers                   bool          // QITS_WORKSPACES_WORKERS_ENABLED, true: workers can be created (qits-5421)
}

// AgentDefaults are the Java defaults.
func AgentDefaults() Agents {
	return Agents{
		SweepInterval: 5 * time.Second, StoppedSlotReleaseAfter: 2 * time.Minute,
		NudgeAfter: 20 * time.Minute, NudgeLimit: 3, StaleIdleAfter: 65 * time.Minute,
		UnaskedExitWindow: 10 * time.Minute, ClosedBranchCheckEvery: 5 * time.Minute, CleanupIdle: 30 * time.Second,
		FailedSlotCleanupAfter: 24 * time.Hour, ProvisionFailureLimit: 3, ProvisionAlarmCount: 5,
		ProvisionAlarmWindow: time.Hour, LaunchWindow: 15 * time.Minute, SettleBeforeTurn: 2 * time.Second, UnheardAfter: 5 * time.Minute, RequestTimeout: 30 * time.Second,
		ActivityEndedTTL: 30 * time.Minute, ActivitySweepInterval: 60 * time.Second,
		AttentionIdleAfter: 30 * time.Minute, AttentionBlockedAfter: 30 * time.Minute, AttentionRequestOverdue: 3 * time.Hour,
		StandingReconcileInterval: 2 * time.Minute, Goals: true, GoalSettle: 10 * time.Second, GoalQuiet: 5 * time.Minute, Workers: true,
	}
}

func loadAgents() (Agents, error) {
	a := AgentDefaults()
	durations := []struct {
		name string
		to   *time.Duration
	}{
		{"QITS_WORKSPACES_AGENT_SWEEP_INTERVAL", &a.SweepInterval},
		{"QITS_WORKSPACES_AGENT_STOPPED_SLOT_RELEASE_AFTER", &a.StoppedSlotReleaseAfter},
		{"QITS_WORKSPACES_AGENT_NUDGE_AFTER", &a.NudgeAfter},
		{"QITS_WORKSPACES_AGENT_STALE_IDLE_AFTER", &a.StaleIdleAfter},
		{"QITS_WORKSPACES_AGENT_UNASKED_EXIT_REQUEUE_WINDOW", &a.UnaskedExitWindow},
		{"QITS_WORKSPACES_AGENT_CLOSED_BRANCH_CHECK_EVERY", &a.ClosedBranchCheckEvery},
		{"QITS_WORKSPACES_AGENT_CLEANUP_IDLE", &a.CleanupIdle},
		{"QITS_WORKSPACES_AGENT_FAILED_SLOT_CLEANUP_AFTER", &a.FailedSlotCleanupAfter},
		{"QITS_WORKSPACES_PROVISION_FAILURE_ALARM_WINDOW", &a.ProvisionAlarmWindow},
		{"QITS_WORKSPACES_AGENT_DISPATCH_LAUNCH_WINDOW", &a.LaunchWindow},
		{"QITS_WORKSPACES_AGENT_SETTLE_BEFORE_TURN", &a.SettleBeforeTurn},
		{"QITS_WORKSPACES_AGENT_UNHEARD_AFTER", &a.UnheardAfter},
		{"QITS_WORKSPACES_AGENT_DISPATCH_REQUEST_TIMEOUT", &a.RequestTimeout},
		{"QITS_WORKSPACES_AGENT_ACTIVITY_ENDED_TTL", &a.ActivityEndedTTL},
		{"QITS_WORKSPACES_AGENT_ACTIVITY_SWEEP_INTERVAL", &a.ActivitySweepInterval},
		{"QITS_WORKSPACES_ATTENTION_IDLE_AFTER", &a.AttentionIdleAfter},
		{"QITS_WORKSPACES_ATTENTION_BLOCKED_AFTER", &a.AttentionBlockedAfter},
		{"QITS_WORKSPACES_ATTENTION_REQUEST_OVERDUE_AFTER", &a.AttentionRequestOverdue},
		{"QITS_WORKSPACES_STANDING_RECONCILE_INTERVAL", &a.StandingReconcileInterval},
		{"QITS_WORKSPACES_AGENT_GOAL_SETTLE", &a.GoalSettle},
		{"QITS_WORKSPACES_AGENT_GOAL_QUIET", &a.GoalQuiet},
	}
	for _, d := range durations {
		v, err := duration(d.name, *d.to)
		if err != nil {
			return a, err
		}
		*d.to = v
	}
	ints := []struct {
		name string
		to   *int
	}{
		{"QITS_WORKSPACES_AGENT_NUDGE_LIMIT", &a.NudgeLimit},
		{"QITS_WORKSPACES_AGENT_PROVISION_FAILURE_LIMIT", &a.ProvisionFailureLimit},
		{"QITS_WORKSPACES_PROVISION_FAILURE_ALARM_COUNT", &a.ProvisionAlarmCount},
	}
	for _, i := range ints {
		raw := get(i.name, "")
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return a, fmt.Errorf("%s: %q is not a whole number of zero or more", i.name, raw)
		}
		*i.to = n
	}
	for _, b := range []struct {
		name string
		to   *bool
	}{
		{"QITS_WORKSPACES_AGENT_DISPATCH_COMPACT_BEFORE_TURN", &a.CompactBeforeTurn},
		{"QITS_WORKSPACES_AGENT_GOALS", &a.Goals},
		{"QITS_WORKSPACES_WORKERS_ENABLED", &a.Workers},
	} {
		switch get(b.name, strconv.FormatBool(*b.to)) {
		case "true":
			*b.to = true
		case "false":
			*b.to = false
		default:
			return a, fmt.Errorf("%s: true or false", b.name)
		}
	}
	a.AgentConfigRepositoryID = get("QITS_WORKSPACES_AGENT_CONFIG_REPOSITORY_ID", "")
	a.AgentConfigRepositoryPath = get("QITS_WORKSPACES_AGENT_CONFIG_REPOSITORY_PATH", "")
	return a, nil
}
