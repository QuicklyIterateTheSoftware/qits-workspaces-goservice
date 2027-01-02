package agentapi

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// GetMe answers GET /workspaces/api/agents/me.
func (a API) GetMe(ctx context.Context, call apigen.GetMeCall) (apigen.GetMeAnswer, error) {
	return calls.Refusals[apigen.GetMeAnswer]{404: apigen.GetMe404}.Of(a.getMe(ctx, call))
}

// ListAgents answers GET /workspaces/api/agents.
func (a API) ListAgents(ctx context.Context, call apigen.ListAgentsCall) (apigen.ListAgentsAnswer, error) {
	return calls.Refusals[apigen.ListAgentsAnswer]{400: apigen.ListAgents400, 404: apigen.ListAgents404, 503: apigen.ListAgents503}.Of(a.listAgents(ctx, call))
}

// GetAgent answers GET /workspaces/api/agents/{id}.
func (a API) GetAgent(ctx context.Context, call apigen.GetAgentCall) (apigen.GetAgentAnswer, error) {
	return calls.Refusals[apigen.GetAgentAnswer]{404: apigen.GetAgent404, 503: apigen.GetAgent503}.Of(a.getAgent(ctx, call))
}

// GetAgentActiveProcess answers GET /workspaces/api/agents/{id}/active-process.
func (a API) GetAgentActiveProcess(ctx context.Context, call apigen.GetAgentActiveProcessCall) (apigen.GetAgentActiveProcessAnswer, error) {
	return calls.Refusals[apigen.GetAgentActiveProcessAnswer]{404: apigen.GetAgentActiveProcess404, 503: apigen.GetAgentActiveProcess503}.Of(a.getAgentActiveProcess(ctx, call))
}

// DiscardAgent answers POST /workspaces/api/agents/{id}/discard.
func (a API) DiscardAgent(ctx context.Context, call apigen.DiscardAgentCall) (apigen.DiscardAgentAnswer, error) {
	return calls.Refusals[apigen.DiscardAgentAnswer]{400: apigen.DiscardAgent400, 403: apigen.DiscardAgent403, 404: apigen.DiscardAgent404, 409: apigen.DiscardAgent409, 413: apigen.DiscardAgent413, 503: apigen.DiscardAgent503}.Of(a.discardAgent(ctx, call))
}

// SetAgentHarnessPin answers PUT /workspaces/api/agents/{id}/harness-pin.
func (a API) SetAgentHarnessPin(ctx context.Context, call apigen.SetAgentHarnessPinCall) (apigen.SetAgentHarnessPinAnswer, error) {
	return calls.Refusals[apigen.SetAgentHarnessPinAnswer]{400: apigen.SetAgentHarnessPin400, 403: apigen.SetAgentHarnessPin403, 404: apigen.SetAgentHarnessPin404, 409: apigen.SetAgentHarnessPin409, 413: apigen.SetAgentHarnessPin413, 503: apigen.SetAgentHarnessPin503}.Of(a.setAgentHarnessPin(ctx, call))
}

// InterruptAgent answers POST /workspaces/api/agents/{id}/interrupt.
func (a API) InterruptAgent(ctx context.Context, call apigen.InterruptAgentCall) (apigen.InterruptAgentAnswer, error) {
	return calls.Refusals[apigen.InterruptAgentAnswer]{403: apigen.InterruptAgent403, 404: apigen.InterruptAgent404, 409: apigen.InterruptAgent409, 503: apigen.InterruptAgent503}.Of(a.interruptAgent(ctx, call))
}

// PromptAgent answers POST /workspaces/api/agents/{id}/prompt.
func (a API) PromptAgent(ctx context.Context, call apigen.PromptAgentCall) (apigen.PromptAgentAnswer, error) {
	return calls.Refusals[apigen.PromptAgentAnswer]{400: apigen.PromptAgent400, 403: apigen.PromptAgent403, 404: apigen.PromptAgent404, 409: apigen.PromptAgent409, 413: apigen.PromptAgent413, 503: apigen.PromptAgent503}.Of(a.promptAgent(ctx, call))
}

// RenewAgentToken answers POST /workspaces/api/agents/{id}/renew-token.
func (a API) RenewAgentToken(ctx context.Context, call apigen.RenewAgentTokenCall) (apigen.RenewAgentTokenAnswer, error) {
	return calls.Refusals[apigen.RenewAgentTokenAnswer]{400: apigen.RenewAgentToken400, 403: apigen.RenewAgentToken403, 404: apigen.RenewAgentToken404, 409: apigen.RenewAgentToken409, 413: apigen.RenewAgentToken413, 502: apigen.RenewAgentToken502, 503: apigen.RenewAgentToken503}.Of(a.renewAgentToken(ctx, call))
}

