package agents

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The usage limits of the providers (qits-5705). The status line of an agent's harness is told how much of its
// provider's limits is used, and reports it here. Nobody asks a provider for it.
//
// When a report comes says little: an idle session repeats for hours what it was told last. So a report says how long
// ago its session first saw each value, and the value that was seen last counts, also a lower one: a provider gives
// quota back within a window. A CLI from before does not say it; of its values the higher one counts within one
// window (nextQuota).

const (
	// quotaKept is how long provider_quota_history keeps a row.
	quotaKept = 90 * 24 * time.Hour
	// sameWindow is how far apart two reset times of one window may be.
	sameWindow = 5 * time.Minute
	// quotaAhead is how much later than a whole window from now a reset may be. One beyond that is no reset
	// time, and would keep every true value out.
	quotaAhead = time.Hour
	// quotaClose is how far apart two values have to be seen for their order to be known: a report takes a moment.
	quotaClose = 5 * time.Second
	// quotaOldest bounds the age that a report says: the longest window, and a day.
	quotaOldest = 8 * 24 * time.Hour
	// usedUp is the used share, in percent, from which on a stop is taken for the limit's. A status line reports
	// once a minute at most, so the last share may be a little lower.
	usedUp         = 99
	maxQuotaRows   = 10000
	quotaGroupAny  = "" // a harness whose limits hold for all of its models
	quotaGemini    = "gemini"
	quotaThirdPart = "3p"
)

// quotaWindow is the length of a limit's window, 0 for one this service does not know.
func quotaWindow(window string) time.Duration {
	switch window {
	case apigen.QuotaWindowFiveHour.String():
		return 5 * time.Hour
	case apigen.QuotaWindowWeekly.String():
		return 7 * 24 * time.Hour
	}
	return 0
}

// quotaGroupOf is the group of limits that a harness's model counts to; ok = false when it is not known.
func quotaGroupOf(harness, model string) (group string, ok bool) {
	if harness != apigen.AgentHarnessAgy.String() {
		return quotaGroupAny, true
	}
	switch m := strings.ToLower(strings.TrimSpace(model)); {
	case m == "":
		return "", false
	case strings.HasPrefix(m, quotaGemini):
		return quotaGemini, true
	}
	return quotaThirdPart, true
}

// knownQuotaGroup: the harness's provider has limits of this group.
func knownQuotaGroup(harness, group string) bool {
	if harness == apigen.AgentHarnessAgy.String() {
		return group == quotaGemini || group == quotaThirdPart
	}
	return group == quotaGroupAny
}

// quotaEnd is when the value of a limit is over: at the reset, or without one a whole window after the report.
func quotaEnd(resetsAt *time.Time, reportedAt time.Time, window string) time.Time {
	if resetsAt != nil {
		return *resetsAt
	}
	return reportedAt.Add(quotaWindow(window))
}

// quotaValue is a limit as a report says it, seen by its session at ReportedAt.
type quotaValue struct {
	store.ProviderQuota
	// timed: the report says when its session saw the value. Else ReportedAt is when the report came.
	timed bool
}

// nextQuota is what a limit is after the report r at now, stored being what it was. write is false when r changes
// nothing.
func nextQuota(stored store.ProviderQuota, r quotaValue, now time.Time) (next store.ProviderQuota, write bool) {
	if !now.Before(quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow)) {
		return stored, false // of a window that is over
	}
	if !now.Before(quotaEnd(stored.ResetsAt, stored.ReportedAt, stored.QuotaWindow)) {
		return r.ProviderQuota, true
	}
	if !r.timed {
		return higherQuota(stored, r.ProviderQuota, true)
	}
	switch later := r.ReportedAt.Sub(stored.ReportedAt); {
	case later > quotaClose:
		if r.ResetsAt == nil && r.UsedPercent > 0 {
			r.ResetsAt = stored.ResetsAt
		}
		return r.ProviderQuota, true
	case later < -quotaClose:
		if stored.ResetsAt == nil && r.ResetsAt != nil && r.UsedPercent <= stored.UsedPercent {
			stored.ResetsAt = r.ResetsAt
			return stored, true
		}
		return stored, false
	case later < 0:
		r.ReportedAt = stored.ReportedAt // what is stored gets no older
		return higherQuota(stored, r.ProviderQuota, false)
	}
	return higherQuota(stored, r.ProviderQuota, true)
}

