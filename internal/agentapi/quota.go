package agentapi

import (
	"context"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The usage limits of the providers (qits-5705).

const (
	maxQuotaSession = 200
	maxQuotaModel   = 200
	maxQuotaLimits  = 20
)

// ReportQuota answers POST /workspaces/api/agents/me/quota.
func (a API) ReportQuota(ctx context.Context, call apigen.ReportQuotaCall) (apigen.ReportQuotaAnswer, error) {
	return calls.Refusals[apigen.ReportQuotaAnswer]{400: apigen.ReportQuota400, 404: apigen.ReportQuota404, 413: apigen.ReportQuota413}.Of(a.reportQuota(ctx, call))
}

func (a API) reportQuota(ctx context.Context, call apigen.ReportQuotaCall) (none apigen.ReportQuotaAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	switch {
	case strings.TrimSpace(b.SessionID) == "":
		return none, badRequest("sessionId is required")
	case len(b.SessionID) > maxQuotaSession:
		return none, badRequest("sessionId is too long")
	case b.Model != nil && len(*b.Model) > maxQuotaModel:
		return none, badRequest("model is too long")
	case len(b.Limits) > maxQuotaLimits:
		return none, badRequest("limits are more than 20")
	}
	subject := ""
	if c := auth.ClaimsFrom(ctx); c != nil {
		subject = c.Subject
	}
	return apigen.ReportQuota204(), a.Service.ReportQuota(ctx, subject, b)
}

// ListQuotas answers GET /workspaces/api/quotas.
func (a API) ListQuotas(ctx context.Context, _ apigen.ListQuotasCall) (apigen.ListQuotasAnswer, error) {
	out, err := a.Service.Quotas(ctx)
	return apigen.ListQuotas200(out), err
}

// ListQuotaHistory answers GET /workspaces/api/quotas/history.
func (a API) ListQuotaHistory(ctx context.Context, call apigen.ListQuotaHistoryCall) (none apigen.ListQuotaHistoryAnswer, _ error) {
	harness, err := call.Harness()
	if err != nil {
		return apigen.ListQuotaHistory400(apigen.APIError{Message: "harness is CLAUDE, KIMI or AGY"}), nil
	}
	since, err := call.Since()
	if err != nil {
		return apigen.ListQuotaHistory400(apigen.APIError{Message: "since is a time such as 2026-12-28T12:00:00Z"}), nil
	}
	out, err := a.Service.QuotaHistory(ctx, harness, since)
	return apigen.ListQuotaHistory200(out), err
}
