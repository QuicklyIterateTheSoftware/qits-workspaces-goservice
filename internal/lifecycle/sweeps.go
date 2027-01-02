package lifecycle

import (
	"context"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
)

// EgressLogins reads non-secret shared harness login status from qits-egress.
type EgressLogins interface {
	ClaudeCredential(ctx context.Context) (egress.ClaudeStatus, error)
	AgyCredential(ctx context.Context) (egress.AgyStatus, error)
}

// LoginIssueSweeper opens and resolves login issues during ReconcileLogins.
type LoginIssueSweeper interface {
	Sweep(ctx context.Context, now time.Time) error
}

// tokenGrace is how young a token the commission reconcile leaves alone: a
// start mints it before the row names it.
const tokenGrace = 10 * time.Minute

// reapedKinds are the token context kinds the commission reconcile reaps:
// the workspaces', the agents' (workspace or workspace-admin, agent-<id>) and the standing
// agents' (project-agent), and the project agents' (ProjectTokenKinds).
var reapedKinds = func() map[string]bool {
	kinds := map[string]bool{"workspace": true, "workspace-admin": true, "project-agent": true, imagePullKind: true}
	for _, k := range ProjectTokenKinds {
		kinds[k] = true
	}
	return kinds
}()

// Logins holds the shared qits-egress harness sign-in absence state: which
// harness lacks a usable login, and since when. The agent machinery reads it.
func (s *Service) Logins() *Logins { return s.logins }

// Logins holds shared egress harness sign-in absences.
type Logins struct {
	mu           sync.Mutex
	claudeAbsent time.Time
	agyAbsent    time.Time
}

// Absence is a harness sign-in that is currently unavailable.
type Absence struct {
	TargetID, TargetName, Harness string
	Since                         time.Time
}

func (l *Logins) observeEgress(claudeUnavailable, agyUnavailable bool, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	wasClaude := !l.claudeAbsent.IsZero()
	wasAgy := !l.agyAbsent.IsZero()
	if claudeUnavailable {
		if l.claudeAbsent.IsZero() {
			l.claudeAbsent = now
		}
	} else {
		l.claudeAbsent = time.Time{}
	}
	if agyUnavailable {
		if l.agyAbsent.IsZero() {
			l.agyAbsent = now
		}
	} else {
		l.agyAbsent = time.Time{}
	}
	isClaude := !l.claudeAbsent.IsZero()
	isAgy := !l.agyAbsent.IsZero()
	return wasClaude != isClaude || wasAgy != isAgy
}

// Absent reports whether harness (CLAUDE or AGY) lacks a usable shared login in qits-egress.
func (l *Logins) Absent(_ string, harness string) (Absence, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	which, since := "claude", l.claudeAbsent
	if strings.EqualFold(harness, apigen.AgentHarnessAgy.String()) {
		which, since = "agy", l.agyAbsent
	}
	if since.IsZero() {
		return Absence{}, false
	}
	return Absence{TargetName: "qits-egress", Harness: which, Since: since}, true
}

// --- the sweeps -----------------------------------------------------------------------------

// Run runs the lifecycle sweeps until ctx ends, each at once and then every interval:
// the ad-hoc lease reconcile (and lease-less / dead-start cleanup), the nodes-control
// container watch, waiting starts, directory sweep, login reconcile and token reaping.
// It returns when every sweep and daemon wait has stopped.
func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
	var wg sync.WaitGroup
	every := func(interval time.Duration, fn func(context.Context)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				fn(ctx)
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	every(s.Settings.LeaseReconcile, s.ReconcileLeases)
	if s.Containers != nil && s.Settings.ContainerReconcile > 0 {
		every(s.Settings.ContainerReconcile, s.ReconcileContainers)
		every(deskCheck, s.TellOfDeskWaits)
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runWaiting(ctx)
		}()
	}
	if s.Containers != nil && s.Settings.StandbyReconcile > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runStandby(ctx)
		}()
	}
	if s.Containers != nil && s.Settings.DirectorySweep > 0 {
		every(s.Settings.DirectorySweep, s.SweepDirectories)
	}
	every(s.Settings.LoginReconcile, s.ReconcileLogins)
	every(s.Settings.CommissionReconcile, func(ctx context.Context) { s.ReapTokens(ctx) })
	wg.Wait()
	s.wg.Wait()
}