// higherQuota is nextQuota where nobody knows which value was seen last: a later reset is a new window, and within one
// the higher value stays. takesBack: r is not older, so that the session of the stored value may lower it.
func higherQuota(stored, r store.ProviderQuota, takesBack bool) (next store.ProviderQuota, write bool) {
	switch {
	case r.ResetsAt == nil:
	case stored.ResetsAt == nil:
		if stored.ReportedAt.Before(r.ResetsAt.Add(-quotaWindow(r.QuotaWindow))) {
			return r, true // from before this window began
		}
	case r.ResetsAt.After(stored.ResetsAt.Add(sameWindow)):
		return r, true
	case r.ResetsAt.Before(stored.ResetsAt.Add(-sameWindow)):
		return stored, false
	}
	switch {
	case r.UsedPercent >= stored.UsedPercent:
		if r.ResetsAt == nil {
			r.ResetsAt = stored.ResetsAt
		}
		return r, true
	case takesBack && r.SessionID == stored.SessionID: // the provider gave quota back
		return r, true
	case stored.ResetsAt == nil && r.ResetsAt != nil:
		stored.ResetsAt = r.ResetsAt
		return stored, true
	}
	return stored, false
}

// quotaMoved: the history gets a row of now, was being its last one.
func quotaMoved(was store.ProviderQuotaHistory, now store.ProviderQuota) bool {
	if math.Abs(now.UsedPercent-was.UsedPercent) >= 1 || (was.ResetsAt == nil) != (now.ResetsAt == nil) {
		return true
	}
	return was.ResetsAt != nil && was.ResetsAt.Sub(*now.ResetsAt).Abs() > sameWindow
}

// writeQuota keeps one reported limit, unless a newer value is there.
func writeQuota(ctx context.Context, q *store.Queries, value quotaValue, now time.Time) error {
	r := value.ProviderQuota
	key := store.LockProviderQuotaParams{Harness: r.Harness, QuotaGroup: r.QuotaGroup, QuotaWindow: r.QuotaWindow}
	for {
		first, err := q.InsertProviderQuota(ctx, store.InsertProviderQuotaParams(r))
		if err != nil {
			return err
		}
		if first > 0 {
			break
		}
		stored, err := q.LockProviderQuota(ctx, key)
		if isNoRows(err) {
			continue // concurrently pruned between insert and lock
		}
		if err != nil {
			return err
		}
		next, write := nextQuota(stored, value, now)
		if !write {
			return nil
		}
		if err := q.UpdateProviderQuota(ctx, store.UpdateProviderQuotaParams{UsedPercent: next.UsedPercent, ResetsAt: next.ResetsAt,
			ReportedAt: next.ReportedAt, SessionID: next.SessionID, AgentID: next.AgentID, Harness: r.Harness,
			QuotaGroup: r.QuotaGroup, QuotaWindow: r.QuotaWindow}); err != nil {
			return err
		}
		r = next
		break
	}
	was, err := q.LastProviderQuotaHistory(ctx, store.LastProviderQuotaHistoryParams(key))
	if err != nil && !isNoRows(err) {
		return err
	}
	if err == nil && !quotaMoved(was, r) {
		return nil
	}
	return q.InsertProviderQuotaHistory(ctx, store.InsertProviderQuotaHistoryParams{Harness: r.Harness, QuotaGroup: r.QuotaGroup,
		QuotaWindow: r.QuotaWindow, UsedPercent: r.UsedPercent, ResetsAt: r.ResetsAt, ReportedAt: r.ReportedAt, AgentID: r.AgentID})
}