// CancelAgentTokenRenewal answers DELETE /workspaces/api/agents/{id}/renew-token.
func (a API) CancelAgentTokenRenewal(ctx context.Context, call apigen.CancelAgentTokenRenewalCall) (apigen.CancelAgentTokenRenewalAnswer, error) {
	return calls.Refusals[apigen.CancelAgentTokenRenewalAnswer]{403: apigen.CancelAgentTokenRenewal403, 404: apigen.CancelAgentTokenRenewal404, 503: apigen.CancelAgentTokenRenewal503}.Of(a.cancelAgentTokenRenewal(ctx, call))
}

// RestartAgent answers POST /workspaces/api/agents/{id}/restart.
func (a API) RestartAgent(ctx context.Context, call apigen.RestartAgentCall) (apigen.RestartAgentAnswer, error) {
	return calls.Refusals[apigen.RestartAgentAnswer]{403: apigen.RestartAgent403, 404: apigen.RestartAgent404, 409: apigen.RestartAgent409, 503: apigen.RestartAgent503}.Of(a.restartAgent(ctx, call))
}

// StopAgent answers POST /workspaces/api/agents/{id}/stop.
func (a API) StopAgent(ctx context.Context, call apigen.StopAgentCall) (apigen.StopAgentAnswer, error) {
	return calls.Refusals[apigen.StopAgentAnswer]{403: apigen.StopAgent403, 404: apigen.StopAgent404, 409: apigen.StopAgent409, 503: apigen.StopAgent503}.Of(a.stopAgent(ctx, call))
}

// MarkAgentDispatchBlocked answers POST /workspaces/api/agent-dispatches/blocked.
func (a API) MarkAgentDispatchBlocked(ctx context.Context, call apigen.MarkAgentDispatchBlockedCall) (apigen.MarkAgentDispatchBlockedAnswer, error) {
	return calls.Refusals[apigen.MarkAgentDispatchBlockedAnswer]{400: apigen.MarkAgentDispatchBlocked400, 403: apigen.MarkAgentDispatchBlocked403, 404: apigen.MarkAgentDispatchBlocked404, 413: apigen.MarkAgentDispatchBlocked413, 503: apigen.MarkAgentDispatchBlocked503}.Of(a.markAgentDispatchBlocked(ctx, call))
}

// DeliverAgentTurn answers POST /workspaces/api/agent-dispatches/delivery.
func (a API) DeliverAgentTurn(ctx context.Context, call apigen.DeliverAgentTurnCall) (apigen.DeliverAgentTurnAnswer, error) {
	return calls.Refusals[apigen.DeliverAgentTurnAnswer]{400: apigen.DeliverAgentTurn400, 403: apigen.DeliverAgentTurn403, 404: apigen.DeliverAgentTurn404, 409: apigen.DeliverAgentTurn409, 413: apigen.DeliverAgentTurn413, 503: apigen.DeliverAgentTurn503}.Of(a.deliverAgentTurn(ctx, call))
}

// MarkAgentDispatchEntity answers POST /workspaces/api/agent-dispatches/entity.
func (a API) MarkAgentDispatchEntity(ctx context.Context, call apigen.MarkAgentDispatchEntityCall) (apigen.MarkAgentDispatchEntityAnswer, error) {
	return calls.Refusals[apigen.MarkAgentDispatchEntityAnswer]{400: apigen.MarkAgentDispatchEntity400, 403: apigen.MarkAgentDispatchEntity403, 404: apigen.MarkAgentDispatchEntity404, 413: apigen.MarkAgentDispatchEntity413, 503: apigen.MarkAgentDispatchEntity503}.Of(a.markAgentDispatchEntity(ctx, call))
}

// ListAgentDispatchReferences answers GET /workspaces/api/agent-dispatches/references.
func (a API) ListAgentDispatchReferences(ctx context.Context, call apigen.ListAgentDispatchReferencesCall) (apigen.ListAgentDispatchReferencesAnswer, error) {
	return calls.Refusals[apigen.ListAgentDispatchReferencesAnswer]{400: apigen.ListAgentDispatchReferences400, 404: apigen.ListAgentDispatchReferences404, 503: apigen.ListAgentDispatchReferences503}.Of(a.listAgentDispatchReferences(ctx, call))
}

// ListWorkspaceAgents answers GET /workspaces/api/workspaces/{id}/agents.
func (a API) ListWorkspaceAgents(ctx context.Context, call apigen.ListWorkspaceAgentsCall) (apigen.ListWorkspaceAgentsAnswer, error) {
	return calls.Refusals[apigen.ListWorkspaceAgentsAnswer]{404: apigen.ListWorkspaceAgents404}.Of(a.listWorkspaceAgents(ctx, call))
}

