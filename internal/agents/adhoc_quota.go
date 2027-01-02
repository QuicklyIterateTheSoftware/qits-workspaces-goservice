package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Automatic weekly-quota handover & transition sweep for ad-hoc agents (qits-5991).
//
// When an idle ad-hoc agent's harness has a WEEKLY provider_quota row with used_percent > 97%
// and resets_at - now > 1h:
//  - If an alternative harness is signed in on the agent's workspace daemon (GET /agents/available)
//    and not throttled, start a cancelable automatic ad-hoc transition to it.
//  - If all alternative harnesses are also throttled or unavailable, start a handover-only
//    decommission (target_harness = nil) so the handover is persisted for the leader.

const (
	weeklyQuotaHandoverPercent  = 97.0
	weeklyQuotaHandoverHeadroom = time.Hour
	quotaSweepRequestedBy       = "quota-sweep"
)

// weeklyQuotaOverLimit reports whether row r triggers automatic weekly-quota handover at now.
func weeklyQuotaOverLimit(r store.ProviderQuota, now time.Time) bool {
	return r.QuotaWindow == apigen.QuotaWindowWeekly.String() &&
		r.UsedPercent > weeklyQuotaHandoverPercent &&
		r.ResetsAt != nil &&
		r.ResetsAt.Sub(now) > weeklyQuotaHandoverHeadroom &&
		quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow).After(now)
}

// harnessThrottledAt reports whether harness/group is currently throttled (either at usedUp on any
// active window or over the weekly handover threshold with >1h until reset).
func harnessThrottledAt(quotas []store.ProviderQuota, harness, group string, now time.Time) bool {
	for _, r := range quotas {
		if r.Harness != harness || r.QuotaGroup != group {
			continue
		}
		if !quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow).After(now) {
			continue
		}
		if r.UsedPercent >= usedUp || weeklyQuotaOverLimit(r, now) {
			return true
		}
	}
	return false
}

// weeklyQuotaFor returns the WEEKLY quota row triggering handover for harness/group at now, or nil.
func weeklyQuotaFor(quotas []store.ProviderQuota, harness, group string, now time.Time) *store.ProviderQuota {
	for i := range quotas {
		r := quotas[i]
		if r.Harness == harness && r.QuotaGroup == group && weeklyQuotaOverLimit(r, now) {
			return &r
		}
	}
	return nil
}

// sweepAdhocQuota checks idle ad-hoc agents against WEEKLY provider_quota > 97% (reset > 1h away)
// and starts a cancelable transition or handover-only decommission. Caller holds adhocLock.
func (s *Service) sweepAdhocQuota(ctx context.Context) {
	now := s.now()
	quotas, err := s.q.ListProviderQuotas(ctx)
	if err != nil {
		s.warn("ad-hoc quota sweep", err)
		return
	}
	anyOver := false
	for _, r := range quotas {
		if weeklyQuotaOverLimit(r, now) {
			anyOver = true
			break
		}
	}
	if !anyOver {
		return
	}
	rows, err := s.q.ListActiveAdhocAgents(ctx)
	if err != nil {
		s.warn("ad-hoc quota sweep", err)
		return
	}
	for _, a := range rows {
		s.warn("ad-hoc quota sweep", s.sweepAdhocQuotaAgent(ctx, a, quotas, now))
	}
}

func (s *Service) sweepAdhocQuotaAgent(ctx context.Context, a store.AgentWorktree, quotas []store.ProviderQuota, now time.Time) error {
	if a.HarnessPinned {
		return nil
	}
	if a.RunState != apigen.AgentRunStateRunning.String() || a.WorkspaceID == nil ||
		a.PendingText != nil || a.SaidID != nil || waitsForQuota(a) || removalGoesOn(a) {
		return nil
	}
	w, err := s.activeWorkspace(ctx, *a.WorkspaceID)
	if err != nil || w == nil || !liveRuntime(*w) || s.heldForReplace(w) ||
		!s.daemonLive(w.ID) || !s.isStarted(a.ID) {
		return err
	}
	// Only trigger when the agent is idle and not mid-person-dialog.
	if !s.readsIdle(a) || s.dialogOpen(a) {
		return nil
	}
	// Skip agents that already have any transition row (active, completed, failed, or cancelled by leader).
	if _, err := s.q.GetAgentTransition(ctx, a.ID); err == nil {
		return nil
	} else if !isNoRows(err) {
		return err
	}
	group, ok := s.quotaGroupForAgent(ctx, a)
	if !ok {
		return nil
	}
	over := weeklyQuotaFor(quotas, a.Harness, group, now)
	if over == nil {
		return nil
	}
	alt := s.pickAlternativeAdhocHarness(ctx, w.ID, a.Harness, quotas, now)
	reason := fmt.Sprintf("automatic weekly quota handover (%.0f%% used on %s, resets at %s)",
		over.UsedPercent, a.Harness, over.ResetsAt.UTC().Format(time.RFC3339))
	var target resolvedTransitionTarget
	if alt != nil {
		target = resolvedHarnessTarget(*alt, a.AdminAgent)
	}
	return s.startAdhocTransition(ctx, a, *w, target, reason, quotaSweepRequestedBy, true)
}

func (s *Service) quotaGroupForAgent(ctx context.Context, a store.AgentWorktree) (string, bool) {
	if group, ok := quotaGroupOf(a.Harness, deref(a.QuotaModel)); ok {
		return group, true
	}
	model, err := s.q.FindQuotaModel(ctx, a.Harness)
	if err != nil {
		return "", false
	}
	return quotaGroupOf(a.Harness, model)
}

// pickAlternativeAdhocHarness asks the workspace daemon which harnesses are signed in and returns
// the first unthrottled alternative harness, or nil if none is available.
func (s *Service) pickAlternativeAdhocHarness(ctx context.Context, rowID int64, currentHarness string, quotas []store.ProviderQuota, now time.Time) *string {
	caps, ok := s.availableHarnessesOn(ctx, rowID)
	if !ok {
		return nil
	}
	for _, c := range caps {
		h := c.Harness.String()
		if h == "" || h == currentHarness || !c.Authenticated || c.ProbeFailed {
			continue
		}
		if h == apigen.AgentHarnessAgy.String() && s.AgyTermsAccepted != nil && !s.AgyTermsAccepted(ctx) {
			continue
		}
		group := quotaGroupAny
		if h == apigen.AgentHarnessAgy.String() {
			if model, err := s.q.FindQuotaModel(ctx, h); err == nil {
				if g, ok := quotaGroupOf(h, model); ok {
					group = g
				}
			}
			// If AGY has no known model yet, check whether any AGY group is unthrottled.
			if group == quotaGroupAny {
				if harnessThrottledAt(quotas, h, quotaGemini, now) && harnessThrottledAt(quotas, h, quotaThirdPart, now) {
					continue
				}
				return &h
			}
		}
		if harnessThrottledAt(quotas, h, group, now) {
			continue
		}
		return &h
	}
	return nil
}

// availableHarnessesOn reads GET /agents/available from the workspace daemon.
func (s *Service) availableHarnessesOn(ctx context.Context, rowID int64) ([]apigen.HarnessCapabilities, bool) {
	a, err := s.call(ctx, rowID, http.MethodGet, "agents/available", nil, nil)
	if err != nil || a == nil || a.Status < 200 || a.Status >= 300 {
		return nil, false
	}
	var out apigen.AvailableHarnesses
	if err := json.Unmarshal(a.Body, &out); err != nil {
		return nil, false
	}
	return out.Capabilities, true
}
