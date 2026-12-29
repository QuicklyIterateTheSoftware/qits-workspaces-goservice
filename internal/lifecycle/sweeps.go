package lifecycle

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-system-golib/targetevents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

// The durable listeners' consumer ids: storage, never renamed.
const (
	LeaseListenerID = "qits-workspaces-goservice.TargetLeaseEvents"
	LoginListenerID = "qits-workspaces-goservice.TargetLoginEvents"
)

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

// Listeners are the lifecycle's durable listeners, for eventstream.Options:
// qits-system's TargetLeaseChanged of this service's WORKSPACE leases and
// every TargetLoginChanged. A handler never fails the claim: what it could
// not apply, the reconcile applies.
func (s *Service) Listeners() []eventstream.Listener {
	return []eventstream.Listener{
		{
			ConsumerID: LeaseListenerID,
			Names:      []string{targetevents.NameTargetLeaseChanged},
			Selects: func(f eventstream.Frame) bool {
				e, err := targetevents.LeaseChanged(f)
				return err == nil && e.OwnerApp == OwnerApp && e.SlotType == string(leases.SlotWorkspace)
			},
			Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
				s.onLeaseChanged(ctx, f)
				return nil
			},
		},
		{
			ConsumerID: LoginListenerID,
			Names:      []string{targetevents.NameTargetLoginChanged},
			Handle: func(_ context.Context, _ pgx.Tx, f eventstream.Frame) error {
				s.onLoginChanged(f)
				return nil
			},
		},
	}
}

// onLeaseChanged is Java TargetLeaseEvents.onEvent: the event's lease is
// observed as qits-system reports it.
func (s *Service) onLeaseChanged(ctx context.Context, f eventstream.Frame) {
	e, err := targetevents.LeaseChanged(f)
	if err != nil || e.OwnerApp != OwnerApp || e.SlotType != string(leases.SlotWorkspace) {
		return
	}
	id := parseUUID(e.LeaseID)
	if id == nil {
		s.log().Debug("a TargetLeaseChanged names no lease id; ignored", "event", f.ID)
		return
	}
	l := leases.Lease{ID: id.String(), OwnerRef: e.OwnerRef, State: leases.LeaseState(e.State), TargetID: e.TargetID,
		ExitCode: e.ExitCode, Detail: e.Detail, OOMKills: e.OOMKills, OOMScope: e.OOMScope}
	if s.observe(ctx, l, true) == changed {
		s.Agents.Kick()
	}
}

func (s *Service) onLoginChanged(f eventstream.Frame) {
	e, err := targetevents.LoginChanged(f)
	if err != nil || parseUUID(e.TargetID) == nil {
		return
	}
	checked := e.OccurredAt
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(e.CheckedAt)); err == nil {
		checked = t
	}
	if s.logins.observe(login{TargetID: parseUUID(e.TargetID).String(), TargetName: e.TargetName,
		Claude: e.Claude, Kimi: e.Kimi, Agy: e.Agy, CheckedAt: checked}, s.now()) {
		s.log().Info("a target's sign-in changed; agents are evaluated again", "target", e.TargetID, "claude", e.Claude, "kimi", e.Kimi, "agy", e.Agy)
		s.Agents.LoginsChanged()
	}
}

// Logins is Java TargetLogins: which target lacks which harness sign-in,
// and since when. The agent machinery (qits-3344) reads it.
func (s *Service) Logins() *Logins { return s.logins }

// Logins holds each target's harness sign-ins.
type Logins struct {
	mu       sync.Mutex
	byTarget map[string]heldLogin
}

type login struct {
	TargetID, TargetName, Claude, Kimi, Agy string
	CheckedAt                               time.Time
}

type heldLogin struct {
	name                                string
	checkedAt                           time.Time
	claudeAbsent, kimiAbsent, agyAbsent time.Time
}

// Absence is a harness sign-in a target lacks.
type Absence struct {
	TargetID, TargetName, Harness string
	Since                         time.Time
}

func (l *Logins) observe(in login, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	before, had := l.byTarget[in.TargetID]
	if had && !before.checkedAt.IsZero() && !in.CheckedAt.IsZero() && in.CheckedAt.Before(before.checkedAt) {
		return false
	}
	after := nextLogin(before, had, in, now)
	l.byTarget[in.TargetID] = after
	return differs(before, had, after, true)
}

