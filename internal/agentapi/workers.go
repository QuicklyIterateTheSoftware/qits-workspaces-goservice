package agentapi

import (
	"context"
	"net/http"
	"strings"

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
	maxRequestKey   = 200
	maxPerWorkspace = 10
	maxPerWorker    = 50
)

func requirePlatform(ctx context.Context) error {
	if desk.Bound(ctx) && !desk.IsPlatform(ctx) {
		return calls.Refuse(http.StatusForbidden, platformDeskOnly)
	}
	return nil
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
