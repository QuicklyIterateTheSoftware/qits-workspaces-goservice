package agentapi

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/desk"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
)

// The workers (qits-5421): qits-projects creates and ends them, and the platform's desk may.

const (
	platformDeskOnly = "The workers are the platform's: a project's own desk creates and ends none."
	maxWorkerPrompt  = 65536
	maxWorkerReason  = 1000
	maxRequestKey    = 200
	maxPerWorkspace  = 10
	maxPerWorker     = 50
)

func requirePlatform(ctx context.Context) error {
	if desk.Bound(ctx) && !desk.IsPlatform(ctx) {
		return calls.Refuse(http.StatusForbidden, platformDeskOnly)
	}
	return nil
}

func isAgentOnlyCaller(ctx context.Context) bool {
	c := auth.ClaimsFrom(ctx)
	if c == nil {
		return false
	}
	return c.HasRole(api.Agent) &&
		!slices.ContainsFunc([]string{auth.RoleAdmin, roleAdminAg, desk.RoleDeskAdmin, desk.RoleDesk, auth.RoleSystem}, c.HasRole)
}

// ListWorkers answers GET /workspaces/api/workers.
func (a API) ListWorkers(ctx context.Context, call apigen.ListWorkersCall) (none apigen.ListWorkersAnswer, _ error) {
	ended, err := call.Ended()
	if err != nil {
		return none, err
	}
	out, err := a.Service.Workers(ctx, ended != nil && *ended)
	return apigen.ListWorkers200(out), err
}

// CreateWorker answers POST /workspaces/api/workers.
func (a API) CreateWorker(ctx context.Context, call apigen.CreateWorkerCall) (apigen.CreateWorkerAnswer, error) {
	return calls.Refusals[apigen.CreateWorkerAnswer]{400: apigen.CreateWorker400, 403: apigen.CreateWorker403, 409: apigen.CreateWorker409, 413: apigen.CreateWorker413, 503: apigen.CreateWorker503}.Of(a.createWorker(ctx, call))
}

func (a API) createWorker(ctx context.Context, call apigen.CreateWorkerCall) (none apigen.CreateWorkerAnswer, _ error) {
	if err := requirePlatform(ctx); err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	key, perWorkspace, perWorker := enum.Or(b.RequestKey), 1, 0
	if b.WorkersPerWorkspace != nil {
		perWorkspace = int(*b.WorkersPerWorkspace)
	}
	if b.PerWorker != nil {
		perWorker = int(*b.PerWorker)
		if perWorker < 1 || perWorker > maxPerWorker {
			return none, badRequest("perWorker must be 1 to 50")
		}
	}
	switch {
	case strings.TrimSpace(b.Prompt) == "":
		return none, badRequest("prompt is required")
	case len(b.Prompt) > maxWorkerPrompt:
		return none, badRequest("prompt is too long")
	case len(key) > maxRequestKey:
		return none, badRequest("requestKey is too long")
	case perWorkspace < 1 || perWorkspace > maxPerWorkspace:
		return none, badRequest("workersPerWorkspace must be 1 to 10")
	}
	w, err := a.Service.CreateWorker(ctx, b.Prompt, key, principal(ctx), perWorkspace, enum.Or(b.Harness), perWorker)
	return apigen.CreateWorker200(w), err
}

// EndWorker answers POST /workspaces/api/workers/{id}/end.
func (a API) EndWorker(ctx context.Context, call apigen.EndWorkerCall) (apigen.EndWorkerAnswer, error) {
	return calls.Refusals[apigen.EndWorkerAnswer]{400: apigen.EndWorker400, 403: apigen.EndWorker403, 404: apigen.EndWorker404, 413: apigen.EndWorker413}.Of(a.endWorker(ctx, call))
}