func (l *Logins) reconcile(listed []login, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := map[string]heldLogin{}
	moved := false
	for _, in := range listed {
		if in.TargetID == "" {
			continue
		}
		before, had := l.byTarget[in.TargetID]
		after := nextLogin(before, had, in, now)
		kept[in.TargetID] = after
		moved = moved || differs(before, had, after, true)
	}
	for id, gone := range l.byTarget {
		if _, ok := kept[id]; !ok {
			moved = moved || differs(gone, true, heldLogin{}, false)
		}
	}
	l.byTarget = kept
	return moved
}

// Absent is the sign-in a target lacks for harness (CLAUDE, KIMI or AGY).
func (l *Logins) Absent(targetID, harness string) (Absence, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, ok := l.byTarget[targetID]
	if !ok {
		return Absence{}, false
	}
	which, since := "claude", h.claudeAbsent
	switch {
	case strings.EqualFold(harness, apigen.AgentHarnessKimi.String()):
		which, since = "kimi", h.kimiAbsent
	case strings.EqualFold(harness, apigen.AgentHarnessAgy.String()):
		which, since = "agy", h.agyAbsent
	}
	if since.IsZero() {
		return Absence{}, false
	}
	name := h.name
	if strings.TrimSpace(name) == "" && len(targetID) >= 8 {
		name = targetID[:8]
	}
	return Absence{TargetID: targetID, TargetName: name, Harness: which, Since: since}, true
}

// targetName is the name qits-system last gave the target, "" when it gave none yet. It is held in
// memory alone: a target may be renamed, and a deleted one's name used again.
func (l *Logins) targetName(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.TrimSpace(l.byTarget[id.String()].name)
}

func nextLogin(before heldLogin, had bool, in login, now time.Time) heldLogin {
	at := in.CheckedAt
	if at.IsZero() {
		at = now
	}
	next := heldLogin{name: in.TargetName, checkedAt: in.CheckedAt}
	if next.name == "" && had {
		next.name = before.name
	}
	if next.checkedAt.IsZero() && had {
		next.checkedAt = before.checkedAt
	}
	next.claudeAbsent = absentSince(in.Claude, before.claudeAbsent, at)
	next.kimiAbsent = absentSince(in.Kimi, before.kimiAbsent, at)
	// A qits-system that predates agy sends no agy field: "" is UNKNOWN, never ABSENT.
	next.agyAbsent = absentSince(in.Agy, before.agyAbsent, at)
	return next
}

func absentSince(value string, held, at time.Time) time.Time {
	if !strings.EqualFold(strings.TrimSpace(value), "ABSENT") {
		return time.Time{}
	}
	if !held.IsZero() {
		return held
	}
	return at
}

func differs(before heldLogin, had bool, after heldLogin, have bool) bool {
	cb, kb, ab := had && !before.claudeAbsent.IsZero(), had && !before.kimiAbsent.IsZero(), had && !before.agyAbsent.IsZero()
	ca, ka, aa := have && !after.claudeAbsent.IsZero(), have && !after.kimiAbsent.IsZero(), have && !after.agyAbsent.IsZero()
	if cb != ca || kb != ka || ab != aa {
		return true
	}
	return (ca || ka || aa) && before.name != after.name
}

// --- the sweeps -----------------------------------------------------------------------------

// Run runs the sweeps Java schedules until ctx ends, each at once and then
// every interval: the lease reconcile (and the lease-less stop), the login
// reconcile, the stale-resolver refresh and the commission reconcile. It
// returns when every sweep and daemon wait has stopped.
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
	wg.Go(func() { s.followLeases(ctx) })
	if s.Containers != nil && s.Settings.ContainerReconcile > 0 {
		every(s.Settings.ContainerReconcile, s.ReconcileContainers)
		every(deskWaitCheck, s.TellOfDeskWaits)
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.runWaiting(ctx)
		}()
	}
	if s.Containers != nil && s.Settings.DirectorySweep > 0 {
		every(s.Settings.DirectorySweep, s.SweepDirectories)
	}
	every(s.Settings.LoginReconcile, s.ReconcileLogins)
	every(s.Settings.ResolverRefresh, func(ctx context.Context) { s.RefreshStale(ctx) })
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

