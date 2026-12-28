package sessionapi

import (
	"context"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/calls"
)

// The operations of docs/openapi.yml this package serves, each with the refusals it may answer.

// ListAgentSessions answers GET /workspaces/api/agents/{id}/sessions.
func (a API) ListAgentSessions(ctx context.Context, call apigen.ListAgentSessionsCall) (apigen.ListAgentSessionsAnswer, error) {
	return calls.Refusals[apigen.ListAgentSessionsAnswer]{403: apigen.ListAgentSessions403, 404: apigen.ListAgentSessions404, 503: apigen.ListAgentSessions503}.Of(a.listAgentSessions(ctx, call))
}

// GetAgentUsage answers GET /workspaces/api/agents/{id}/usage.
func (a API) GetAgentUsage(ctx context.Context, call apigen.GetAgentUsageCall) (apigen.GetAgentUsageAnswer, error) {
	return calls.Refusals[apigen.GetAgentUsageAnswer]{403: apigen.GetAgentUsage403, 404: apigen.GetAgentUsage404, 503: apigen.GetAgentUsage503}.Of(a.getAgentUsage(ctx, call))
}

// GetAgentTranscript answers GET /workspaces/api/agents/{id}/sessions/{sessionId}/transcript.
func (a API) GetAgentTranscript(ctx context.Context, call apigen.GetAgentTranscriptCall) (apigen.GetAgentTranscriptAnswer, error) {
	return calls.Refusals[apigen.GetAgentTranscriptAnswer]{400: apigen.GetAgentTranscript400, 403: apigen.GetAgentTranscript403, 404: apigen.GetAgentTranscript404, 503: apigen.GetAgentTranscript503}.Of(a.getAgentTranscript(ctx, call))
}

// ListWorkspaceAgentSessions answers GET /workspaces/api/history/{id}/agent-sessions.
func (a API) ListWorkspaceAgentSessions(ctx context.Context, call apigen.ListWorkspaceAgentSessionsCall) (apigen.ListWorkspaceAgentSessionsAnswer, error) {
	return calls.Refusals[apigen.ListWorkspaceAgentSessionsAnswer]{403: apigen.ListWorkspaceAgentSessions403, 404: apigen.ListWorkspaceAgentSessions404}.Of(a.listWorkspaceAgentSessions(ctx, call))
}

// GetWorkspaceAgentTranscript answers GET /workspaces/api/history/{id}/agent-sessions/{sessionId}/transcript.
func (a API) GetWorkspaceAgentTranscript(ctx context.Context, call apigen.GetWorkspaceAgentTranscriptCall) (apigen.GetWorkspaceAgentTranscriptAnswer, error) {
	return calls.Refusals[apigen.GetWorkspaceAgentTranscriptAnswer]{400: apigen.GetWorkspaceAgentTranscript400, 403: apigen.GetWorkspaceAgentTranscript403, 404: apigen.GetWorkspaceAgentTranscript404}.Of(a.getWorkspaceAgentTranscript(ctx, call))
}

// GetProjectAgentLastAnswer answers GET /workspaces/api/projects/{projectId}/agents/{name}/last-answer.
func (a API) GetProjectAgentLastAnswer(ctx context.Context, call apigen.GetProjectAgentLastAnswerCall) (apigen.GetProjectAgentLastAnswerAnswer, error) {
	return calls.Refusals[apigen.GetProjectAgentLastAnswerAnswer]{404: apigen.GetProjectAgentLastAnswer404}.Of(a.getProjectAgentLastAnswer(ctx, call))
}

// GetAgentPromptDraft answers GET /workspaces/api/agents/{id}/prompt-draft.
func (a API) GetAgentPromptDraft(ctx context.Context, call apigen.GetAgentPromptDraftCall) (apigen.GetAgentPromptDraftAnswer, error) {
	return calls.Refusals[apigen.GetAgentPromptDraftAnswer]{404: apigen.GetAgentPromptDraft404, 503: apigen.GetAgentPromptDraft503}.Of(a.getAgentPromptDraft(ctx, call))
}

// SaveAgentPromptDraft answers PUT /workspaces/api/agents/{id}/prompt-draft.
func (a API) SaveAgentPromptDraft(ctx context.Context, call apigen.SaveAgentPromptDraftCall) (apigen.SaveAgentPromptDraftAnswer, error) {
	return calls.Refusals[apigen.SaveAgentPromptDraftAnswer]{400: apigen.SaveAgentPromptDraft400, 403: apigen.SaveAgentPromptDraft403, 404: apigen.SaveAgentPromptDraft404, 413: apigen.SaveAgentPromptDraft413, 503: apigen.SaveAgentPromptDraft503}.Of(a.saveAgentPromptDraft(ctx, call))
}

// DeleteAgentPromptDraft answers DELETE /workspaces/api/agents/{id}/prompt-draft.
func (a API) DeleteAgentPromptDraft(ctx context.Context, call apigen.DeleteAgentPromptDraftCall) (apigen.DeleteAgentPromptDraftAnswer, error) {
	return calls.Refusals[apigen.DeleteAgentPromptDraftAnswer]{403: apigen.DeleteAgentPromptDraft403, 404: apigen.DeleteAgentPromptDraft404, 503: apigen.DeleteAgentPromptDraft503}.Of(a.deleteAgentPromptDraft(ctx, call))
}

// AddAgentPromptAttachment answers POST /workspaces/api/agents/{id}/prompt-attachments.
func (a API) AddAgentPromptAttachment(ctx context.Context, call apigen.AddAgentPromptAttachmentCall) (apigen.AddAgentPromptAttachmentAnswer, error) {
	return calls.Refusals[apigen.AddAgentPromptAttachmentAnswer]{400: apigen.AddAgentPromptAttachment400, 403: apigen.AddAgentPromptAttachment403, 404: apigen.AddAgentPromptAttachment404, 413: apigen.AddAgentPromptAttachment413, 503: apigen.AddAgentPromptAttachment503}.Of(a.addAgentPromptAttachment(ctx, call))
}

// UpdateAgentPromptAttachment answers PUT /workspaces/api/agents/{id}/prompt-attachments/{attachmentId}.
func (a API) UpdateAgentPromptAttachment(ctx context.Context, call apigen.UpdateAgentPromptAttachmentCall) (apigen.UpdateAgentPromptAttachmentAnswer, error) {
	return calls.Refusals[apigen.UpdateAgentPromptAttachmentAnswer]{400: apigen.UpdateAgentPromptAttachment400, 403: apigen.UpdateAgentPromptAttachment403, 404: apigen.UpdateAgentPromptAttachment404, 413: apigen.UpdateAgentPromptAttachment413, 503: apigen.UpdateAgentPromptAttachment503}.Of(a.updateAgentPromptAttachment(ctx, call))
}

// DeleteAgentPromptAttachment answers DELETE /workspaces/api/agents/{id}/prompt-attachments/{attachmentId}.
func (a API) DeleteAgentPromptAttachment(ctx context.Context, call apigen.DeleteAgentPromptAttachmentCall) (apigen.DeleteAgentPromptAttachmentAnswer, error) {
	return calls.Refusals[apigen.DeleteAgentPromptAttachmentAnswer]{403: apigen.DeleteAgentPromptAttachment403, 404: apigen.DeleteAgentPromptAttachment404, 503: apigen.DeleteAgentPromptAttachment503}.Of(a.deleteAgentPromptAttachment(ctx, call))
}
