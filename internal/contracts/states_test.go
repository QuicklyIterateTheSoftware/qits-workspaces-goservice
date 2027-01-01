package contracts_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/nodescontrol"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The provider states of the Java service (ProviderStates), each seeded as the Java fixture
// seeds it, with the Java fixtures' ids. The golden masters (golden-masters/index.json) and the
// consumers' pacts name them.

// The Java fixtures' ids.
const (
	projectID            = lt.ProjectID                           // ...000e
	otherProjectID       = "00000000-0000-4000-8000-0000000000ef" // a project of no fixture repository
	wrapperRepo          = lt.RepoID                              // ...0013, invoices
	dispatchRepo         = "00000000-0000-4000-8000-000000000014"
	releasedRepo         = "00000000-0000-4000-8000-000000000015"
	sweptRepo            = "00000000-0000-4000-8000-000000000016" // contract-service
	waitingRepo          = "00000000-0000-4000-8000-000000000017"
	attentionRepo        = "00000000-0000-4000-8000-000000000018"
	historyRepo          = "00000000-0000-4000-8000-000000000019"
	startupRepo          = "00000000-0000-4000-8000-00000000001a"
	otherRepo            = "00000000-0000-4000-8000-0000000000e1" // of another project
	goneRepo             = "00000000-0000-4000-8000-0000000000e2" // the git host has none with this id
	leaseID              = "00000000-0000-4000-8000-000000000023"
	agentActive          = "00000000-0000-4000-8000-0000000000a1"
	agentObsolete        = "00000000-0000-4000-8000-0000000000a2"
	agentRemoved         = "00000000-0000-4000-8000-0000000000a3"
	agentEpic            = "00000000-0000-4000-8000-0000000000a4"
	agentQueued          = "00000000-0000-4000-8000-0000000000a5"
	openWaitID           = "00000000-0000-4000-8000-0000000000b1"
	deskWaitID           = "00000000-0000-4000-8000-0000000000b6"
	projectWaitID        = "00000000-0000-4000-8000-0000000000bb"
	releaseRequestID     = "00000000-0000-4000-8000-0000000000c1"
	ciRunID              = "00000000-0000-4000-8000-0000000000c2"
	sessionID            = "00000000-0000-4000-8000-0000000000d1"
	attachmentID         = "00000000-0000-4000-8000-0000000000f1"
	contractCaller       = "contract-caller"
	contractPerson       = contractCaller          // who leads the ad-hoc agents
	contractInstallation = "contract-installation" // the CLI that claims their leases
	adhocRepo            = "00000000-0000-4000-8000-00000000001b"
	// A project agent's credential: its subject, its token's project and the work item it waits on.
	projectAgentSubject = "tok-project-agent-qits-developer"
	projectAgentProject = "00000000-0000-4000-8000-000000000001"
	projectWorkID       = "00000000-0000-4000-8000-0000000000d2"
	projectWork         = "qits-123"
	projectBranch       = "ticket/qits-123"
	// The release request of the preset waits, by the id the CLI is given.
	releaseRequestQualified = "contract-qits-rr-7"
	imageVersion            = "2026.101.120000"
	entity                  = "contract-00000001-9"
	onePixelPNG             = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
)

// item is a work item of the Java fixtures.
type item struct {
	id, qualified string
	epic          bool
	title         string
}

var (
	bugTicket   = item{"00000000-0000-4000-8000-000000000001", "contract-00000001-9", false, "Invoice totals are off by one cent"}
	epic        = item{"00000000-0000-4000-8000-000000000005", "contract-00000001-1", true, "Export invoices for the accountants"}
	feature     = item{"00000000-0000-4000-8000-000000000006", "contract-00000001-5", false, "PDF export"}
	task        = item{"00000000-0000-4000-8000-000000000010", "contract-00000001-4", false, "Download button on the invoice list"}
	improvement = item{"00000000-0000-4000-8000-00000000000a", "contract-00000001-10", false, "Remember the last export format"}
	maintenance = item{"00000000-0000-4000-8000-00000000000b", "contract-00000001-11", false, "Release request for billing-service is stuck"}
)

// stateSetup seeds one state on a fresh backend; nodesDown starts it with a nodes-control that
// is not there.
type stateSetup struct {
	nodesDown bool
	seed      func(t testing.TB, b *backend)
}

func seed(fn func(t testing.TB, b *backend)) stateSetup { return stateSetup{seed: fn} }

