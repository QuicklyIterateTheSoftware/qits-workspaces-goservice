package workspaceapi

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// ListWorkspaces answers GET /workspaces/api/workspaces.
func (a API) ListWorkspaces(ctx context.Context, call apigen.ListWorkspacesCall) (apigen.ListWorkspacesAnswer, error) {
	return calls.Refusals[apigen.ListWorkspacesAnswer]{404: apigen.ListWorkspaces404, 409: apigen.ListWorkspaces409, 503: apigen.ListWorkspaces503}.Of(a.listWorkspaces(ctx, call))
}

// GetWorkspace answers GET /workspaces/api/workspaces/{id}.
func (a API) GetWorkspace(ctx context.Context, call apigen.GetWorkspaceCall) (apigen.GetWorkspaceAnswer, error) {
	return calls.Refusals[apigen.GetWorkspaceAnswer]{404: apigen.GetWorkspace404}.Of(a.getWorkspace(ctx, call))
}

// GetWorkspaceActiveProcess answers GET /workspaces/api/workspaces/{id}/active-process.
func (a API) GetWorkspaceActiveProcess(ctx context.Context, call apigen.GetWorkspaceActiveProcessCall) (apigen.GetWorkspaceActiveProcessAnswer, error) {
	return calls.Refusals[apigen.GetWorkspaceActiveProcessAnswer]{404: apigen.GetWorkspaceActiveProcess404}.Of(a.getWorkspaceActiveProcess(ctx, call))
}

// DeleteWorkspaceContainer answers POST /workspaces/api/workspaces/{id}/delete-container.
func (a API) DeleteWorkspaceContainer(ctx context.Context, call apigen.DeleteWorkspaceContainerCall) (apigen.DeleteWorkspaceContainerAnswer, error) {
	return calls.Refusals[apigen.DeleteWorkspaceContainerAnswer]{403: apigen.DeleteWorkspaceContainer403, 404: apigen.DeleteWorkspaceContainer404, 409: apigen.DeleteWorkspaceContainer409, 504: apigen.DeleteWorkspaceContainer504}.Of(a.deleteWorkspaceContainer(ctx, call))
}

// DiscardWorkspace answers POST /workspaces/api/workspaces/{id}/discard.
func (a API) DiscardWorkspace(ctx context.Context, call apigen.DiscardWorkspaceCall) (apigen.DiscardWorkspaceAnswer, error) {
	return calls.Refusals[apigen.DiscardWorkspaceAnswer]{400: apigen.DiscardWorkspace400, 403: apigen.DiscardWorkspace403, 404: apigen.DiscardWorkspace404, 409: apigen.DiscardWorkspace409, 413: apigen.DiscardWorkspace413}.Of(a.discardWorkspace(ctx, call))
}

// EnsureWorkspaceContainer answers POST /workspaces/api/workspaces/{id}/ensure-container.
func (a API) EnsureWorkspaceContainer(ctx context.Context, call apigen.EnsureWorkspaceContainerCall) (apigen.EnsureWorkspaceContainerAnswer, error) {
	return calls.Refusals[apigen.EnsureWorkspaceContainerAnswer]{403: apigen.EnsureWorkspaceContainer403, 404: apigen.EnsureWorkspaceContainer404, 409: apigen.EnsureWorkspaceContainer409, 504: apigen.EnsureWorkspaceContainer504}.Of(a.ensureWorkspaceContainer(ctx, call))
}

// RecreateWorkspaceContainer answers POST /workspaces/api/workspaces/{id}/recreate-container.
func (a API) RecreateWorkspaceContainer(ctx context.Context, call apigen.RecreateWorkspaceContainerCall) (apigen.RecreateWorkspaceContainerAnswer, error) {
	return calls.Refusals[apigen.RecreateWorkspaceContainerAnswer]{400: apigen.RecreateWorkspaceContainer400, 403: apigen.RecreateWorkspaceContainer403, 404: apigen.RecreateWorkspaceContainer404, 409: apigen.RecreateWorkspaceContainer409, 504: apigen.RecreateWorkspaceContainer504}.Of(a.recreateWorkspaceContainer(ctx, call))
}

// StopWorkspaceContainer answers POST /workspaces/api/workspaces/{id}/stop-container.
func (a API) StopWorkspaceContainer(ctx context.Context, call apigen.StopWorkspaceContainerCall) (apigen.StopWorkspaceContainerAnswer, error) {
	return calls.Refusals[apigen.StopWorkspaceContainerAnswer]{403: apigen.StopWorkspaceContainer403, 404: apigen.StopWorkspaceContainer404, 409: apigen.StopWorkspaceContainer409, 504: apigen.StopWorkspaceContainer504}.Of(a.stopWorkspaceContainer(ctx, call))
}

// GetWorkspaceCapacity answers GET /workspaces/api/capacity.
func (a API) GetWorkspaceCapacity(ctx context.Context, call apigen.GetWorkspaceCapacityCall) (apigen.GetWorkspaceCapacityAnswer, error) {
	return calls.Refusals[apigen.GetWorkspaceCapacityAnswer]{503: apigen.GetWorkspaceCapacity503}.Of(a.getWorkspaceCapacity(ctx, call))
}

// ListPlacementNodes answers GET /workspaces/api/placement-nodes.
func (a API) ListPlacementNodes(ctx context.Context, call apigen.ListPlacementNodesCall) (apigen.ListPlacementNodesAnswer, error) {
	return calls.Refusals[apigen.ListPlacementNodesAnswer]{}.Of(a.listPlacementNodes(ctx, call))
}

// PutPlacementNodes answers PUT /workspaces/api/placement-nodes.
func (a API) PutPlacementNodes(ctx context.Context, call apigen.PutPlacementNodesCall) (apigen.PutPlacementNodesAnswer, error) {
	return calls.Refusals[apigen.PutPlacementNodesAnswer]{400: apigen.PutPlacementNodes400, 403: apigen.PutPlacementNodes403, 409: apigen.PutPlacementNodes409, 413: apigen.PutPlacementNodes413}.Of(a.putPlacementNodes(ctx, call))
}

// SayNodeIsSameMachine answers POST /workspaces/api/placement-nodes/same-machine.
func (a API) SayNodeIsSameMachine(ctx context.Context, call apigen.SayNodeIsSameMachineCall) (apigen.SayNodeIsSameMachineAnswer, error) {
	return calls.Refusals[apigen.SayNodeIsSameMachineAnswer]{400: apigen.SayNodeIsSameMachine400, 403: apigen.SayNodeIsSameMachine403, 409: apigen.SayNodeIsSameMachine409, 413: apigen.SayNodeIsSameMachine413}.Of(a.sayNodeIsSameMachine(ctx, call))
}
