package readapi

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// ListWorkspaceHistory answers GET /workspaces/api/history.
func (a API) ListWorkspaceHistory(ctx context.Context, call apigen.ListWorkspaceHistoryCall) (apigen.ListWorkspaceHistoryAnswer, error) {
	return calls.Refusals[apigen.ListWorkspaceHistoryAnswer]{403: apigen.ListWorkspaceHistory403, 404: apigen.ListWorkspaceHistory404, 409: apigen.ListWorkspaceHistory409, 503: apigen.ListWorkspaceHistory503}.Of(a.listWorkspaceHistory(ctx, call))
}

// GetWorkspaceHistory answers GET /workspaces/api/history/{id}.
func (a API) GetWorkspaceHistory(ctx context.Context, call apigen.GetWorkspaceHistoryCall) (apigen.GetWorkspaceHistoryAnswer, error) {
	return calls.Refusals[apigen.GetWorkspaceHistoryAnswer]{403: apigen.GetWorkspaceHistory403, 404: apigen.GetWorkspaceHistory404}.Of(a.getWorkspaceHistory(ctx, call))
}

// UpdateWorkspaceHistory answers PATCH /workspaces/api/history/{id}.
func (a API) UpdateWorkspaceHistory(ctx context.Context, call apigen.UpdateWorkspaceHistoryCall) (apigen.UpdateWorkspaceHistoryAnswer, error) {
	return calls.Refusals[apigen.UpdateWorkspaceHistoryAnswer]{400: apigen.UpdateWorkspaceHistory400, 403: apigen.UpdateWorkspaceHistory403, 404: apigen.UpdateWorkspaceHistory404, 413: apigen.UpdateWorkspaceHistory413}.Of(a.updateWorkspaceHistory(ctx, call))
}

// ListOpenWorkspaces answers GET /workspaces/api/work/workspaces.
func (a API) ListOpenWorkspaces(ctx context.Context, call apigen.ListOpenWorkspacesCall) (apigen.ListOpenWorkspacesAnswer, error) {
	return a.listOpenWorkspaces(ctx, call)
}

// ListWorkItemWorkspaces answers GET /workspaces/api/work/{workRef}/workspaces.
func (a API) ListWorkItemWorkspaces(ctx context.Context, call apigen.ListWorkItemWorkspacesCall) (apigen.ListWorkItemWorkspacesAnswer, error) {
	return a.listWorkItemWorkspaces(ctx, call)
}

// ListLaunchPins answers GET /workspaces/api/pins.
func (a API) ListLaunchPins(ctx context.Context, call apigen.ListLaunchPinsCall) (apigen.ListLaunchPinsAnswer, error) {
	return a.listLaunchPins(ctx, call)
}
