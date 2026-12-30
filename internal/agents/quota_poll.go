package agents

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/egress"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Stale-quota refresh and passive header sync from qits-egress (qits-6027).
//
// qits-egress captures Anthropic's unified rate-limit headers passively on every proxied Claude
// response and supports on-demand refresh via GET /egress/api/claude-quota?refresh=true.
// On scheduler passes:
//  - When any active Claude quota window has usedPercent >= 95% and reportedAt is older than 1h
//    (or its reset time has passed without a newer report), actively refresh from qits-egress
//    (at most once per hour, respecting HTTP 429 backoff).
//  - Otherwise, sync the passively captured egress snapshot at most once per minute (zero
//    upstream Anthropic calls).

const (
	egressQuotaPassiveInterval = time.Minute
	egressQuotaStaleThreshold  = 95.0
	egressQuotaStaleAge        = time.Hour
	egressQuotaRefreshCooldown = time.Hour
	egressQuotaErrorBackoff    = 10 * time.Minute
	egressQuotaSessionID       = "egress-quota-poll"
)

// claudeQuotaNeedsRefresh reports whether the stored Claude quotas warrant an active upstream
// refresh at now: either an active window is >= 95% and older than 1h, or a window's reset time
// has passed since its last report.
func claudeQuotaNeedsRefresh(quotas []store.ProviderQuota, now time.Time) bool {
	claudeHarness := apigen.AgentHarnessClaude.String()
	for _, r := range quotas {
		if r.Harness != claudeHarness || r.QuotaGroup != quotaGroupAny {
			continue
		}
		end := quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow)
		if end.After(now) {
			if r.UsedPercent >= egressQuotaStaleThreshold && now.Sub(r.ReportedAt) > egressQuotaStaleAge {
				return true
			}
			continue
		}
		if r.ResetsAt != nil && now.After(*r.ResetsAt) && r.ReportedAt.Before(*r.ResetsAt) {
			return true
		}
	}
	return false
}

func (s *Service) pollEgressQuotas(ctx context.Context) {
	if s.EgressQuotas == nil {
		return
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	s.mu.Lock()
	passiveAt := s.egressQuotaPassiveAt
	refreshAt := s.egressQuotaRefreshAt
	backoffUntil := s.egressQuotaBackoffUntil
	s.mu.Unlock()

	refreshDue := false
	canRefresh := (backoffUntil.IsZero() || !now.Before(backoffUntil)) &&
		(refreshAt.IsZero() || now.Sub(refreshAt) >= egressQuotaRefreshCooldown)
	passiveDue := passiveAt.IsZero() || now.Sub(passiveAt) >= egressQuotaPassiveInterval

	if !canRefresh && !passiveDue {
		return
	}
	if canRefresh {
		quotas, err := s.q.ListProviderQuotas(ctx)
		if err != nil {
			s.warn("egress quota poll", err)
			return
		}
		refreshDue = claudeQuotaNeedsRefresh(quotas, now)
	}
	if !refreshDue && !passiveDue {
		return
	}

	s.mu.Lock()
	s.egressQuotaPassiveAt = now
	if refreshDue {
		s.egressQuotaRefreshAt = now
	}
	s.mu.Unlock()

	snap, err := s.EgressQuotas.ClaudeQuota(ctx, refreshDue)
	if err != nil {
		if refreshDue {
			s.setEgressQuotaBackoff(now.Add(egressQuotaErrorBackoff))
		}
		s.warn("egress quota poll", err)
		return
	}
	if snap.RateLimitedUntil != nil && snap.RateLimitedUntil.After(now) {
		s.setEgressQuotaBackoff(*snap.RateLimitedUntil)
	} else if refreshDue && snap.RefreshError != nil {
		s.setEgressQuotaBackoff(now.Add(egressQuotaErrorBackoff))
	}

	if err := s.applyEgressClaudeQuotas(ctx, snap.Limits, now); err != nil {
		s.warn("egress quota poll", err)
	}
}

func (s *Service) setEgressQuotaBackoff(until time.Time) {
	s.mu.Lock()
	if until.After(s.egressQuotaBackoffUntil) {
		s.egressQuotaBackoffUntil = until
	}
	s.mu.Unlock()
}

func (s *Service) applyEgressClaudeQuotas(ctx context.Context, limits []egress.ClaudeQuotaLimit, now time.Time) error {
	var known []quotaValue
	for _, l := range limits {
		length := quotaWindow(l.Window)
		if length == 0 || math.IsNaN(l.UsedPercent) || math.IsInf(l.UsedPercent, 0) {
			continue
		}
		if l.ResetsAt != nil && l.ResetsAt.After(now.Add(length+quotaAhead)) {
			continue
		}
		observed := l.ObservedAt.UTC().Truncate(time.Microsecond)
		if observed.IsZero() || observed.After(now) {
			observed = now
		}
		known = append(known, quotaValue{
			ProviderQuota: store.ProviderQuota{
				Harness:     apigen.AgentHarnessClaude.String(),
				QuotaGroup:  quotaGroupAny,
				QuotaWindow: l.Window,
				UsedPercent: math.Round(min(max(l.UsedPercent, 0), 100)*100) / 100,
				ResetsAt:    micros(l.ResetsAt),
				ReportedAt:  observed,
				SessionID:   egressQuotaSessionID,
				AgentID:     uuid.Nil,
			},
			timed: true,
		})
	}
	if len(known) == 0 {
		return nil
	}
	slices.SortStableFunc(known, func(x, y quotaValue) int {
		return cmp.Compare(x.QuotaWindow, y.QuotaWindow)
	})
	if err := s.tx(ctx, func(q *store.Queries) error {
		for _, r := range known {
			if err := writeQuota(ctx, q, r, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return s.pruneOmittedQuotas(ctx, apigen.AgentHarnessClaude.String(), known, now)
}