// ReconcileLeases is Java TargetLeaseEvents.reconcile.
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

// ReconcileLogins is Java TargetLoginEvents.reconcile.
func (s *Service) ReconcileLogins(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	targets, err := s.Leases.ListTargets(ctx)
	if err != nil {
		s.log().Warn("could not list the targets' sign-ins; the next pass tries again", "error", err)
		return
	}
	listed := make([]login, 0, len(targets))
	for _, t := range targets {
		in := login{TargetID: t.ID, TargetName: t.Name}
		if id := parseUUID(t.ID); id != nil {
			in.TargetID = id.String()
		}
		if t.Login != nil {
			in.Claude, in.Kimi, in.Agy = t.Login.Claude, t.Login.Kimi, t.Login.Agy
			if t.Login.CheckedAt != nil {
				in.CheckedAt = *t.Login.CheckedAt
			}
		}
		listed = append(listed, in)
	}
	if s.logins.reconcile(listed, s.now()) {
		s.Agents.LoginsChanged()
	}
}

// refreshed is the generation a stale lease was refreshed to, and when.
type refreshed struct {
	generation int64
	at         time.Time
}

// Pass is what one stale-resolver pass did, by row id.
type Pass struct {
	Refreshed, Busy, Refused []int64
}

// RefreshStale is Java StaleResolverRefresh.refreshStale, its lease leg: a
// RUNNING lease whose container reads resolvers that are stale is refreshed
// (recreated on the same work volume) while its slot is idle, once per
// generation and cooldown.
func (s *Service) RefreshStale(ctx context.Context) Pass {
	var pass Pass
	if ctx.Err() != nil {
		return pass
	}
	listed, err := s.Leases.ListLeases(ctx, leases.ListFilter{})
	if err != nil {
		s.log().Debug("could not list the leases for stale resolvers; the next pass asks again", "error", err)
		return pass
	}
	ids := map[string]bool{}
	for _, l := range listed {
		ids[l.ID] = true
	}
	s.mu.Lock()
	for id := range s.refreshedTo {
		if !ids[id] {
			delete(s.refreshedTo, id)
		}
	}
	s.mu.Unlock()
	for _, l := range listed {
		leaseID := parseUUID(l.ID)
		if leaseID == nil || l.State != leases.StateRunning || !l.ResolversStale {
			continue
		}
		s.mu.Lock()
		done, ok := s.refreshedTo[l.ID]
		s.mu.Unlock()
		if ok && done.generation == l.Generation && s.now().Before(done.at.Add(s.Settings.RefreshCooldown)) {
			continue
		}
		row, err := s.q.FindWorkspaceByLease(ctx, *leaseID)
		if err != nil || row.Status != apigen.WorkspaceStatusActive.String() || row.RuntimeStatus != apigen.WorkspaceRuntimeStatusRunning.String() {
			continue
		}
		if why := s.notIdle(ctx, row.ID); why != "" {
			s.log().Debug("a lease reads stale resolvers, but its slot is not idle", "workspace", row.ID, "lease", l.ID, "why", why)
			pass.Busy = append(pass.Busy, row.ID)
			continue
		}
		daemonWasLive := s.Registry.Connected(row.ID)
		got, err := s.Leases.RefreshLease(ctx, l.ID)
		if err != nil {
			s.log().Info("qits-system refused to refresh a lease (resolvers stale)", "workspace", row.ID, "lease", l.ID, "error", err)
			pass.Refused = append(pass.Refused, row.ID)
			continue
		}
		s.mu.Lock()
		s.refreshedTo[l.ID] = refreshed{generation: got.Generation, at: s.now()}
		s.mu.Unlock()
		s.log().Info("refreshed a lease: resolvers stale; its container is recreated on the same work volume",
			"workspace", row.ID, "lease", l.ID, "generation", got.Generation)
		if daemonWasLive {
			s.awaitDaemonGone(ctx, row.ID)
		}
		pass.Refreshed = append(pass.Refreshed, row.ID)
	}
	return pass
}

func (s *Service) awaitDaemonGone(ctx context.Context, rowID int64) {
	deadline := s.now().Add(s.Settings.RefreshSettle)
	for s.Registry.Connected(rowID) && s.now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.pause):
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