// reportedLimit is a limit as it is stored, ok = false for one this service does not know.
func reportedLimit(a store.AgentWorktree, sessionID string, l apigen.ReportedLimit, now time.Time) (r quotaValue, ok bool) {
	group, length := strings.TrimSpace(deref(l.Group)), quotaWindow(l.Window)
	if length == 0 || !knownQuotaGroup(a.Harness, group) || (l.ResetsAt != nil && l.ResetsAt.After(now.Add(length+quotaAhead))) {
		return r, false
	}
	seen := now
	if l.AgeSeconds != nil {
		age := min(max(*l.AgeSeconds, 0), quotaOldest.Seconds())
		seen = now.Add(-time.Duration(age * float64(time.Second))).Truncate(time.Microsecond)
	}
	return quotaValue{store.ProviderQuota{Harness: a.Harness, QuotaGroup: group, QuotaWindow: l.Window,
		UsedPercent: math.Round(min(max(l.UsedPercent, 0), 100)*100) / 100, ResetsAt: micros(l.ResetsAt),
		ReportedAt: seen, SessionID: sessionID, AgentID: a.ID}, l.AgeSeconds != nil}, true
}

// ReportQuota keeps what the harness of the agent with this token was told of its provider's limits.
func (s *Service) ReportQuota(ctx context.Context, subject string, report apigen.QuotaReport) error {
	a, err := s.agentOfSubject(ctx, subject)
	if err != nil {
		return err
	}
	now := s.now().Truncate(time.Microsecond)
	if model := strings.TrimSpace(deref(report.Model)); model != "" {
		if err := s.q.SetAgentQuotaModel(ctx, store.SetAgentQuotaModelParams{ID: a.ID, Model: model, At: now}); err != nil {
			return err
		}
	}
	return s.writeQuotas(ctx, a, report.SessionID, report.Limits, now)
}

func (s *Service) writeQuotas(ctx context.Context, a store.AgentWorktree, sessionID string, limits []apigen.ReportedLimit, now time.Time) error {
	var known []quotaValue
	for _, l := range limits {
		if r, ok := reportedLimit(a, sessionID, l, now); ok {
			known = append(known, r)
		}
	}
	// In one order, as several agents report at once.
	slices.SortStableFunc(known, func(x, y quotaValue) int {
		return cmp.Or(cmp.Compare(x.QuotaGroup, y.QuotaGroup), cmp.Compare(x.QuotaWindow, y.QuotaWindow))
	})
	if len(known) == 0 {
		return nil
	}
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
	return s.pruneOmittedQuotas(ctx, a.Harness, known, now)
}

// pruneOmittedQuotas drops older windows of a harness and group that a newer timed report omitted.
// It runs outside the upsert transaction so concurrent reports cannot deadlock on row locks.
func (s *Service) pruneOmittedQuotas(ctx context.Context, harness string, known []quotaValue, now time.Time) error {
	for i := 0; i < len(known); {
		group := known[i].QuotaGroup
		var (
			windows []string
			freshAt time.Time
			hasTime bool
		)
		for ; i < len(known) && known[i].QuotaGroup == group; i++ {
			r := known[i]
			windows = append(windows, r.QuotaWindow)
			if r.timed && now.Before(quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow)) && (!hasTime || r.ReportedAt.After(freshAt)) {
				freshAt, hasTime = r.ReportedAt, true
			}
		}
		if !hasTime {
			continue
		}
		if _, err := s.q.DeleteOmittedProviderQuotas(ctx, store.DeleteOmittedProviderQuotasParams{
			Harness:    harness,
			QuotaGroup: group,
			Windows:    windows,
			Before:     freshAt.Add(-quotaClose),
		}); err != nil {
			return err
		}
	}
	return nil
}