func (a API) endWorker(ctx context.Context, call apigen.EndWorkerCall) (none apigen.EndWorkerAnswer, _ error) {
	if err := requirePlatform(ctx); err != nil {
		return none, err
	}
	id, err := agentID(call.ID())
	if err != nil {
		return none, err
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	reason := enum.Or(b.Reason)
	if len(reason) > maxWorkerReason {
		return none, badRequest("reason is too long")
	}
	w, err := a.Service.EndWorker(ctx, id, reason, enum.Or(b.Force), principal(ctx))
	return apigen.EndWorker200(w), err
}

// RequestWorkerMemory answers POST /workspaces/api/workers/memory/requests (qits-5869).
func (a API) RequestWorkerMemory(ctx context.Context, call apigen.RequestWorkerMemoryCall) (apigen.RequestWorkerMemoryAnswer, error) {
	return calls.Refusals[apigen.RequestWorkerMemoryAnswer]{400: apigen.RequestWorkerMemory400, 403: apigen.RequestWorkerMemory403, 409: apigen.RequestWorkerMemory409, 413: apigen.RequestWorkerMemory413}.Of(a.requestWorkerMemory(ctx, call))
}

func (a API) requestWorkerMemory(ctx context.Context, call apigen.RequestWorkerMemoryCall) (none apigen.RequestWorkerMemoryAnswer, _ error) {
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	out, err := a.Service.RequestWorkerMemory(ctx, principal(ctx), b.Gb, b.Item, b.Reason)
	return apigen.RequestWorkerMemory200(out), err
}

// GetWorkerMemoryStatus answers GET /workspaces/api/workers/memory/status (qits-5869).
func (a API) GetWorkerMemoryStatus(ctx context.Context, call apigen.GetWorkerMemoryStatusCall) (apigen.GetWorkerMemoryStatusAnswer, error) {
	return calls.Refusals[apigen.GetWorkerMemoryStatusAnswer]{400: apigen.GetWorkerMemoryStatus400, 403: apigen.GetWorkerMemoryStatus403, 404: apigen.GetWorkerMemoryStatus404}.Of(a.getWorkerMemoryStatus(ctx, call))
}

func (a API) getWorkerMemoryStatus(ctx context.Context, call apigen.GetWorkerMemoryStatusCall) (none apigen.GetWorkerMemoryStatusAnswer, _ error) {
	out, err := a.Service.GetWorkerMemoryStatus(ctx, principal(ctx), isAgentOnlyCaller(ctx), call.Worker())
	return apigen.GetWorkerMemoryStatus200(out), err
}

// ListWorkerMemoryRequests answers GET /workspaces/api/workers/memory/requests (qits-5869).
func (a API) ListWorkerMemoryRequests(ctx context.Context, call apigen.ListWorkerMemoryRequestsCall) (apigen.ListWorkerMemoryRequestsAnswer, error) {
	return calls.Refusals[apigen.ListWorkerMemoryRequestsAnswer]{400: apigen.ListWorkerMemoryRequests400, 404: apigen.ListWorkerMemoryRequests404}.Of(a.listWorkerMemoryRequests(ctx, call))
}

func (a API) listWorkerMemoryRequests(ctx context.Context, call apigen.ListWorkerMemoryRequestsCall) (none apigen.ListWorkerMemoryRequestsAnswer, _ error) {
	state, err := call.State()
	if err != nil {
		return none, badRequest("invalid state")
	}
	includeAll, err := call.All()
	if err != nil {
		return none, badRequest("invalid all parameter")
	}
	var statePtr *apigen.WorkerMemoryRequestState
	if !state.IsZero() {
		statePtr = &state
	}
	out, err := a.Service.ListWorkerMemoryRequests(ctx, statePtr, call.Worker(), includeAll != nil && *includeAll)
	return apigen.ListWorkerMemoryRequests200(out), err
}

// GrantWorkerMemoryRequest answers POST /workspaces/api/workers/memory/requests/{id}/grant (qits-5869).
func (a API) GrantWorkerMemoryRequest(ctx context.Context, call apigen.GrantWorkerMemoryRequestCall) (apigen.GrantWorkerMemoryRequestAnswer, error) {
	return calls.Refusals[apigen.GrantWorkerMemoryRequestAnswer]{400: apigen.GrantWorkerMemoryRequest400, 403: apigen.GrantWorkerMemoryRequest403, 404: apigen.GrantWorkerMemoryRequest404, 409: apigen.GrantWorkerMemoryRequest409, 413: apigen.GrantWorkerMemoryRequest413}.Of(a.grantWorkerMemoryRequest(ctx, call))
}

func (a API) grantWorkerMemoryRequest(ctx context.Context, call apigen.GrantWorkerMemoryRequestCall) (none apigen.GrantWorkerMemoryRequestAnswer, _ error) {
	if err := requirePlatform(ctx); err != nil {
		return none, err
	}
	id, err := uuid.Parse(strings.TrimSpace(call.ID()))
	if err != nil {
		return none, badRequest("invalid memory request id")
	}
	b, err := calls.OptionalBody(bodies, call.Body)
	if err != nil {
		return none, err
	}
	out, err := a.Service.GrantWorkerMemoryRequest(ctx, id, b.Gb, enum.Or(b.Reason), principal(ctx))
	return apigen.GrantWorkerMemoryRequest200(out), err
}

// RefuseWorkerMemoryRequest answers POST /workspaces/api/workers/memory/requests/{id}/refuse (qits-5869).
func (a API) RefuseWorkerMemoryRequest(ctx context.Context, call apigen.RefuseWorkerMemoryRequestCall) (apigen.RefuseWorkerMemoryRequestAnswer, error) {
	return calls.Refusals[apigen.RefuseWorkerMemoryRequestAnswer]{400: apigen.RefuseWorkerMemoryRequest400, 403: apigen.RefuseWorkerMemoryRequest403, 404: apigen.RefuseWorkerMemoryRequest404, 409: apigen.RefuseWorkerMemoryRequest409, 413: apigen.RefuseWorkerMemoryRequest413}.Of(a.refuseWorkerMemoryRequest(ctx, call))
}

func (a API) refuseWorkerMemoryRequest(ctx context.Context, call apigen.RefuseWorkerMemoryRequestCall) (none apigen.RefuseWorkerMemoryRequestAnswer, _ error) {
	if err := requirePlatform(ctx); err != nil {
		return none, err
	}
	id, err := uuid.Parse(strings.TrimSpace(call.ID()))
	if err != nil {
		return none, badRequest("invalid memory request id")
	}
	b, err := calls.Body(bodies, call.Body)
	if err != nil {
		return none, err
	}
	out, err := a.Service.RefuseWorkerMemoryRequest(ctx, id, b.Reason, principal(ctx))
	return apigen.RefuseWorkerMemoryRequest200(out), err
}

// ReleaseWorkerMemory answers POST /workspaces/api/workers/memory/release (qits-5869).
func (a API) ReleaseWorkerMemory(ctx context.Context, call apigen.ReleaseWorkerMemoryCall) (apigen.ReleaseWorkerMemoryAnswer, error) {
	return calls.Refusals[apigen.ReleaseWorkerMemoryAnswer]{400: apigen.ReleaseWorkerMemory400, 403: apigen.ReleaseWorkerMemory403, 404: apigen.ReleaseWorkerMemory404, 413: apigen.ReleaseWorkerMemory413}.Of(a.releaseWorkerMemory(ctx, call))
}

func (a API) releaseWorkerMemory(ctx context.Context, call apigen.ReleaseWorkerMemoryCall) (none apigen.ReleaseWorkerMemoryAnswer, _ error) {
	agentOnly := isAgentOnlyCaller(ctx)
	if !agentOnly {
		if err := requirePlatform(ctx); err != nil {
			return none, err
		}
	}
	b, err := calls.OptionalBody(bodies, call.Body)
	if err != nil {
		return none, err
	}
	var idPtr *uuid.UUID
	if raw := strings.TrimSpace(enum.Or(b.ID)); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return none, badRequest("invalid memory request id")
		}
		idPtr = &parsed
	}
	out, err := a.Service.ReleaseWorkerMemory(ctx, principal(ctx), agentOnly, enum.Or(b.Item), idPtr, enum.Or(b.Worker))
	return apigen.ReleaseWorkerMemory200(out), err
}