// SetBackground sets the context work outliving a request runs under, as Run
// does: for a service whose sweeps are not run.
func (s *Service) SetBackground(ctx context.Context) {
	s.mu.Lock()
	s.base = ctx
	s.mu.Unlock()
}

// Wait waits for the daemon waits in flight.
func (s *Service) Wait() { s.wg.Wait() }

// ReconcileLeases reconciles local ad-hoc leases, stops lease-less rows and ends dead starts.
func (s *Service) ReconcileLeases(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := s.now()
	s.endUnreported(ctx, now)
	moved := s.reconcile(ctx, now)
	moved = append(moved, s.stopLeaseless(ctx, s.Settings.LeaselessGrace, now)...)
	moved = append(moved, s.endDeadStarts(ctx, s.Settings.LeaselessGrace, now)...)
	s.pruneKept(ctx, now)
	if len(moved) > 0 {
		s.Agents.Kick()
	}
}

// ReconcileLogins polls qits-egress for shared Claude and Antigravity login
// availability, updates workspace attention state, and sweeps LoginIssues.
func (s *Service) ReconcileLogins(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if s.Egress == nil {
		return
	}
	now := s.now()
	claudeSt, claudeErr := s.Egress.ClaudeCredential(ctx)
	agySt, agyErr := s.Egress.AgyCredential(ctx)
	if claudeErr != nil && agyErr != nil {
		s.log().Warn("could not read harness login status from qits-egress; the next pass tries again")
		return
	}
	claudeUnavailable := claudeErr == nil && (!claudeSt.Held || !claudeSt.Usable)
	agyUnavailable := agyErr == nil && agySt.Held && !agySt.Usable
	if s.logins.observeEgress(claudeUnavailable, agyUnavailable, now) {
		s.Agents.LoginsChanged()
	}
	if s.LoginIssues != nil {
		if err := s.LoginIssues.Sweep(ctx, now); err != nil {
			s.log().Warn("could not sweep login issues; the next pass tries again", "error", err)
		}
	}
}

// ReapTokens is Java CommissionReconciler.reapWorkspaceTokens: every
// workspace token this service minted that no live row or agent holds, and
// that is older than tokenGrace, is deleted. It answers how many. A standing
// agent's project-agent token is reaped the same way once no live agent holds
// it (qits-4742): a retired agent's, or one a failed revocation left.
func (s *Service) ReapTokens(ctx context.Context) int {
	if ctx.Err() != nil {
		return 0
	}
	held, err := s.Tokens.List(ctx)
	if err != nil {
		s.log().Warn("the workspace token reconcile did not complete", "error", err)
		return 0
	}
	claimed := map[string]bool{}
	rows, err := s.q.LiveWorkspaceTokenIDs(ctx)
	if err != nil {
		s.log().Warn("the workspace token reconcile did not complete", "error", err)
		return 0
	}
	agents, err := s.q.LiveAgentTokenIDs(ctx)
	if err != nil {
		s.log().Warn("the workspace token reconcile did not complete", "error", err)
		return 0
	}
	for _, id := range append(rows, agents...) {
		claimed[id] = true
	}
	cutoff, dead := s.now().Add(-tokenGrace), s.now().Add(-imagePullLife)
	reaped := 0
	for _, t := range held {
		if !reapedKinds[t.ContextKind] || t.TokenID == "" || claimed[t.TokenID] {
			continue
		}
		if t.CreatedAt == nil || t.CreatedAt.After(cutoff) { // undated, it may be young
			continue
		}
		if t.ContextKind == imagePullKind && t.CreatedAt.After(dead) { // a node may still pull with it
			continue
		}
		s.log().Info("deleting a token no live container or agent holds", "token", t.TokenID, "kind", t.ContextKind, "context", t.ContextID)
		s.Tokens.Delete(ctx, t.TokenID)
		reaped++
	}
	return reaped
}