// Quotas are the newest values of all limits, and the group each harness's workers use.
func (s *Service) Quotas(ctx context.Context) (apigen.Quotas, error) {
	out := apigen.Quotas{Quotas: []apigen.ProviderQuota{}, Harnesses: []apigen.HarnessQuotaGroup{}}
	rows, err := s.q.ListProviderQuotas(ctx)
	if err != nil {
		return out, err
	}
	for i, r := range rows {
		out.Quotas = append(out.Quotas, quotaView(r.Harness, r.QuotaGroup, r.QuotaWindow, r.UsedPercent, r.ResetsAt, r.ReportedAt))
		if i > 0 && rows[i-1].Harness == r.Harness {
			continue
		}
		h := apigen.HarnessQuotaGroup{Harness: harnessOrDefault(r.Harness), Group: nil}
		model, err := s.q.FindQuotaModel(ctx, r.Harness)
		if err != nil && !isNoRows(err) {
			return out, err
		}
		if group, ok := quotaGroupOf(r.Harness, model); ok {
			h.Group = trimmed(&group)
		}
		out.Harnesses = append(out.Harnesses, h)
	}
	return out, nil
}

// QuotaHistory is how the limits of a harness's provider moved from since on.
func (s *Service) QuotaHistory(ctx context.Context, harness apigen.AgentHarness, since time.Time) (apigen.QuotaHistory, error) {
	out := apigen.QuotaHistory{Entries: []apigen.ProviderQuota{}}
	rows, err := s.q.ListProviderQuotaHistory(ctx, store.ListProviderQuotaHistoryParams{Harness: harness.String(), Since: since, Most: maxQuotaRows})
	for _, r := range rows {
		out.Entries = append(out.Entries, quotaView(r.Harness, r.QuotaGroup, r.QuotaWindow, r.UsedPercent, r.ResetsAt, r.ReportedAt))
	}
	return out, err
}

func quotaView(harness, group, window string, used float64, resetsAt *time.Time, reportedAt time.Time) apigen.ProviderQuota {
	return apigen.ProviderQuota{Harness: harnessOrDefault(harness), Group: trimmed(&group),
		Window: enum.Of(apigen.ParseQuotaWindow, window), UsedPercent: used, ResetsAt: resetsAt, ReportedAt: reportedAt}
}

func (s *Service) sweepQuotaHistory(ctx context.Context) {
	_, err := s.q.DeleteProviderQuotaHistory(ctx, s.now().Add(-quotaKept))
	s.warn("quota history", err)
}

// usedUpLimit is the limit of the agent's provider that is used up now, the one that resets last when there are
// several. One whose reset is not known counts only when blind, and after any other. window, when it is not "", is the one
// asked for.
func (s *Service) usedUpLimit(ctx context.Context, q *store.Queries, a store.AgentWorktree, window string, blind bool, now time.Time) (*store.ProviderQuota, error) {
	group, ok := quotaGroupOf(a.Harness, deref(a.QuotaModel))
	if !ok {
		return nil, nil
	}
	rows, err := q.ListProviderQuotas(ctx)
	if err != nil {
		return nil, err
	}
	var last *store.ProviderQuota
	for _, r := range rows {
		if r.Harness != a.Harness || r.QuotaGroup != group || (window != "" && r.QuotaWindow != window) || r.UsedPercent < usedUp ||
			(r.ResetsAt == nil && !blind) || !quotaEnd(r.ResetsAt, r.ReportedAt, r.QuotaWindow).After(now) {
			continue
		}
		if last == nil || (r.ResetsAt != nil && (last.ResetsAt == nil || r.ResetsAt.After(*last.ResetsAt))) {
			last = &r
		}
	}
	return last, nil
}

// agentOfSubject is the ACTIVE agent whose own token has this subject, or the 404.
func (s *Service) agentOfSubject(ctx context.Context, subject string) (store.AgentWorktree, error) {
	const none = "No active agent matches this credential."
	if subject = strings.TrimSpace(subject); subject == "" {
		return store.AgentWorktree{}, notFound(none)
	}
	a, err := s.q.FindActiveAgentByTokenSubject(ctx, subject)
	if isNoRows(err) {
		return a, notFound(none)
	}
	return a, err
}
