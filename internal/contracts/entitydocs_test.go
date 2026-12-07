package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/docs"
)

// entityDocs are this service's entity docs: the ER diagram of its database and the entity
// exposure map, from the migrations and the sqlc models. The operations are those the Java
// service's docs/entities.json names for each table. The tasks that implement the routes add the
// DTOs (Marking.Through). The release does not publish the files yet: qits-3348 declares them in
// .config/qits/release.yml with the rest of the contracts.
var entityDocs = entitydocs.Options{
	Units:   []entitydocs.Unit{{Name: "workspaces", Schema: "migrations"}},
	OpenAPI: docs.OpenAPIFile,
	Tables: map[string]entitydocs.Marking{
		"workspace": entitydocs.Domain("cancelAgentWait", "cancelDeskWait", "createAgent",
			"createAgentWait", "createDeskWait", "deleteWorkspaceContainer", "discardAgent",
			"dispatchAgent", "ensureWorkspaceContainer", "getAgent", "getAgentActiveProcess",
			"getWorkspace", "getWorkspaceActiveProcess", "getWorkspaceHistory",
			"listAgentDispatchReferences", "listAgentSessions", "listAgentWaits", "listAgents",
			"listDeskWaits", "listOpenWorkspaces", "listWorkItemWorkspaces",
			"listWorkspaceAgentSessions", "listWorkspaceAgents", "listWorkspaceHistory",
			"listWorkspaces", "markAgentDispatchBlocked", "markAgentDispatchEntity", "mergeBranch",
			"recreateWorkspaceContainer", "resolveReleasedBranch", "restartAgent", "stopAgent",
			"stopWorkspaceContainer", "sweepBranches", "updateWorkspaceHistory", "yieldAgent"),
		"workspace_event": entitydocs.Domain("getWorkspaceHistory", "updateWorkspaceHistory"),
		"agent_worktree": entitydocs.Domain("cancelAgentWait", "cancelDeskWait",
			"cancelProjectAgentWait", "createAgent", "createAgentWait", "createDeskWait",
			"createProjectAgentWait", "deliverAgentTurn", "discardAgent", "dispatchAgent", "getAgent",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "interruptAgent",
			"listAgentDispatchReferences", "listAgentPromptAttachments", "listAgentSessions",
			"listAgentWaits", "listAgents", "listDeskWaits", "listOpenWorkspaces",
			"listProjectAgentWaits", "listWorkItemWorkspaces", "listWorkspaceAgentSessions",
			"listWorkspaceAgents", "markAgentDispatchBlocked", "markAgentDispatchEntity",
			"promptAgent", "resolveReleasedBranch", "restartAgent", "stopAgent", "yieldAgent"),
		"agent_branch": entitydocs.Domain("cancelAgentWait", "cancelDeskWait", "createAgent",
			"createAgentWait", "createDeskWait", "discardAgent", "dispatchAgent", "getAgent",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "listAgentDispatchReferences",
			"listAgentWaits", "listAgents", "listDeskWaits", "listWorkspaceAgents", "restartAgent",
			"stopAgent", "yieldAgent"),
		"agent_wait": entitydocs.Domain("cancelAgentWait", "cancelDeskWait",
			"cancelProjectAgentWait", "createAgent", "createAgentWait", "createDeskWait",
			"createProjectAgentWait", "discardAgent", "dispatchAgent", "getAgent",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "listAgentDispatchReferences",
			"listAgentWaits", "listAgents", "listDeskWaits", "listProjectAgentWaits",
			"listWorkspaceAgents", "restartAgent", "stopAgent", "yieldAgent"),
		"agent_prompt_draft": entitydocs.Domain("getAgentPromptDraft", "saveAgentPromptDraft"),
		"agent_prompt_attachment": entitydocs.Domain("addAgentPromptAttachment",
			"listAgentPromptAttachments", "updateAgentPromptAttachment"),
		"transcript_usage_message": entitydocs.Technical("The assistant messages already counted " +
			"as usage, so each counts once per session; bookkeeping no API hands out"),
	},
}

// TestEntityDiagram keeps docs/database/workspaces.md current. The entity-diagram automation runs
// it with QITS_GOLDEN_UPDATE=true.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table marked. The entity-exposure
// automation runs it with QITS_GOLDEN_UPDATE=true.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.DSN(t)
	entitydocs.CheckExposure(t, o)
}