// stateSetups are the states by their slug.
var stateSetups = map[string]stateSetup{
	"a-project-with-no-agents-of-its-own": seed(func(_ testing.TB, b *backend) { b.projectIs("contract") }),
	"a-project-with-a-running-desk":       seed(aRunningDesk),
	// Its workspace has no daemon here, so the session waits for that (qits-5513).
	"a-project-with-a-running-desk-whose-session-shall-end": seed(func(t testing.TB, b *backend) {
		aRunningDesk(t, b)
		b.exec(t, `update agent_worktree set end_session_id = session_id, end_session_asked_at = now() where id = $1`, agentActive)
	}),
	// What qits-projects asks by a readable id (qits-4935).
	"a-project-with-a-running-desk-named-by-its-slug":       seed(aRunningDesk),
	"a-project-with-no-agents-of-its-own-named-by-its-slug": seed(func(_ testing.TB, b *backend) { b.knowsTheTicket() }),
	"an-agent-working-on-a-ticket-asked-for-by-its-qualified-id": seed(func(t testing.TB, b *backend) {
		b.knowsTheTicket()
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	}),
	"a-running-standing-agent": seed(func(t testing.TB, b *backend) {
		slot, err := b.q.InsertStandingSlot(context.Background(), store.InsertStandingSlotParams{RepositoryID: wrapperRepo})
		if err != nil {
			t.Fatal(err)
		}
		b.exec(t, `update workspace set workspace_id = 'ws-standing', runtime_status = 'RUNNING',
			home = 'nodes', container_id = $1, commissioned_token_id = '00000000-0000-4000-8000-000000000022',
			commissioned_token_subject = 'contract-workspace-token', commissioned_token = 'qits_tok_contract-workspace'
			where id = $2`, leaseID, slot.ID)
		b.rowIDs = append(b.rowIDs, slot.ID)
		id := uuid.MustParse("00000000-0000-4000-8000-0000000000a0")
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		a, err := b.q.InsertStandingAgent(context.Background(), store.InsertStandingAgentParams{
			ID:           id,
			RepositoryID: wrapperRepo,
			ProjectSlug:  ptr("qits"),
			AgentName:    ptr("developer"),
			Surface:      ptr("project.agent"),
			Description:  ptr("Standing developer agent"),
			Harness:      apigen.AgentHarnessClaude.String(),
			CreatedAt:    now,
			QueuedAt:     &now,
		})
		if err != nil {
			t.Fatal(err)
		}
		a.WorkspaceID = &slot.ID
		a.RunState = apigen.AgentRunStateRunning.String()
		a.CommissionedTokenSubject = ptr(projectAgentSubject)
		a.PlacedAt = &now
		a.StartedAt = &now
		a.StartedWorkspaceID = &slot.ID
		b.update(t, a)
	}),
	// The ad-hoc agents of contractPerson (qits-4755).
	"a-project-to-run-an-adhoc-agent-in": seed(func(t testing.TB, b *backend) { b.adhocWrapper() }),
	"an-adhoc-agent-whose-lease-waits-for-its-claim": seed(func(t testing.TB, b *backend) {
		b.adhocAgent(t, apigen.WorkspaceRuntimeStatusQueued.String(), lifecycle.StateQueued)
	}),
	"a-running-adhoc-agent": seed(runningAdhocAgent),
	// Its leader asked for its removal (qits-5852).
	"an-adhoc-agent-that-resolves-its-work-before-its-removal": seed(func(t testing.TB, b *backend) {
		runningAdhocAgent(t, b)
		b.askedRemoval(t, nil)
	}),
	"an-adhoc-agent-that-stayed-with-its-leftover-work": seed(func(t testing.TB, b *backend) {
		runningAdhocAgent(t, b)
		b.askedRemoval(t, ptr("it ended its turn, and still has work that is not pushed: uncommitted changes in qits-ci-service"))
	}),
	"a-stopped-adhoc-agent":                seed(stoppedAdhocAgent),
	"a-stopped-adhoc-agent-and-an-old-cli": seed(stoppedAdhocAgent),
	// Their leases (qits-5350).
	"an-adhoc-lease-waiting-for-its-claim": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateQueued, "")
	}),
	"a-claimed-adhoc-lease": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateRunning, contractInstallation)
	}),
	"an-ending-adhoc-lease": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateEnding, contractInstallation)
	}),
	"an-ended-adhoc-lease": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateEnded, contractInstallation)
	}),
	"an-adhoc-lease-claimed-by-another-installation": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateGranted, "another-installation")
	}),
	"an-adhoc-workspace-that-its-leader-removed": seed(func(t testing.TB, b *backend) {
		b.keptLease(t, lifecycle.StateEnded, contractInstallation)
		b.exec(t, `update workspace set status = 'ABANDONED', resolved_at = now(), removed_by_leader_at = now()
			where id = (select workspace_id from adhoc_lease where id = $1)`, leaseID)
	}),
	"no-adhoc-lease-with-that-id":  seed(func(testing.TB, *backend) {}),
	"a-configured-workspace-image": seed(func(testing.TB, *backend) {}),
	// Where new workspaces are placed (qits-5341): nodes-control has lab and nas, and both are listed.
	"two-placement-nodes": seed(func(t testing.TB, b *backend) {
		b.life.WithNodes(t)
		b.life.PlaceOn(t, lt.NodeLab, lt.NodeNas)
	}),
	// The node of the list was deleted, and its machine joined again as nas (qits-5997).
	"a-placement-node-that-joined-again": seed(func(t testing.TB, b *backend) {
		b.life.WithNodes(t)
		b.exec(t, `insert into placement_node (name, position, added_at) values ('gone', 1, now())`)
	}),
	// The desk's capacity (qits-5341, qits-5398): three nodes on nodes-control (lab, full, nas),
	// with a running workspace container on nas and full below one workspace's memory.
	"workspace-capacity-on-a-placement-node-and-lease-targets": seed(func(t testing.TB, b *backend) {
		const fullID = "00000000-0000-4000-8000-0000000000f1"
		b.life.Nodes.Snapshot(func(n *lt.NodesControl) {
			n.Nodes = append(n.Nodes, nodescontrol.Node{ID: fullID, Target: "full", Capabilities: nodescontrol.Capabilities{Docker: true}})
			n.Resources = append(n.Resources, nodescontrol.Resources{NodeID: fullID, Target: "full", State: "current", Memory: &nodescontrol.Memory{AvailableBytes: 4 << 30}})
		})
		b.life.PlaceOn(t, lt.NodeLab, "full", lt.NodeNas)
		used, ref := int64(1)<<30, "ws-1"
		b.life.Nodes.Add(nodescontrol.Container{ID: "00000000-0000-4000-8000-0000000000c9", Consumer: lifecycle.Consumer, Reference: &ref,
			Node: nodescontrol.NodeRef{Target: lt.NodeNas}, MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning, MemoryUsedBytes: &used})
	}),
	// The workers (qits-5421).
	"a-platform-with-room-for-a-worker": seed(func(t testing.TB, b *backend) { b.mayHaveWorkers(t) }),
	"a-worker-at-work":                  seed(aWorkerAtWork),
	"a-worker-that-waits-for-quota":     seed(aWorkerThatWaitsForQuota),
	"a-platform-that-knows-its-quotas":  seed(theQuotas),
	"a-worker-with-a-memory-request":    seed(aWorkerWithMemoryRequest),

	"a-work-item-with-no-workspaces":     seed(func(testing.TB, *backend) {}),
	"no-agent-with-that-id":              seed(func(testing.TB, *backend) {}),
	"no-work-item-has-an-open-workspace": seed(func(testing.TB, *backend) {}),

	"a-project-with-agents-bound-to-work-items": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
		b.byState(t, agentRemoved, &slot, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String())
		b.byState(t, agentObsolete, &slot, apigen.AgentStateObsolete.String(), apigen.AgentRunStateStopped.String())
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
		sha := "0123456789abcdef0123456789abcdef01234567"
		if err := b.q.UpsertAgentBranch(context.Background(), store.UpsertAgentBranchParams{AgentID: uuid.MustParse(agentActive),
			RepositoryID: releasedRepo, Branch: "ticket/contract-00000001-9-totals", Sha: &sha, PushedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}),
	"a-project-with-archived-agents": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		b.agent(t, agentRemoved, &slot, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String(), bugTicket, wrapperRepo, base.Add(1*time.Minute))
		b.exec(t, `update agent_worktree set obsolete_at = $2, removed_at = $3, last_activity_at = $3 where id = $1`, agentRemoved, base.Add(15*time.Minute), base.Add(20*time.Minute))
		b.agent(t, agentObsolete, &slot, apigen.AgentStateObsolete.String(), apigen.AgentRunStateStopped.String(), epic, wrapperRepo, base.Add(5*time.Minute))
		b.exec(t, `update agent_worktree set obsolete_at = $2, removed_at = null, last_activity_at = $2 where id = $1`, agentObsolete, base.Add(10*time.Minute))
		b.agent(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), bugTicket, wrapperRepo, base.Add(30*time.Minute))
		sha := "0123456789abcdef0123456789abcdef01234567"
		if err := b.q.UpsertAgentBranch(context.Background(), store.UpsertAgentBranchParams{AgentID: uuid.MustParse(agentRemoved),
			RepositoryID: releasedRepo, Branch: "ticket/contract-00000001-9-totals", Sha: &sha, PushedAt: base.Add(18 * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}),
	// Whose an agent's repository is, or that it is gone, or that it is not known (qits-4915).
	"an-agent-whose-repository-belongs-to-another-project": seed(func(t testing.TB, b *backend) { b.agentIn(t, otherRepo) }),
	"an-agent-whose-repository-is-gone":                    seed(func(t testing.TB, b *backend) { b.agentIn(t, goneRepo) }),
	"an-agent-whose-repository-cannot-be-looked-up": seed(func(t testing.TB, b *backend) {
		b.agentIn(t, otherRepo)
		b.life.Repos.Down = true
	}),
	"an-agent-working-on-a-ticket": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	}),
	"a-project-with-workspace-slots-hosting-agents": seed(slotsHostingAgents),
	"a-workspace-slot-hosting-agents":               seed(slotsHostingAgents),
	"agents-of-two-projects-waiting":                seed(agentsOfTwoProjectsWaiting),
	"workspaces-of-two-projects":                    seed(workspacesOfTwoProjects),
	"an-agent-whose-workspace-is-starting": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusProvisioning.String(), leased: true})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
		b.openWait(t)
		b.life.Service.Processes.Begin(slot)
	}),
	"an-agent-with-a-saved-prompt-draft": seed(func(t testing.TB, b *backend) {
		agentInARunningSlot(t, b)
		prompt := "Check the rounding in the invoice totals."
		if _, err := b.q.UpsertPromptDraft(context.Background(), store.UpsertPromptDraftParams{AgentID: uuid.MustParse(agentActive),
			Content: `{"text":"Check the rounding in the invoice totals.","picked":[]}`, SerializedPrompt: &prompt}); err != nil {
			t.Fatal(err)
		}
	}),
	"an-agent-with-no-prompt-draft": seed(func(t testing.TB, b *backend) { agentInARunningSlot(t, b) }),
	"an-agent-with-a-prompt-attachment": seed(func(t testing.TB, b *backend) {
		agentInARunningSlot(t, b)
		raw, _ := base64.StdEncoding.DecodeString(onePixelPNG)
		if _, err := b.q.InsertPromptAttachment(context.Background(), store.InsertPromptAttachmentParams{ID: attachmentID,
			AgentID: uuid.MustParse(agentActive), MimeType: "image/png", Label: "Pasted image 1", Source: apigen.PromptAttachmentSourcePaste.String(),
			Bytes: raw, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}),
	"an-agent-whose-workspace-daemon-is-not-connected": seed(func(t testing.TB, b *backend) { agentInARunningSlot(t, b) }),
	"an-agent-with-leftover-work": seed(func(t testing.TB, b *backend) {
		b.daemon.serve(agentInARunningSlot(t, b))
	}),
	"an-agent-in-the-middle-of-a-turn": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
		b.change(t, agentActive, func(a *store.AgentWorktree) { a.CommandID = ptr("contract-command-1") })
		b.daemon.serve(slot)
	}),
	"an-agent-waiting-for-a-workspace-slot": seed(func(t testing.TB, b *backend) {
		// AgentRemoved names the item, which qits-projects' desk reads.
		b.items.byID[improvement.id] = agents.WorkItem{ID: improvement.id, QualifiedID: improvement.qualified, ProjectID: projectID}
		b.agent(t, agentQueued, nil, apigen.AgentStateActive.String(), apigen.AgentRunStateQueued.String(), improvement, wrapperRepo, time.Now())
	}),
	"a-stopped-workspace-slot": seed(func(t testing.TB, b *backend) {
		b.life.PlaceOn(t, lt.NodeNas)
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusStopped.String()})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	}),
	// A STOPPED agent holding its commissioned token, which a renewal replaces (qits-4742): the
	// fake qits-idp mints tok-<agent id>, so the old id goes.
	"an-agent-holding-a-commissioned-token": seed(func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusStopped.String()})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateStopped.String())
		b.exec(t, `update agent_worktree set commissioned_token_id = '00000000-0000-4000-8000-000000000024',
			commissioned_token = 'qits_tok_contract-agent' where id = $1`, agentActive)
	}),
	// The renewal waits for the agent's rest, here for a daemon that would tell of it (qits-5534).
	"an-agent-whose-token-renewal-is-noted": seed(func(t testing.TB, b *backend) {
		slot := agentInARunningSlot(t, b)
		b.exec(t, `update agent_worktree set commissioned_token_id = '00000000-0000-4000-8000-000000000024',
			commissioned_token = 'qits_tok_contract-agent', started_workspace_id = $2, started_at = now(),
			token_renewal_requested_at = now(), token_renewal_requested_by = 'alice' where id = $1`, agentActive, slot)
	}),
	"a-stopped-workspace-slot-with-no-agents": seed(func(t testing.TB, b *backend) {
		b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusStopped.String()})
	}),
	"a-workspace-slot-with-its-daemon-connected": seed(func(t testing.TB, b *backend) {
		b.connectDaemon(t, agentInARunningSlot(t, b))
	}),
	"a-workspace-slot-whose-daemon-holds-an-agent-image": seed(func(t testing.TB, b *backend) {
		slot := agentInARunningSlot(t, b)
		b.connectDaemonForState(t, slot, daemonImageState, imageFallbackRecordings(slot))
	}),
	"a-workspace-slot-whose-daemon-holds-a-pitched-agent-image": seed(func(t testing.TB, b *backend) {
		slot := agentInARunningSlot(t, b)
		b.connectDaemonForState(t, slot, daemonPitchedImageState, pitchedImageFallbackRecordings(slot))
	}),
	"an-agent-named-by-its-work-item": seed(func(t testing.TB, b *backend) {
		b.items.byID[bugTicket.id] = agents.WorkItem{ID: bugTicket.id, QualifiedID: bugTicket.qualified, ProjectID: projectID}
		b.connectDaemon(t, agentInARunningSlot(t, b))
		// Its first message is held (qits-5172).
		b.change(t, agentActive, func(a *store.AgentWorktree) {
			a.PendingText, a.SaidText, a.SaidID, a.SaidHeldReason = ptr("go"), ptr("go"), ptr(uuid.New()), ptr("STARTING")
		})
	}),
	"a-workspace-slot-qits-system-cannot-be-asked-about": {nodesDown: true, seed: func(t testing.TB, b *backend) {
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusStopped.String(), leased: true, node: lt.NodeNas})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	}},
	"a-workspace-slot-running-on-a-target": seed(func(t testing.TB, b *backend) {
		b.life.PlaceOn(t, lt.NodeNas)
		slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true, node: lt.NodeNas})
		b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
		ref := fmt.Sprintf("ws-%d", slot)
		b.life.Nodes.Add(nodescontrol.Container{ID: leaseID, Consumer: lifecycle.Consumer, Reference: &ref,
			Node: nodescontrol.NodeRef{ID: lt.NodeNasID, Target: lt.NodeNas}, MemoryMb: 6144, Wanted: "running", State: nodescontrol.StateRunning})
	}),
	"a-workspace-slot-on-a-target-qits-system-has-named": seed(func(t testing.TB, b *backend) {
		b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true, node: "contract-node"})
	}),
	"a-project-with-agents-needing-attention":              seed(agentsNeedingAttention),
	"a-project-with-an-agent-overdue-on-a-release-request": seed(agentOverdueOnARequest),
	"a-project-with-agents-starting-up":                    seed(agentsStartingUp),

	// The reads (qits-3347).
	"a-project-with-workspaces-bound-to-work-items": seed(boundToWorkItems),
	"a-repository-with-workspace-history": seed(func(t testing.TB, b *backend) {
		b.row(t, row{repo: historyRepo, label: "ticket-invoice-totals-are-off-by-one-cent", status: apigen.WorkspaceStatusIntegrated.String(),
			preamble: ptr("Fix the rounding in the invoice totals."), result: ptr("Rounded each line before summing; integrated."),
			resolved: true})
	}),
	"a-resolved-workspace-slot-with-an-archived-agent-session": seed(func(t testing.TB, b *backend) {
		slot := b.row(t, row{repo: wrapperRepo, label: "ws-contract", status: apigen.WorkspaceStatusAbandoned.String(),
			result: ptr("Removed: its last agent was removed (qits-1152, D2)."), resolved: true})
		b.life.Agent(t, uuid.MustParse(agentActive), slot, entity, false)
		b.exec(t, `update agent_worktree set state = $2, run_state = $3, removed_at = now() where id = $1`,
			agentActive, apigen.AgentStateRemoved.String(), apigen.AgentRunStateStopped.String())
		branch := "ticket/" + entity
		turn := func(typ, text, at string) string {
			return `{"type":"` + typ + `","gitBranch":"` + branch + `","timestamp":"` + at + `","message":{"content":"` + text + `"}}`
		}
		lines := turn("user", "Fix the rounding in the invoice totals.", "2026-01-01T00:05:00Z") + "\n" +
			turn("assistant", "Rounded each line before summing; the totals match now.", "2026-01-01T00:06:00Z") + "\n"
		if a, err := b.store.Append(uuid.MustParse(agentActive), sessionID, "main", 0, lines); err != nil || !a.Appended {
			t.Fatalf("%+v %v", a, err)
		}
		b.exec(t, `insert into agent_usage values ($1, 'claude-opus-5-5', 2, 10, 20, 30, 40, '2026-01-01T00:06:00Z', '2026-01-01T00:07:00Z'),
			($1, '', 1, 1, 2, 0, 0, '2026-01-01T00:07:00Z', '2026-01-01T00:07:00Z')`, agentActive)
	}),
	"an-agent-owning-a-released-branch": seed(func(t testing.TB, b *backend) {
		slot := b.row(t, row{repo: wrapperRepo, label: "ws-contract", status: apigen.WorkspaceStatusActive.String(), runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
		b.readAgent(t, readAgent{id: agentActive, workID: bugTicket.id, entity: entity, branch: "ticket/" + entity,
			state: apigen.AgentStateActive.String(), entityStatus: "VERIFIED", workspace: slot})
	}),
	"repositories-with-merged-branches": seed(func(t testing.TB, b *backend) {
		b.bares.Register(sweptRepo, bt.Origin(t, "contract-service"))
	}),

	// The waits (qits-3346).
	"an-agent-with-an-open-wait": seed(func(t testing.TB, b *backend) {
		b.waitingAgent(t)
		sel := releaseRequestSelection(t, releaseRequestID)
		b.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(openWaitID), AgentID: ptr(uuid.MustParse(agentActive)),
			Label: "release-request " + releaseRequestID, Selection: &sel, EventName: ptr("ReleaseRequestStateChanged")})
	}),
	// An agent names the item its wait is for (qits-5106).
	"an-agent-with-an-open-wait-for-a-work-item": seed(func(t testing.TB, b *backend) {
		b.waitingAgent(t)
		b.work.add(waits.WorkItem{ID: projectWorkID, QualifiedID: projectWork, Archetype: "TICKET", ProjectID: projectID, ProjectSlug: "contract-qits"})
		sel := releaseRequestSelection(t, releaseRequestID)
		b.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(openWaitID), AgentID: ptr(uuid.MustParse(agentActive)),
			WorkID: ptr(uuid.MustParse(projectWorkID)), WorkQualifiedID: ptr(projectWork),
			Label: "release-request " + releaseRequestID, Selection: &sel, EventName: ptr("ReleaseRequestStateChanged")})
	}),
	"an-agent-declaring-a-wait-on-a-release-request": seed(func(t testing.TB, b *backend) { b.waitingAgent(t) }),
	"an-agent-declaring-a-wait-on-a-ci-run":          seed(func(t testing.TB, b *backend) { b.waitingAgent(t) }),
	"an-agent-declaring-a-timer":                     seed(func(t testing.TB, b *backend) { b.waitingAgent(t) }),
	"a-project-desk-with-an-open-wait": seed(func(t testing.TB, b *backend) {
		sel := releaseRequestSelection(t, releaseRequestID)
		b.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(deskWaitID), ProjectSlug: ptr("contract-qits"),
			WaiterSubject: ptr(contractCaller), Label: "release-request " + releaseRequestID, Selection: &sel,
			EventName: ptr("ReleaseRequestStateChanged")})
	}),
	"a-project-agent-declaring-a-wait-for-a-work-item": seed(func(t testing.TB, b *backend) { projectAgentWait(t, b, false) }),
	"a-project-agent-with-an-open-wait":                seed(func(t testing.TB, b *backend) { projectAgentWait(t, b, true) }),

	// The preset waits (qits-3651): a branch or a release request named in the body, its
	// subject looked up at the declaration.
	"a-project-agent-declaring-a-wait-on-a-branch-in-a-release-request": seed(func(t testing.TB, b *backend) {
		projectAgentWait(t, b, false)
		b.lookups.add(apigen.WaitSubjectKindBranch.String(), projectBranch, waits.Resolved{Branch: deliveredTo("JOINED")})
	}),
	"a-project-agent-declaring-a-wait-on-a-live-branch": seed(func(t testing.TB, b *backend) {
		projectAgentWait(t, b, false)
		b.lookups.add(apigen.WaitSubjectKindBranch.String(), projectBranch, waits.Resolved{Branch: deliveredTo("LIVE")})
	}),
	"an-agent-declaring-a-wait-on-a-pending-release-request":   seed(func(t testing.TB, b *backend) { requestIn(t, b, "PENDING") }),
	"an-agent-declaring-a-wait-on-a-rejected-release-request":  seed(func(t testing.TB, b *backend) { requestIn(t, b, "REJECTED") }),
	"an-agent-declaring-a-wait-on-a-finalized-release-request": seed(func(t testing.TB, b *backend) { requestIn(t, b, "FINALIZED") }),
}