// ListProjectAgents answers GET /workspaces/api/projects/{projectId}/agents.
func (a API) ListProjectAgents(ctx context.Context, call apigen.ListProjectAgentsCall) (apigen.ListProjectAgentsAnswer, error) {
	return a.listProjectAgents(ctx, call)
}

// PutProjectAgents answers PUT /workspaces/api/projects/{projectId}/agents.
func (a API) PutProjectAgents(ctx context.Context, call apigen.PutProjectAgentsCall) (apigen.PutProjectAgentsAnswer, error) {
	return calls.Refusals[apigen.PutProjectAgentsAnswer]{400: apigen.PutProjectAgents400, 404: apigen.PutProjectAgents404, 413: apigen.PutProjectAgents413, 503: apigen.PutProjectAgents503}.Of(a.putProjectAgents(ctx, call))
}

// ListAdhocAgents answers GET /workspaces/api/adhoc/agents.
func (a API) ListAdhocAgents(ctx context.Context, call apigen.ListAdhocAgentsCall) (apigen.ListAdhocAgentsAnswer, error) {
	return calls.Refusals[apigen.ListAdhocAgentsAnswer]{403: apigen.ListAdhocAgents403}.Of(a.listAdhocAgents(ctx, call))
}

// CreateAdhocAgent answers POST /workspaces/api/adhoc/agents.
func (a API) CreateAdhocAgent(ctx context.Context, call apigen.CreateAdhocAgentCall) (apigen.CreateAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.CreateAdhocAgentAnswer]{400: apigen.CreateAdhocAgent400, 403: apigen.CreateAdhocAgent403, 404: apigen.CreateAdhocAgent404, 409: apigen.CreateAdhocAgent409, 413: apigen.CreateAdhocAgent413, 426: apigen.CreateAdhocAgent426, 503: apigen.CreateAdhocAgent503}.Of(a.createAdhocAgent(ctx, call))
}

// RemoveAdhocAgent answers DELETE /workspaces/api/adhoc/agents/{id}.
func (a API) RemoveAdhocAgent(ctx context.Context, call apigen.RemoveAdhocAgentCall) (apigen.RemoveAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.RemoveAdhocAgentAnswer]{400: apigen.RemoveAdhocAgent400, 403: apigen.RemoveAdhocAgent403, 404: apigen.RemoveAdhocAgent404, 409: apigen.RemoveAdhocAgent409}.Of(a.removeAdhocAgent(ctx, call))
}

// GetAdhocAgent answers GET /workspaces/api/adhoc/agents/{id}.
func (a API) GetAdhocAgent(ctx context.Context, call apigen.GetAdhocAgentCall) (apigen.GetAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.GetAdhocAgentAnswer]{403: apigen.GetAdhocAgent403, 404: apigen.GetAdhocAgent404, 409: apigen.GetAdhocAgent409}.Of(a.getAdhocAgent(ctx, call))
}

// ResolveAdhocRemoval answers POST /workspaces/api/adhoc/agents/{id}/removal.
func (a API) ResolveAdhocRemoval(ctx context.Context, call apigen.ResolveAdhocRemovalCall) (apigen.ResolveAdhocRemovalAnswer, error) {
	return calls.Refusals[apigen.ResolveAdhocRemovalAnswer]{403: apigen.ResolveAdhocRemoval403, 404: apigen.ResolveAdhocRemoval404, 409: apigen.ResolveAdhocRemoval409}.Of(a.resolveAdhocRemoval(ctx, call))
}

// KeepAdhocAgent answers DELETE /workspaces/api/adhoc/agents/{id}/removal.
func (a API) KeepAdhocAgent(ctx context.Context, call apigen.KeepAdhocAgentCall) (apigen.KeepAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.KeepAdhocAgentAnswer]{403: apigen.KeepAdhocAgent403, 404: apigen.KeepAdhocAgent404, 409: apigen.KeepAdhocAgent409}.Of(a.keepAdhocAgent(ctx, call))
}

// ListAdhocTransitionTargets answers GET /workspaces/api/adhoc/agents/{id}/transition/targets.
func (a API) ListAdhocTransitionTargets(ctx context.Context, call apigen.ListAdhocTransitionTargetsCall) (apigen.ListAdhocTransitionTargetsAnswer, error) {
	return calls.Refusals[apigen.ListAdhocTransitionTargetsAnswer]{403: apigen.ListAdhocTransitionTargets403, 404: apigen.ListAdhocTransitionTargets404, 409: apigen.ListAdhocTransitionTargets409}.Of(a.listAdhocTransitionTargets(ctx, call))
}

