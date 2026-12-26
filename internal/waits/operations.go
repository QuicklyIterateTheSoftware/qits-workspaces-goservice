package waits

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// ListAgentWaits answers GET /workspaces/api/agents/{agentId}/waits.
func (a API) ListAgentWaits(ctx context.Context, call apigen.ListAgentWaitsCall) (apigen.ListAgentWaitsAnswer, error) {
	return calls.Refusals[apigen.ListAgentWaitsAnswer]{400: apigen.ListAgentWaits400, 403: apigen.ListAgentWaits403, 404: apigen.ListAgentWaits404, 503: apigen.ListAgentWaits503}.Of(a.listAgentWaits(ctx, call))
}

// CreateAgentWait answers POST /workspaces/api/agents/{agentId}/waits.
func (a API) CreateAgentWait(ctx context.Context, call apigen.CreateAgentWaitCall) (apigen.CreateAgentWaitAnswer, error) {
	return calls.Refusals[apigen.CreateAgentWaitAnswer]{400: apigen.CreateAgentWait400, 403: apigen.CreateAgentWait403, 404: apigen.CreateAgentWait404, 409: apigen.CreateAgentWait409, 413: apigen.CreateAgentWait413, 503: apigen.CreateAgentWait503}.Of(a.createAgentWait(ctx, call))
}

// CancelAgentWait answers DELETE /workspaces/api/agents/{agentId}/waits/{waitId}.
func (a API) CancelAgentWait(ctx context.Context, call apigen.CancelAgentWaitCall) (apigen.CancelAgentWaitAnswer, error) {
	return calls.Refusals[apigen.CancelAgentWaitAnswer]{403: apigen.CancelAgentWait403, 404: apigen.CancelAgentWait404, 503: apigen.CancelAgentWait503}.Of(a.cancelAgentWait(ctx, call))
}

// ListDeskWaits answers GET /workspaces/api/desks/{projectId}/waits.
func (a API) ListDeskWaits(ctx context.Context, call apigen.ListDeskWaitsCall) (apigen.ListDeskWaitsAnswer, error) {
	return calls.Refusals[apigen.ListDeskWaitsAnswer]{400: apigen.ListDeskWaits400, 403: apigen.ListDeskWaits403, 404: apigen.ListDeskWaits404, 409: apigen.ListDeskWaits409, 503: apigen.ListDeskWaits503}.Of(a.listDeskWaits(ctx, call))
}

// CreateDeskWait answers POST /workspaces/api/desks/{projectId}/waits.
func (a API) CreateDeskWait(ctx context.Context, call apigen.CreateDeskWaitCall) (apigen.CreateDeskWaitAnswer, error) {
	return calls.Refusals[apigen.CreateDeskWaitAnswer]{400: apigen.CreateDeskWait400, 403: apigen.CreateDeskWait403, 404: apigen.CreateDeskWait404, 409: apigen.CreateDeskWait409, 413: apigen.CreateDeskWait413, 503: apigen.CreateDeskWait503}.Of(a.createDeskWait(ctx, call))
}

// CancelDeskWait answers DELETE /workspaces/api/desks/{projectId}/waits/{waitId}.
func (a API) CancelDeskWait(ctx context.Context, call apigen.CancelDeskWaitCall) (apigen.CancelDeskWaitAnswer, error) {
	return calls.Refusals[apigen.CancelDeskWaitAnswer]{400: apigen.CancelDeskWait400, 403: apigen.CancelDeskWait403, 404: apigen.CancelDeskWait404, 409: apigen.CancelDeskWait409, 503: apigen.CancelDeskWait503}.Of(a.cancelDeskWait(ctx, call))
}

// ListProjectAgentWaits answers GET /workspaces/api/project-agent/waits.
func (a API) ListProjectAgentWaits(ctx context.Context, call apigen.ListProjectAgentWaitsCall) (apigen.ListProjectAgentWaitsAnswer, error) {
	return calls.Refusals[apigen.ListProjectAgentWaitsAnswer]{400: apigen.ListProjectAgentWaits400, 403: apigen.ListProjectAgentWaits403, 404: apigen.ListProjectAgentWaits404, 503: apigen.ListProjectAgentWaits503}.Of(a.listProjectAgentWaits(ctx, call))
}

// CreateProjectAgentWait answers POST /workspaces/api/project-agent/waits.
func (a API) CreateProjectAgentWait(ctx context.Context, call apigen.CreateProjectAgentWaitCall) (apigen.CreateProjectAgentWaitAnswer, error) {
	return calls.Refusals[apigen.CreateProjectAgentWaitAnswer]{400: apigen.CreateProjectAgentWait400, 403: apigen.CreateProjectAgentWait403, 404: apigen.CreateProjectAgentWait404, 409: apigen.CreateProjectAgentWait409, 413: apigen.CreateProjectAgentWait413, 503: apigen.CreateProjectAgentWait503}.Of(a.createProjectAgentWait(ctx, call))
}

// CancelProjectAgentWait answers DELETE /workspaces/api/project-agent/waits/{waitId}.
func (a API) CancelProjectAgentWait(ctx context.Context, call apigen.CancelProjectAgentWaitCall) (apigen.CancelProjectAgentWaitAnswer, error) {
	return calls.Refusals[apigen.CancelProjectAgentWaitAnswer]{403: apigen.CancelProjectAgentWait403, 404: apigen.CancelProjectAgentWait404, 503: apigen.CancelProjectAgentWait503}.Of(a.cancelProjectAgentWait(ctx, call))
}

// ListWaits answers GET /workspaces/api/waits.
func (a API) ListWaits(ctx context.Context, call apigen.ListWaitsCall) (apigen.ListWaitsAnswer, error) {
	return calls.Refusals[apigen.ListWaitsAnswer]{400: apigen.ListWaits400, 403: apigen.ListWaits403, 404: apigen.ListWaits404, 409: apigen.ListWaits409, 503: apigen.ListWaits503}.Of(a.listWaits(ctx, call))
}

// CreateWait answers POST /workspaces/api/waits.
func (a API) CreateWait(ctx context.Context, call apigen.CreateWaitCall) (apigen.CreateWaitAnswer, error) {
	return calls.Refusals[apigen.CreateWaitAnswer]{400: apigen.CreateWait400, 403: apigen.CreateWait403, 404: apigen.CreateWait404, 409: apigen.CreateWait409, 413: apigen.CreateWait413, 503: apigen.CreateWait503}.Of(a.createWait(ctx, call))
}

// CancelWait answers DELETE /workspaces/api/waits/{waitId}.
func (a API) CancelWait(ctx context.Context, call apigen.CancelWaitCall) (apigen.CancelWaitAnswer, error) {
	return calls.Refusals[apigen.CancelWaitAnswer]{400: apigen.CancelWait400, 403: apigen.CancelWait403, 404: apigen.CancelWait404, 409: apigen.CancelWait409, 503: apigen.CancelWait503}.Of(a.cancelWait(ctx, call))
}