func ptr[T any](v T) *T { return &v }

// --- the slots and agents ------------------------------------------------------------------------

// slotOf is a slot row: its repository, workspace id and runtime status; leased places it on
// nodes-control with the fixture's container id and workspace token (and node when set).
type slotOf struct {
	repo, label, runtime string
	leased               bool
	lease                string
	node                 string
	// unlisted leaves the row out of the state's write order, as Java leaves it out of
	// Setup.rowIds: the golden masters number it where it first appears.
	unlisted bool
}

// knowsTheTicket has qits-projects know bugTicket by both its ids.
func (b *backend) knowsTheTicket() {
	b.items.byID[bugTicket.id] = agents.WorkItem{ID: bugTicket.id, QualifiedID: bugTicket.qualified, ProjectID: projectID}
}

// projectIs gives the project the slug that the interactions of the state name it by.
func (b *backend) projectIs(slug string) {
	b.items.slug = slug
	for id, r := range b.life.Repos.Byid {
		if r.ProjectID == projectID {
			r.ProjectSlug = slug
			b.life.Repos.Byid[id] = r
		}
	}
}

// aRunningDesk is a project whose desk runs and has said something.
func aRunningDesk(t testing.TB, b *backend) {
	ctx := context.Background()
	slot, err := b.q.InsertProjectSlot(ctx, store.InsertProjectSlotParams{RepositoryID: wrapperRepo})
	if err != nil {
		t.Fatal(err)
	}
	b.exec(t, `update workspace set runtime_status = 'RUNNING' where id = $1`, slot.ID)
	b.rowIDs = append(b.rowIDs, slot.ID)
	if _, err := b.q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{
		ID: uuid.MustParse(agentActive), RepositoryID: wrapperRepo, ProjectSlug: &b.items.slug,
		AgentName: ptr("desk"), Surface: ptr("project.work"), TokenKind: ptr("desk-delivery"), TokenContext: ptr(projectID),
		SessionID: ptr(sessionID), Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateQueued.String(), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	b.exec(t, `update agent_worktree set run_state = 'RUNNING', workspace_id = $1, placed_at = now(), command_id = $2,
		commissioned_token_id = 'tok-1', commissioned_token = 'secret', commissioned_token_subject = 'tok-desk-delivery-contract'
		where id = $3`, slot.ID, agentRemoved, agentActive)
	said := `{"type":"user","message":{"content":"What waits for me?"}}
{"type":"assistant","timestamp":"2026-01-01T00:00:00.000Z","message":{"content":[{"type":"text","text":"Nothing waits for you."}]}}
`
	if a, err := b.store.Append(uuid.MustParse(agentActive), sessionID, "main", 0, said); err != nil || !a.Appended {
		t.Fatalf("append: %+v %v", a, err)
	}
}

func (b *backend) slot(t testing.TB, s slotOf) int64 {
	t.Helper()
	w, err := b.q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: s.repo})
	if err != nil {
		t.Fatal(err)
	}
	b.exec(t, "update workspace set workspace_id = $1, runtime_status = $2 where id = $3", s.label, s.runtime, w.ID)
	switch {
	case s.leased:
		b.exec(t, `update workspace set home = 'nodes', container_id = $1, node = nullif($2, ''),
			commissioned_token_id = '00000000-0000-4000-8000-000000000022',
			commissioned_token_subject = 'contract-workspace-token', commissioned_token = 'qits_tok_contract-workspace' where id = $3`,
			leaseID, s.node, w.ID)
	case s.lease != "":
		b.exec(t, "update workspace set lease_id = $1 where id = $2", s.lease, w.ID)
	case s.runtime == apigen.WorkspaceRuntimeStatusQueued.String() && s.repo == waitingRepo:
		b.exec(t, "update workspace set queued_at = now() where id = $1", w.ID)
	}
	if !s.unlisted {
		b.rowIDs = append(b.rowIDs, w.ID)
	}
	return w.ID
}