// TransitionAdhocAgent answers POST /workspaces/api/adhoc/agents/{id}/transition.
func (a API) TransitionAdhocAgent(ctx context.Context, call apigen.TransitionAdhocAgentCall) (apigen.TransitionAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.TransitionAdhocAgentAnswer]{400: apigen.TransitionAdhocAgent400, 403: apigen.TransitionAdhocAgent403, 404: apigen.TransitionAdhocAgent404, 409: apigen.TransitionAdhocAgent409, 413: apigen.TransitionAdhocAgent413}.Of(a.transitionAdhocAgent(ctx, call))
}

// CancelAdhocTransition answers DELETE /workspaces/api/adhoc/agents/{id}/transition.
func (a API) CancelAdhocTransition(ctx context.Context, call apigen.CancelAdhocTransitionCall) (apigen.CancelAdhocTransitionAnswer, error) {
	return calls.Refusals[apigen.CancelAdhocTransitionAnswer]{403: apigen.CancelAdhocTransition403, 404: apigen.CancelAdhocTransition404, 409: apigen.CancelAdhocTransition409}.Of(a.cancelAdhocTransition(ctx, call))
}

// ReplaceAdhocAgent answers POST /workspaces/api/adhoc/agents/{id}/replace.
func (a API) ReplaceAdhocAgent(ctx context.Context, call apigen.ReplaceAdhocAgentCall) (apigen.ReplaceAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.ReplaceAdhocAgentAnswer]{400: apigen.ReplaceAdhocAgent400, 403: apigen.ReplaceAdhocAgent403, 404: apigen.ReplaceAdhocAgent404, 409: apigen.ReplaceAdhocAgent409, 426: apigen.ReplaceAdhocAgent426, 503: apigen.ReplaceAdhocAgent503}.Of(a.replaceAdhocAgent(ctx, call))
}

// StartAdhocAgent answers POST /workspaces/api/adhoc/agents/{id}/start.
func (a API) StartAdhocAgent(ctx context.Context, call apigen.StartAdhocAgentCall) (apigen.StartAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.StartAdhocAgentAnswer]{403: apigen.StartAdhocAgent403, 404: apigen.StartAdhocAgent404, 409: apigen.StartAdhocAgent409, 426: apigen.StartAdhocAgent426, 503: apigen.StartAdhocAgent503}.Of(a.startAdhocAgent(ctx, call))
}

// StopAdhocAgent answers POST /workspaces/api/adhoc/agents/{id}/stop.
func (a API) StopAdhocAgent(ctx context.Context, call apigen.StopAdhocAgentCall) (apigen.StopAdhocAgentAnswer, error) {
	return calls.Refusals[apigen.StopAdhocAgentAnswer]{403: apigen.StopAdhocAgent403, 404: apigen.StopAdhocAgent404, 409: apigen.StopAdhocAgent409}.Of(a.stopAdhocAgent(ctx, call))
}

// ClaimAdhocLease answers POST /workspaces/api/adhoc/leases/{leaseId}/claim.
func (a API) ClaimAdhocLease(ctx context.Context, call apigen.ClaimAdhocLeaseCall) (apigen.ClaimAdhocLeaseAnswer, error) {
	return calls.Refusals[apigen.ClaimAdhocLeaseAnswer]{400: apigen.ClaimAdhocLease400, 403: apigen.ClaimAdhocLease403, 404: apigen.ClaimAdhocLease404, 409: apigen.ClaimAdhocLease409, 410: apigen.ClaimAdhocLease410, 413: apigen.ClaimAdhocLease413}.Of(a.claimAdhocLease(ctx, call))
}

// ListRemovedAdhocLeases answers POST /workspaces/api/adhoc/leases/removed.
func (a API) ListRemovedAdhocLeases(ctx context.Context, call apigen.ListRemovedAdhocLeasesCall) (apigen.ListRemovedAdhocLeasesAnswer, error) {
	return calls.Refusals[apigen.ListRemovedAdhocLeasesAnswer]{400: apigen.ListRemovedAdhocLeases400, 403: apigen.ListRemovedAdhocLeases403, 413: apigen.ListRemovedAdhocLeases413}.Of(a.listRemovedAdhocLeases(ctx, call))
}

// ReportAdhocLease answers POST /workspaces/api/adhoc/leases/{leaseId}/report.
func (a API) ReportAdhocLease(ctx context.Context, call apigen.ReportAdhocLeaseCall) (apigen.ReportAdhocLeaseAnswer, error) {
	return calls.Refusals[apigen.ReportAdhocLeaseAnswer]{400: apigen.ReportAdhocLease400, 403: apigen.ReportAdhocLease403, 404: apigen.ReportAdhocLease404, 409: apigen.ReportAdhocLease409, 410: apigen.ReportAdhocLease410, 413: apigen.ReportAdhocLease413}.Of(a.reportAdhocLease(ctx, call))
}
