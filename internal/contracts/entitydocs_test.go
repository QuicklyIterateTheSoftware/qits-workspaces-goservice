package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/sessionapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// entityDocs are this service's entity docs: the ER diagram of its database and the entity
// exposure map, from the migrations and the sqlc models. The operations are those the Java
// service's docs/entities.json names for each table, and the DTOs (Marking.Through) are the Go
// types that stand where Java's do. .config/qits/release.yml declares the files (contracts.entities,
// contracts.database), so the release publishes them.
var entityDocs = entitydocs.Options{
	Units:   []entitydocs.Unit{{Name: "workspaces", Schema: "migrations"}},
	OpenAPI: contracts.OpenAPIFile,
	Tables: map[string]entitydocs.Marking{
		"workspace": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent", "removeAdhocAgent", "resolveAdhocRemoval", "keepAdhocAgent",
			"listAdhocTransitionTargets", "transitionAdhocAgent", "cancelAdhocTransition",
			"cancelAgentWait", "cancelDeskWait",
			"createAgentWait", "createDeskWait", "deleteWorkspaceContainer", "discardAgent",
			"ensureWorkspaceContainer", "getAgent", "getAgentActiveProcess",
			"getWorkspace", "getWorkspaceActiveProcess", "getWorkspaceHistory",
			"listAgentDispatchReferences", "listAgentSessions", "listAgentWaits", "listAgents",
			"listDeskWaits", "listOpenWorkspaces", "listWorkItemWorkspaces",
			"listWorkspaceAgentSessions", "listWorkspaceAgents", "listWorkspaceHistory",
			"listWorkspaces", "markAgentDispatchBlocked", "markAgentDispatchEntity", "mergeBranch",
			"recreateWorkspaceContainer", "resolveReleasedBranch", "renewAgentToken", "cancelAgentTokenRenewal", "restartAgent", "setAgentHarnessPin", "stopAgent",
			"stopWorkspaceContainer", "sweepBranches", "updateWorkspaceHistory",
			"listWorkers", "createWorker", "endWorker").Through(agents.Agent{}, agents.Worker{}, agents.AdhocAgent{}, agents.AdhocWorkspace{}, agents.AdhocRemoval{}, agents.Attention{}, agents.Branch{}, lifecycle.Workspace{},
			readapi.HistoryEntry{}, readapi.HistoryDetail{}, readapi.WorkItemWorkspace{}),
		"adhoc_lease":     entitydocs.Domain("claimAdhocLease", "reportAdhocLease", "listRemovedAdhocLeases").Through(apigen.AdhocLease{}, apigen.ClaimedLeaseSpec{}, apigen.RemovedAdhocLease{}),
		"workspace_event": entitydocs.Domain("getWorkspaceHistory", "updateWorkspaceHistory").Through(readapi.HistoryDetail{}, readapi.HistoryEvent{}),
		"agent_worktree": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent", "removeAdhocAgent", "resolveAdhocRemoval", "keepAdhocAgent",
			"listAdhocTransitionTargets", "transitionAdhocAgent", "cancelAdhocTransition",
			"cancelAgentWait", "cancelDeskWait",
			"cancelProjectAgentWait", "createAgentWait", "createDeskWait",
			"createProjectAgentWait", "deliverAgentTurn", "discardAgent", "getAgent", "getMe",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "interruptAgent",
			"listAgentDispatchReferences", "listAgentPromptAttachments", "listAgentSessions",
			"listAgentWaits", "listAgents", "listDeskWaits", "listOpenWorkspaces",
			"listProjectAgentWaits", "listWorkItemWorkspaces", "listWorkspaceAgentSessions",
			"listWorkspaceAgents", "markAgentDispatchBlocked", "markAgentDispatchEntity",
			"promptAgent", "resolveReleasedBranch", "renewAgentToken", "cancelAgentTokenRenewal", "restartAgent", "setAgentHarnessPin", "stopAgent",
			"listWorkers", "createWorker", "endWorker").Through(agents.Agent{}, agents.Worker{}, agents.AdhocAgent{}, agents.AdhocRemoval{}, agents.Delivery{}, agents.EntityMark{},
			agents.Interrupt{}, agents.MeView{}, agents.RenewedToken{}, agents.Resolution{}, agents.WaitView{}, waits.View{}, waits.ProjectAgentView{}),
		"agent_branch": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent",
			"cancelAgentWait", "cancelDeskWait",
			"createAgentWait", "createDeskWait", "discardAgent", "getAgent",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "listAgentDispatchReferences",
			"listAgentWaits", "listAgents", "listDeskWaits", "listWorkspaceAgents", "renewAgentToken", "cancelAgentTokenRenewal", "restartAgent", "setAgentHarnessPin",
			"stopAgent").Through(agents.Agent{}, agents.Branch{}),
		"agent_wait": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent",
			"cancelAgentWait", "cancelDeskWait",
			"cancelProjectAgentWait", "createAgentWait", "createDeskWait",
			"createProjectAgentWait", "discardAgent", "getAgent",
			"getAgentActiveProcess", "getWorkspaceActiveProcess", "listAgentDispatchReferences",
			"listAgentWaits", "listAgents", "listDeskWaits", "listProjectAgentWaits",
			"listWorkspaceAgents", "renewAgentToken", "cancelAgentTokenRenewal", "restartAgent", "setAgentHarnessPin", "stopAgent").Through(agents.Agent{}, agents.Attention{}, agents.WaitView{}, waits.View{},
			waits.ProjectAgentView{}),
		"agent_prompt_draft": entitydocs.Domain("getAgentPromptDraft", "saveAgentPromptDraft").Through(sessionapi.DraftView{}),
		// The nodes new workspaces are placed on through nodes-control (qits-5341).
		"placement_node": entitydocs.Domain("listPlacementNodes", "putPlacementNodes").Through(apigen.PlacementNodes{}),
		"workspace_directory": entitydocs.Technical("The directories of the workspaces on the nodes and when each " +
			"ended, so that it is deleted a week later (qits-5400); bookkeeping no API hands out"),
		"node_name": entitydocs.Technical("The nodes of nodes-control by id with the name that the rows here have for each, so that a renamed node " +
			"keeps its workspaces (qits-5997); bookkeeping no API hands out"),
		"desk_failure": entitydocs.Technical("When a desk was down through a fault and why, so that one that fails again and again is told of (qits-5837); " +
			"bookkeeping no API hands out"),
		"desk_memory_wait": entitydocs.Technical("What the version before desk_trouble told of the desks that wait for memory (qits-5823); " +
			"nothing uses it any more, and a later migration drops it"),
		"desk_trouble": entitydocs.Technical("What keeps a desk, or a start that waits for long, from running and since when, so that each time is told of once and the desk's " +
			"memory is not kept for ever (qits-5823); bookkeeping no API hands out"),
		"agent_prompt_attachment": entitydocs.Domain("addAgentPromptAttachment",
			"listAgentPromptAttachments", "updateAgentPromptAttachment").Through(sessionapi.ImageView{}, sessionapi.ImageData{}),
		"agent_usage": entitydocs.Domain("getAgentUsage").Through(apigen.ModelUsageDto{}),
		"transcript_usage_message": entitydocs.Technical("The assistant messages already counted " +
			"as usage, so each counts once per session; bookkeeping no API hands out"),
		"branch_delivery_notice": entitydocs.Technical("The branch-delivery notices each branch's agent " +
			"was given, so each is given once (qits-4036); bookkeeping no API hands out"),
		"agent_goal": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent",
			"discardAgent", "getAgent", "listAgentDispatchReferences", "listAgents",
			"listWorkspaceAgents", "renewAgentToken", "cancelAgentTokenRenewal", "restartAgent", "setAgentHarnessPin", "stopAgent").Through(agents.Agent{}),
		"thread_notice": entitydocs.Technical("The review-thread comment revisions each agent was told " +
			"of, so it is told once (qits-3639); bookkeeping no API hands out"),
		"wait_delivery": entitydocs.Technical("How far each branch wait has accounted for its branch's " +
			"delivery, so an outcome after a join is told, and once (qits-5060); bookkeeping no API hands out"),
		"wait_notice": entitydocs.Technical("The joined branches each preset wait's holder was told " +
			"of, so it is told once (qits-3651); bookkeeping no API hands out"),
		"project_memory_file": entitydocs.Technical("The Claude Code memory files of each project (qits-5408), " +
			"which only the sync with its workspaces' volumes reads; no API hands them out"),
		"project_memory_seen": entitydocs.Technical("What each sessions volume had after its last sync of the " +
			"memory files, so a deletion is told from a file that never was there (qits-5408); bookkeeping no API hands out"),
		"project_memory_version": entitydocs.Technical("The last contents of a memory file that lost a conflict or " +
			"were deleted (qits-5408); no API hands them out"),
		"standing_agent_claim": entitydocs.Domain("createAdhocAgent", "getAdhocAgent", "listAdhocAgents",
			"startAdhocAgent", "stopAdhocAgent", "listWorkers", "createWorker", "endWorker").Through(agents.AdhocWorkItem{}, agents.Worker{}),
		// The lives of the workers (qits-5421).
		"provider_quota":         entitydocs.Domain("listQuotas", "reportQuota").Through(apigen.ProviderQuota{}, apigen.HarnessQuotaGroup{}),
		"provider_quota_history": entitydocs.Domain("listQuotaHistory").Through(apigen.ProviderQuota{}),
		"worker":                 entitydocs.Domain("listWorkers", "createWorker", "endWorker").Through(agents.Worker{}),
		"worker_memory_request": entitydocs.Domain(
			"listWorkerMemoryRequests", "requestWorkerMemory", "getWorkerMemoryStatus",
			"grantWorkerMemoryRequest", "refuseWorkerMemoryRequest", "releaseWorkerMemory",
		).Through(
			apigen.WorkerMemoryRequest{}, apigen.WorkerMemoryRequestList{}, apigen.WorkerMemoryRequestResult{},
			apigen.WorkerMemoryStatus{}, apigen.WorkerMemoryGrantResult{}, apigen.ReleaseWorkerMemoryResult{},
		),
		"standing_agent_notice": entitydocs.Technical("The operational events each standing agent was " +
			"told of, so each event queues at most one turn (qits-4213); bookkeeping no API hands out"),
		"login_issue": entitydocs.Technical("The open qits-projects ISSUEs filed for qits-egress harness login outages " +
			"(qits-5829); bookkeeping no API hands out"),
		"login_issue_sighting": entitydocs.Technical("When a qits-egress harness login outage was first sighted, " +
			"persisted across restarts for the confirmation window (qits-5829); bookkeeping no API hands out"),
		"agent_transition": entitydocs.Domain(
			"listAdhocTransitionTargets", "transitionAdhocAgent", "cancelAdhocTransition",
			"getAdhocAgent", "listAdhocAgents", "startAdhocAgent", "stopAdhocAgent",
			"removeAdhocAgent", "resolveAdhocRemoval", "keepAdhocAgent",
			"getAgent", "listAgents", "listWorkspaceAgents", "setAgentHarnessPin",
		).Through(apigen.AgentTransition{}, apigen.AgentTransitionTargets{}, apigen.AgentTransitionTarget{}, agents.AdhocAgent{}, agents.Agent{}),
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