// agent is Java ProviderStates.agent: an agent of the item in the slot.
func (b *backend) agent(t testing.TB, id string, slot *int64, state, run string, it item, repository string, created time.Time) {
	t.Helper()
	prefix := "ticket/"
	if it.epic {
		prefix = "epic/"
	}
	branch := prefix + it.qualified
	var ticket, epicID *string
	if it.epic {
		epicID = &it.id
	} else {
		ticket = &it.id
	}
	status := "VERIFIED"
	if state == apigen.AgentStateActive.String() {
		status = "IMPLEMENTING"
	}
	refs := `["refs/heads/` + branch + `","refs/heads/` + branch + `-*"]`
	a, err := b.q.InsertAgent(context.Background(), store.InsertAgentParams{ID: uuid.MustParse(id), RepositoryID: repository,
		WorkID: &it.id, EntityID: &it.qualified, TicketID: ticket, EpicID: epicID, WrapperBranch: &branch, Harness: apigen.AgentHarnessClaude.String(),
		EntityTitle: &it.title, EntityStatus: &status, EntityBlocked: ptr(false), GitRefs: &refs, CreatedAt: created})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.WorkspaceID, a.State, a.RunState, a.CommissionedTokenSubject, a.LastActivityAt = slot, state, run, ptr(contractCaller), &now
	if state != apigen.AgentStateActive.String() {
		a.ObsoleteAt = &now
	}
	if state == apigen.AgentStateRemoved.String() {
		a.RemovedAt = &now
	}
	if run == apigen.AgentRunStateQueued.String() {
		a.QueuedAt = &created
	}
	b.update(t, a)
}

// agentIn is the bug ticket's agent, which stands in the repository and pushed a branch to it.
func (b *backend) agentIn(t testing.TB, repository string) {
	t.Helper()
	b.knowsTheTicket()
	slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
	b.agent(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), bugTicket, repository, time.Now())
	sha := "0123456789abcdef0123456789abcdef01234567"
	if err := b.q.UpsertAgentBranch(context.Background(), store.UpsertAgentBranchParams{AgentID: uuid.MustParse(agentActive),
		RepositoryID: repository, Branch: "ticket/contract-00000001-9-totals", Sha: &sha, PushedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func (b *backend) update(t testing.TB, a store.AgentWorktree) {
	t.Helper()
	if _, err := b.q.UpdateAgent(context.Background(), agents.Params(a)); err != nil {
		t.Fatal(err)
	}
}

func (b *backend) change(t testing.TB, id string, fn func(a *store.AgentWorktree)) {
	t.Helper()
	a, err := b.q.GetAgent(context.Background(), uuid.MustParse(id))
	if err != nil {
		t.Fatal(err)
	}
	fn(&a)
	b.update(t, a)
}

// byState is an agent of the bug ticket, created a minute earlier per state ordinal.
func (b *backend) byState(t testing.TB, id string, slot *int64, state, run string) {
	ordinal := map[string]int{apigen.AgentStateActive.String(): 0, apigen.AgentStateObsolete.String(): 1, apigen.AgentStateRemoved.String(): 2}[state]
	b.agent(t, id, slot, state, run, bugTicket, wrapperRepo, time.Now().Add(-time.Duration(ordinal)*time.Minute))
}

func (b *backend) exec(t testing.TB, sql string, args ...any) {
	t.Helper()
	if _, err := b.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// agentWait is an OPEN wait of an agent; subject fields when kind is set.
type agentWait struct {
	id, agent, label, event, path, ref string
	kind, targets                      string
	state                              *string
	stateAt                            *time.Time
	created                            time.Time
	expires, expectedBy                *time.Time
	subjectID, qualified, project      *string
}

func (b *backend) wait(t testing.TB, w agentWait) {
	t.Helper()
	sel := fmt.Sprintf(`{"event":%q,"when":[[{"path":%q,"op":"exact","value":%q}]]}`, w.event, w.path, w.ref)
	var kind, ref, targets *string
	var resolved *time.Time
	if w.kind != "" {
		kind, ref, targets, resolved = &w.kind, &w.ref, &w.targets, &w.created
	}
	b.exec(t, `insert into agent_wait (id, agent_id, label, selection, event_name, created_at, expires_at, subject_kind, subject_ref,
		target_states, subject_state, subject_state_at, subject_resolved_at, subject_expected_by, subject_id, subject_qualified_id,
		subject_project_slug)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`,
		w.id, w.agent, w.label, sel, w.event, w.created, w.expires, kind, ref, targets, w.state, w.stateAt, resolved, w.expectedBy,
		w.subjectID, w.qualified, w.project)
}

// openWait: the bug ticket's agent waits on a release request, two hours to run.
func (b *backend) openWait(t testing.TB) {
	now := time.Now()
	b.wait(t, agentWait{id: openWaitID, agent: agentActive, label: "release-request " + releaseRequestID,
		event: "ReleaseRequestStateChanged", path: "releaseRequestId", ref: releaseRequestID, created: now,
		expires: ptr(now.Add(2 * time.Hour))})
	// Java's selection has a second condition (state FINALIZED).
	b.exec(t, `update agent_wait set selection = $1 where id = $2`,
		`{"event":"ReleaseRequestStateChanged","when":[[{"path":"releaseRequestId","op":"exact","value":"`+releaseRequestID+
			`"},{"path":"state","op":"exact","value":"FINALIZED"}]]}`, openWaitID)
}

// agentsOfTwoProjectsWaiting: the active agents of every project (qits-5418). Each waits on a request of the
// other's project, which is overdue.
func agentsOfTwoProjectsWaiting(t testing.TB, b *backend) {
	now := time.Now()
	for i, of := range []struct {
		repo, agent, wait, ref, request, project string
		it                                       item
	}{
		{attentionRepo, "00000000-0000-4000-8000-0000000000c1", "00000000-0000-4000-8000-0000000000c2",
			"00000000-0000-4000-8000-0000000000c3", "ledger-rr-7", "ledger", maintenance},
		{otherRepo, "00000000-0000-4000-8000-0000000000c4", "00000000-0000-4000-8000-0000000000c5",
			"00000000-0000-4000-8000-0000000000c6", "contract-qits-rr-369", "contract-qits",
			item{"00000000-0000-4000-8000-0000000000c7", "ledger-3", false, "Close the books of the quarter"}},
	} {
		slot := b.slot(t, slotOf{repo: of.repo, label: fmt.Sprintf("ws-contract-%d", i+1), runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
		b.agent(t, of.agent, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), of.it, of.repo,
			now.Add(-time.Duration(i+1)*time.Minute))
		b.wait(t, agentWait{id: of.wait, agent: of.agent, label: "release request " + of.request + " to end",
			event: "ReleaseRequestStateChanged", path: "releaseRequestId", ref: of.ref, kind: "RELEASE_REQUEST", targets: rrTargets,
			state: ptr("RELEASED"), stateAt: ptr(now.Add(-(3*time.Hour + 5*time.Minute + 5*time.Second))), created: now.Add(-4 * time.Hour),
			subjectID: ptr(of.ref), qualified: ptr(of.request), project: ptr(of.project)})
	}
	b.agents.ReevaluateAll(context.Background())
}

// workspacesOfTwoProjects: the list of every repository (qits-5418) names each one's.
func workspacesOfTwoProjects(t testing.TB, b *backend) {
	for _, of := range []struct{ repo, project, name, label, runtime string }{
		{wrapperRepo, "contract-qits", "contract-qits", "ws-contract", apigen.WorkspaceRuntimeStatusStopped.String()},
		{startupRepo, "contract-second", "contract-second", "ws-contract-2", apigen.WorkspaceRuntimeStatusStopped.String()},
	} {
		id := b.slot(t, slotOf{repo: of.repo, label: of.label, runtime: of.runtime})
		b.exec(t, "update workspace set repository_project = $1, repository_name = $2 where id = $3", of.project, of.name, id)
	}
}

func slotsHostingAgents(t testing.TB, b *backend) {
	slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
	// Each created as it is written, so newest first is the reverse order.
	b.agent(t, agentEpic, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateStopped.String(), epic, wrapperRepo, time.Now())
	b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	b.openWait(t)
	b.agent(t, agentQueued, nil, apigen.AgentStateActive.String(), apigen.AgentRunStateQueued.String(), improvement, wrapperRepo, time.Now())
}

func agentInARunningSlot(t testing.TB, b *backend) int64 {
	slot := b.slot(t, slotOf{repo: wrapperRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusRunning.String(), leased: true})
	b.byState(t, agentActive, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String())
	b.change(t, agentActive, func(a *store.AgentWorktree) { a.StartedWorkspaceID = &slot })
	return slot
}

var subjectStateAt = time.Date(2026, 10, 20, 10, 42, 0, 0, time.UTC)

const rrTargets = `["FINALIZED","REJECTED","FAILED","WITHDRAWN","OBSOLETE"]`

func agentsNeedingAttention(t testing.TB, b *backend) {
	now := time.Now()
	slot := b.slot(t, slotOf{repo: attentionRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
	at := func(id string, it item, age int) {
		b.agent(t, id, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), it, attentionRepo, now.Add(-time.Duration(age)*time.Minute))
	}
	at("00000000-0000-4000-8000-0000000000a6", bugTicket, 1)
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b2", agent: "00000000-0000-4000-8000-0000000000a6",
		label: "release request contract-qits-rr-368 to end", event: "ReleaseRequestStateChanged", path: "releaseRequestId",
		ref: releaseRequestID, kind: "RELEASE_REQUEST", targets: rrTargets, state: ptr("FINALIZED"), stateAt: &subjectStateAt,
		created: now.Add(-2 * time.Hour), subjectID: ptr(releaseRequestID), qualified: ptr("contract-qits-rr-368"), project: ptr("contract-qits")})

	at("00000000-0000-4000-8000-0000000000a7", epic, 2)
	b.change(t, "00000000-0000-4000-8000-0000000000a7", func(a *store.AgentWorktree) {
		blockedAt := now.Add(-(50*time.Minute + 5*time.Second))
		a.EntityBlocked, a.BlockSource, a.BlockAuthor = ptr(true), ptr("EXPLICIT"), ptr("contract-person")
		a.BlockedAt, a.DeskAskedAt = &blockedAt, ptr(blockedAt.Add(-2*time.Hour))
	})

	at("00000000-0000-4000-8000-0000000000a8", feature, 3)
	b.change(t, "00000000-0000-4000-8000-0000000000a8", func(a *store.AgentWorktree) {
		a.WaitingSince = ptr(now.Add(-(42*time.Minute + 5*time.Second)))
		a.NudgeCount, a.NudgedAt = 3, ptr(now.Add(-time.Hour))
	})

	at("00000000-0000-4000-8000-0000000000a9", task, 4)
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b3", agent: "00000000-0000-4000-8000-0000000000a9",
		// A CI step run at qits-release (qits-4063), waited for to end. Its ref stays a uuid and
		// its target states five: the consumers' pacts of this state bind them so.
		label: "CI run 00000000 to end", event: "ReleaseRequestStepChanged", path: "stepRunId", ref: ciRunID, kind: "CI_RUN",
		targets: `["SUCCEEDED","FAILED","SKIPPED","SUPERSEDED","OWED"]`, state: ptr("RUNNING"),
		stateAt: ptr(now.Add(-(100*time.Minute + 5*time.Second))), created: now.Add(-110 * time.Minute),
		subjectID: ptr(ciRunID), expectedBy: ptr(now.Add(-(65*time.Minute + 5*time.Second))), project: ptr("contract-second")})

	at("00000000-0000-4000-8000-0000000000aa", improvement, 5)
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b4", agent: "00000000-0000-4000-8000-0000000000aa",
		label: "work " + task.qualified + " VERIFIED", event: "EntityTransitioned", path: "entities[].entityId", ref: task.id,
		kind: "WORK_ITEM", targets: `["VERIFIED"]`, state: ptr("IMPLEMENTING"), stateAt: &subjectStateAt,
		created: now.Add(-30 * time.Minute), subjectID: ptr(task.id), qualified: ptr(task.qualified), project: ptr("contract-00000001")})
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b5", agent: "00000000-0000-4000-8000-0000000000aa",
		label: "a comment on " + task.qualified, event: "EntityCommented", path: "entityId", ref: task.id, kind: "COMMENTS",
		targets: `[]`, created: now.Add(-1700 * time.Second)})
	b.agents.ReevaluateAll(context.Background())
}

func agentOverdueOnARequest(t testing.TB, b *backend) {
	now := time.Now()
	slot := b.slot(t, slotOf{repo: attentionRepo, label: "ws-contract", runtime: apigen.WorkspaceRuntimeStatusQueued.String()})
	id := "00000000-0000-4000-8000-0000000000b7"
	overdueRR := "00000000-0000-4000-8000-0000000000ba"
	b.agent(t, id, &slot, apigen.AgentStateActive.String(), apigen.AgentRunStateRunning.String(), maintenance, attentionRepo, now.Add(-time.Minute))
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b8", agent: id, label: "release request contract-qits-rr-369 to end",
		event: "ReleaseRequestStateChanged", path: "releaseRequestId", ref: overdueRR, kind: "RELEASE_REQUEST", targets: rrTargets,
		state: ptr("RELEASED"), stateAt: ptr(now.Add(-(3*time.Hour + 5*time.Minute + 5*time.Second))), created: now.Add(-4 * time.Hour),
		subjectID: ptr(overdueRR), qualified: ptr("contract-qits-rr-369")})
	b.wait(t, agentWait{id: "00000000-0000-4000-8000-0000000000b9", agent: id, label: "a comment on " + maintenance.qualified,
		event: "EntityCommented", path: "entityId", ref: maintenance.id, kind: "COMMENTS", targets: `[]`, created: now.Add(-3 * time.Hour),
		subjectID: ptr(maintenance.id), qualified: ptr(maintenance.qualified)})
	b.agents.ReevaluateAll(context.Background())
}

func agentsStartingUp(t testing.TB, b *backend) {
	now := time.Now()
	// A lease of this service waits, so the queued agent is offered no new slot. Java leaves it out
	// of the state's write order.
	b.slot(t, slotOf{repo: waitingRepo, label: "contract-waiting", runtime: apigen.WorkspaceRuntimeStatusQueued.String(), unlisted: true})
	provisioning := b.slot(t, slotOf{repo: startupRepo, label: "ws-contract-1", runtime: apigen.WorkspaceRuntimeStatusProvisioning.String()})
	b.exec(t, "update workspace set runtime_error = 'pulling the workspace image' where id = $1", provisioning)
	running := b.slot(t, slotOf{repo: startupRepo, label: "ws-contract-2", runtime: apigen.WorkspaceRuntimeStatusRunning.String()})
	up := func(id string, slot *int64, run string, it item, age int) {
		b.agent(t, id, slot, apigen.AgentStateActive.String(), run, it, startupRepo, now.Add(-time.Duration(age)*time.Minute))
	}
	up("00000000-0000-4000-8000-0000000000ab", nil, apigen.AgentRunStateQueued.String(), improvement, 1)
	b.change(t, "00000000-0000-4000-8000-0000000000ab", func(a *store.AgentWorktree) { a.QueuedAt = ptr(now.Add(-time.Minute)) })
	up("00000000-0000-4000-8000-0000000000ac", &provisioning, apigen.AgentRunStateRunning.String(), epic, 2)
	b.change(t, "00000000-0000-4000-8000-0000000000ac", func(a *store.AgentWorktree) { a.PlacedAt = ptr(now.Add(-110 * time.Second)) })
	up("00000000-0000-4000-8000-0000000000ad", &running, apigen.AgentRunStateRunning.String(), bugTicket, 3)
	b.change(t, "00000000-0000-4000-8000-0000000000ad", func(a *store.AgentWorktree) { a.PlacedAt = ptr(now.Add(-170 * time.Second)) })
	for i, id := range []string{"00000000-0000-4000-8000-0000000000ae", "00000000-0000-4000-8000-0000000000af"} {
		age := 4 + i
		it := feature
		if i == 1 {
			it = task
		}
		up(id, &running, apigen.AgentRunStateRunning.String(), it, age)
		b.change(t, id, func(a *store.AgentWorktree) {
			placed := now.Add(-(time.Duration(age)*time.Minute - 10*time.Second))
			a.PlacedAt, a.StartedAt, a.StartedWorkspaceID = &placed, ptr(placed.Add(5*time.Second)), &running
		})
	}
	// The daemon is connected; its two reports are frames through it.
	b.daemon.connect(running)
	frames := b.agents.Listener()
	for id, st := range map[string][2]string{"00000000-0000-4000-8000-0000000000ae": {"IDLE", "Stop"},
		"00000000-0000-4000-8000-0000000000af": {"BUSY", "UserPromptSubmit"}} {
		frames.DaemonFrame(running, daemonproto.AgentActivity{CommandID: ptr("contract-command-" + id[len(id)-2:]),
			State: ptr(st[0]), HookEvent: ptr(st[1]), At: time.Now().UnixMilli(), AgentID: ptr(id), BackgroundWork: ptr(false)})
	}
}

// --- the reads -----------------------------------------------------------------------------------

// row is a workspace row with the given columns.
type row struct {
	repo, label, status, runtime string
	preamble, result             *string
	resolved                     bool
}

func (b *backend) row(t testing.TB, r row) int64 {
	t.Helper()
	w, err := b.q.InsertSlot(context.Background(), store.InsertSlotParams{RepositoryID: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	var resolved *time.Time
	if r.resolved {
		resolved = ptr(time.Now())
	}
	if r.runtime == "" {
		r.runtime = apigen.WorkspaceRuntimeStatusStopped.String()
	}
	b.exec(t, `update workspace set workspace_id = $1, status = $2, runtime_status = $3, preamble = $4, result = $5,
		resolved_at = $6 where id = $7`, r.label, r.status, r.runtime, r.preamble, r.result, resolved, w.ID)
	b.rowIDs = append(b.rowIDs, w.ID)
	return w.ID
}

// readAgent is an agent of a work item placed in a workspace row, in a state: ACTIVE, OBSOLETE
// (obsolete_at set) or REMOVED (removed_at set).
type readAgent struct {
	id, workID, entity, branch, state, entityStatus string
	workspace                                       int64
	created                                         time.Time
}

func (b *backend) readAgent(t testing.TB, a readAgent) {
	t.Helper()
	if a.id == "" {
		a.id = uuid.NewString()
	}
	if a.created.IsZero() {
		a.created = time.Now()
	}
	var status *string
	if a.entityStatus != "" {
		status = &a.entityStatus
	}
	if _, err := b.q.InsertAgent(context.Background(), store.InsertAgentParams{ID: uuid.MustParse(a.id), RepositoryID: wrapperRepo,
		WorkID: &a.workID, EntityID: &a.entity, WrapperBranch: &a.branch, Harness: apigen.AgentHarnessClaude.String(), EntityStatus: status,
		CreatedAt: a.created}); err != nil {
		t.Fatal(err)
	}
	var ws *int64
	if a.workspace != 0 {
		ws = &a.workspace
	}
	b.exec(t, `update agent_worktree set workspace_id = $1, state = $2::varchar,
		obsolete_at = case when $2::varchar = 'OBSOLETE' then now() end,
		removed_at = case when $2::varchar = 'REMOVED' then now() end where id = $3`, ws, a.state, a.id)
}

// boundToWorkItems is the Java state as agents: the bug ticket abandoned, integrated and open,
// and an open epic, feature and task.
func boundToWorkItems(t testing.TB, b *backend) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bugBranch := "ticket/invoice-totals-are-off-by-one-cent"
	for i, w := range []struct{ workID, entity, branch, state, runtime string }{
		{bugTicket.id, bugTicket.qualified, bugBranch, apigen.AgentStateRemoved.String(), apigen.WorkspaceRuntimeStatusStopped.String()},
		{bugTicket.id, bugTicket.qualified, bugBranch, apigen.AgentStateObsolete.String(), apigen.WorkspaceRuntimeStatusStopped.String()},
		{epic.id, epic.qualified, "epic/export-invoices-for-the-accountants", apigen.AgentStateActive.String(), apigen.WorkspaceRuntimeStatusRunning.String()},
		{feature.id, feature.qualified, "feature/pdf-export", apigen.AgentStateActive.String(), apigen.WorkspaceRuntimeStatusStopped.String()},
		{task.id, task.qualified, "task/download-button-on-the-invoice-list", apigen.AgentStateActive.String(), apigen.WorkspaceRuntimeStatusRunning.String()},
		{bugTicket.id, bugTicket.qualified, bugBranch, apigen.AgentStateActive.String(), apigen.WorkspaceRuntimeStatusRunning.String()},
	} {
		label := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(w.branch, "-")
		id := b.row(t, row{repo: wrapperRepo, label: label, status: apigen.WorkspaceStatusActive.String(), runtime: w.runtime})
		b.readAgent(t, readAgent{workID: w.workID, entity: w.entity, branch: w.branch, state: w.state, workspace: id,
			created: base.Add(time.Duration(i) * time.Minute)})
	}
	// A hand-made workspace bound to nothing: in no list.
	b.row(t, row{repo: wrapperRepo, label: "hand-made", status: apigen.WorkspaceStatusActive.String()})
}

// --- the waits -----------------------------------------------------------------------------------

// waitingAgent is the agent of the wait states: ACTIVE, its credential's subject the contract
// caller.
func (b *backend) waitingAgent(t testing.TB) {
	t.Helper()
	id := uuid.MustParse(agentActive)
	wid, br := "w-wait-access-"+id.String(), "ticket/w-wait-access"
	if _, err := b.q.InsertAgent(context.Background(), store.InsertAgentParams{ID: id, RepositoryID: wrapperRepo,
		WorkID: &wid, WrapperBranch: &br, Harness: apigen.AgentHarnessClaude.String(),
		CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", id, contractCaller)
}

// releaseRequestSelection is the JSON form of a wait on release request rr reaching FINALIZED.
func releaseRequestSelection(t testing.TB, rr string) string {
	t.Helper()
	id, _ := selection.NewCondition("releaseRequestId", selection.Exact, rr)
	st, _ := selection.NewCondition("state", selection.Exact, "FINALIZED")
	sel, err := selection.New("ReleaseRequestStateChanged", [][]selection.Condition{{id, st}})
	if err != nil {
		t.Fatal(err)
	}
	return sel.JSON()
}

// seedWait inserts an OPEN wait as the Java provider states do: two hours to run.
func (b *backend) seedWait(t testing.TB, p store.InsertWaitParams) {
	t.Helper()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	if p.ExpiresAt == nil {
		p.ExpiresAt = ptr(p.CreatedAt.Add(2 * time.Hour))
	}
	if _, err := b.q.InsertWait(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// projectAgentWait: the project agent's work item, and with open its wait on a release request.
func projectAgentWait(t testing.TB, b *backend, open bool) {
	b.work.add(waits.WorkItem{ID: projectWorkID, QualifiedID: projectWork, Archetype: "TICKET", ProjectID: projectAgentProject})
	if !open {
		return
	}
	sel := releaseRequestSelection(t, releaseRequestID)
	b.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(projectWaitID), ProjectAgentSubject: ptr(projectAgentSubject),
		ProjectSlug: ptr("qits"), WorkID: ptr(uuid.MustParse(projectWorkID)),
		WorkQualifiedID: ptr(projectWork), WaiterSubject: ptr(projectAgentSubject), Label: "release-request " + releaseRequestID,
		Selection: &sel, EventName: ptr("ReleaseRequestStateChanged"), SubjectKind: ptr(apigen.WaitSubjectKindReleaseRequest.String()),
		SubjectRef: ptr(releaseRequestID), TargetStates: ptr(`["FINALIZED"]`)})
}

// deliveredTo is the project agent's branch in one repository at step, by the request
// contract-qits-rr-7, and everywhere at that step.
func deliveredTo(step string) *waits.Branch {
	return &waits.Branch{Everywhere: step, Deliveries: []waits.Delivery{{Repository: "contract-qits", Step: step,
		QualifiedID: releaseRequestQualified, ChangedAt: ptr(time.Now().Add(-time.Minute))}}}
}

// requestIn: the waiting agent, and the release request in state.
func requestIn(t testing.TB, b *backend, state string) {
	b.waitingAgent(t)
	at := time.Now().Add(-time.Minute)
	if state == "REJECTED" {
		// AgentAttentionChanged says the time of day in its reason, which nothing freezes.
		at = subjectStateAt
	}
	b.lookups.add(apigen.WaitSubjectKindReleaseRequest.String(), releaseRequestQualified, waits.Resolved{
		SubjectQualifiedID: releaseRequestQualified, State: state, StateAt: &at})
}

func (b *backend) adhocWrapper() {
	b.life.Repos.Byid[adhocRepo] = lifecycle.RepositoryWithProject{ID: adhocRepo, Name: "contract-qits-contract-qits", ProjectID: projectID, ProjectSlug: "contract-qits", MainBranch: "main"}
}

// adhocAgent is contractPerson's ad-hoc agent fox in a workspace with a lease in state, or with none.
func (b *backend) adhocAgent(t testing.TB, runtime string, state lifecycle.LeaseState) int64 {
	t.Helper()
	ctx := context.Background()
	b.adhocWrapper()
	w, err := b.q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: adhocRepo, Leader: contractPerson})
	if err != nil {
		t.Fatal(err)
	}
	b.rowIDs = append(b.rowIDs, w.ID)
	b.exec(t, `update workspace set workspace_id = 'ws-contract', runtime_status = $2 where id = $1`, w.ID, runtime)
	if state != "" {
		b.exec(t, `update workspace set lease_id = $2, queued_at = now(), daemon_api_token = 'contract' where id = $1`, w.ID, leaseID)
		claimant := contractInstallation
		if state == lifecycle.StateQueued {
			claimant = ""
		}
		b.insertLease(t, w.ID, state, claimant)
	}
	now := time.Now()
	if _, err := b.q.InsertAdhocAgent(ctx, store.InsertAdhocAgentParams{ID: uuid.MustParse(agentActive), WorkspaceID: &w.ID,
		RepositoryID: adhocRepo, ProjectSlug: ptr("contract-qits"), AgentName: ptr("fox"),
		WrapperBranch: ptr("external/fox"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, PlacedAt: &now, Numbered: true, StartedBy: ptr("contract-caller")}); err != nil {
		t.Fatal(err)
	}
	return w.ID
}

// runningAdhocAgent is contractPerson's ad-hoc agent fox at work on their machine.
func runningAdhocAgent(t testing.TB, b *backend) {
	slot := b.adhocAgent(t, apigen.WorkspaceRuntimeStatusRunning.String(), lifecycle.StateRunning)
	b.exec(t, `update workspace set host = 'contract-laptop' where id = $1`, slot)
	b.exec(t, `update agent_worktree set session_name = '1/2 Ad hoc 1' where id = $1`, agentActive)
	b.change(t, agentActive, func(a *store.AgentWorktree) {
		a.CommandID, a.SessionID, a.StartedAt, a.StartedWorkspaceID = ptr("00000000-0000-4000-8000-000000000100"), ptr(sessionID), ptr(time.Now()), &slot
	})
	b.daemon.serve(slot)
	// Its daemon is the image's own (qits-4990).
	b.agents.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: slot, DaemonVersion: imageVersion})
}

// askedRemoval has its leader ask for the removal of the ad-hoc agent; kept is why it stayed, nil while it goes on.
func (b *backend) askedRemoval(t testing.TB, kept *string) {
	t.Helper()
	if err := b.q.SetAdhocRemoval(context.Background(), store.SetAdhocRemovalParams{ID: uuid.MustParse(agentActive),
		AskedAt: ptr(time.Now()), AskedBy: ptr(contractPerson), Prompt: ptr("Resolve it."), KeptBecause: kept}); err != nil {
		t.Fatal(err)
	}
}

func stoppedAdhocAgent(t testing.TB, b *backend) {
	b.adhocAgent(t, apigen.WorkspaceRuntimeStatusStopped.String(), "")
	b.change(t, agentActive, func(a *store.AgentWorktree) {
		a.RunState, a.SessionID = apigen.AgentRunStateStopped.String(), ptr(sessionID)
	})
}

// keptLease is contractPerson's ad-hoc workspace and its lease, in state and claimed by claimant, or
// by nobody.
func (b *backend) keptLease(t testing.TB, state lifecycle.LeaseState, claimant string) {
	t.Helper()
	slot := b.adhocAgent(t, apigen.WorkspaceRuntimeStatusStopped.String(), "")
	b.insertLease(t, slot, state, claimant)
	if state == lifecycle.StateEnded {
		return
	}
	runtime := map[lifecycle.LeaseState]string{lifecycle.StateQueued: "QUEUED", lifecycle.StateGranted: "PROVISIONING",
		lifecycle.StateRunning: "RUNNING", lifecycle.StateEnding: "STOPPED"}[state]
	b.exec(t, `update workspace set runtime_status = $2, lease_id = $3 where id = $1`, slot, runtime, leaseID)
}

// insertLease writes the lease of the ad-hoc workspace slot.
func (b *backend) insertLease(t testing.TB, slot int64, state lifecycle.LeaseState, claimant string) {
	t.Helper()
	b.exec(t, `insert into adhoc_lease (id, workspace_id, holder, state, spec, requested_at) values ($1, $2, $3, 'QUEUED', $4, now())`,
		leaseID, slot, contractPerson, `{"image": "registry.qits.example.test/qits/workspace:2026.101.120000",
			"env": {"QITS_TOKEN": "contract-token"}, "user": "1000:1000",
			"limits": {"memory": "6g", "memorySwap": "8g", "pidsLimit": 4096, "cpus": "2", "oomScoreAdj": 600}}`)
	if claimant != "" {
		b.exec(t, `update adhoc_lease set state = 'GRANTED', claimant = $2, host = 'contract-laptop', granted_at = now(), last_report_at = now()
			where id = $1`, leaseID, claimant)
	}
	switch state {
	case lifecycle.StateRunning:
		b.exec(t, `update adhoc_lease set state = 'RUNNING', started_at = now() where id = $1`, leaseID)
	case lifecycle.StateEnding:
		b.exec(t, `update adhoc_lease set state = 'ENDING', detail = 'Stopped by its leader.', ending_since = now() where id = $1`, leaseID)
	case lifecycle.StateEnded:
		b.exec(t, `update adhoc_lease set state = 'ENDED', detail = 'Stopped by its leader.', spec = null, ended_at = now() where id = $1`, leaseID)
	}
}
