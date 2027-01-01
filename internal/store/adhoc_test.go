package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func adhocAgent(workspace int64, project, name string, minute int) store.InsertAdhocAgentParams {
	return store.InsertAdhocAgentParams{ID: uuid.New(), WorkspaceID: &workspace, RepositoryID: "r1",
		ProjectSlug: &project, AgentName: &name, WrapperBranch: ptr("external/" + name), Harness: apigen.AgentHarnessClaude.String(),
		CreatedAt: at(minute), PlacedAt: ptr(at(minute))}
}

func TestAdhocWorkspaceQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "insert", err)
	if !w.Adhoc || *w.Leader != "alice" || w.Standing || w.Host != nil || w.DaemonApiToken != nil || w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("slot %+v", w)
	}
	plain, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert plain", err)
	adhoc, err := q.ListActiveAdhocWorkspaceIDs(ctx)
	must(t, "list", err)
	sameIDs(t, "ad-hoc", adhoc, w.ID)

	must(t, "host", errOf(q.SetWorkspaceHost(ctx, store.SetWorkspaceHostParams{ID: w.ID, Host: "laptop"})))
	n, err := q.SetWorkspaceDaemonAPIToken(ctx, store.SetWorkspaceDaemonAPITokenParams{ID: w.ID, Token: "own"})
	if err != nil || n != 1 {
		t.Fatalf("token: %d %v", n, err)
	}
	got, err := q.GetWorkspace(ctx, w.ID)
	if err != nil || *got.DaemonApiToken != "own" || got.Host != nil {
		t.Fatalf("a new secret forgets the last machine: %+v %v", got, err)
	}

	for _, row := range []store.Workspace{got, plain} {
		row.LeaseID, row.RuntimeStatus, row.QueuedAt = ptr(uuid.New()), apigen.WorkspaceRuntimeStatusQueued.String(), ptr(at(1))
		must(t, "queue", errOf(q.UpdateWorkspace(ctx, fullUpdate(row))))
	}
	if n, err := q.SetWorkspaceDaemonAPIToken(ctx, store.SetWorkspaceDaemonAPITokenParams{ID: w.ID, Token: "other"}); err != nil || n != 0 {
		t.Fatalf("a live lease's secret changed: %d %v", n, err)
	}
}

func errOf[T any](_ T, err error) error { return err }

func TestAdhocWorkspaceChecks(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	w, err := store.New(pool).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "insert", err)
	for _, set := range []string{"adhoc = true", "leader = 'alice'", "daemon_api_token = 'x'"} {
		_, err := pool.Exec(ctx, "update workspace set "+set+" where id = $1", w.ID)
		refused(t, set, err, "23514", "ck_workspace_adhoc")
	}
}

// Only an ad-hoc workspace and agent can be an admin's, and an update of the row leaves it.
func TestAdminAgentRows(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice", AdminAgents: true})
	must(t, "slot", err)
	in := adhocAgent(w.ID, "p1", "fox", 1)
	in.AdminAgent = true
	fox, err := q.InsertAdhocAgent(ctx, in)
	must(t, "fox", err)
	owl, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "owl", 2))
	must(t, "owl", err)
	if !w.AdminAgents || !fox.AdminAgent || owl.AdminAgent {
		t.Fatalf("inserted %v %v %v", w.AdminAgents, fox.AdminAgent, owl.AdminAgent)
	}
	owl.AdminAgent, fox.AdminAgent = true, false
	save(t, q, owl)
	save(t, q, fox)
	owl, err = q.GetAgent(ctx, owl.ID)
	must(t, "owl", err)
	fox, err = q.GetAgent(ctx, fox.ID)
	must(t, "fox", err)
	if owl.AdminAgent || !fox.AdminAgent {
		t.Fatalf("an update changed it: owl %v, fox %v", owl.AdminAgent, fox.AdminAgent)
	}
	plain, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "r1"})
	must(t, "plain", err)
	if plain.AdminAgents {
		t.Fatal("a plain workspace is for admin agents")
	}
	_, err = pool.Exec(ctx, "update workspace set admin_agents = true where id = $1", plain.ID)
	refused(t, "a workspace on a node", err, "23514", "ck_workspace_admin_agents")
	_, err = pool.Exec(ctx, `insert into agent_worktree (id, repository_id, kind, work_id, wrapper_branch, harness, state, run_state, created_at, admin_agent)
		values ($1, 'r1', 'WORK', 'w', 'ticket/w', 'CLAUDE', 'ACTIVE', 'QUEUED', now(), true)`, uuid.New())
	refused(t, "a work agent", err, "23514", "ck_agent_worktree_admin_agent")
}

func TestAdhocAgentQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	mine, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "slot", err)
	theirs, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "bob"})
	must(t, "slot", err)
	in := adhocAgent(mine.ID, "p1", "fox", 1)
	in.EntityID, in.TicketID = ptr("qits-1"), ptr("t-1")
	fox, err := q.InsertAdhocAgent(ctx, in)
	must(t, "fox", err)
	if fox.Kind != apigen.AgentKindAdhoc.String() || fox.State != apigen.AgentStateActive.String() || fox.RunState != apigen.AgentRunStateRunning.String() || fox.WorkID != nil ||
		*fox.TicketID != "t-1" || *fox.EntityID != "qits-1" {
		t.Fatalf("fox %+v", fox)
	}
	owl, err := q.InsertAdhocAgent(ctx, adhocAgent(mine.ID, "p1", "owl", 2))
	must(t, "owl", err)
	// One name, two projects.
	in = adhocAgent(theirs.ID, "p2", "fox", 3)
	other, err := q.InsertAdhocAgent(ctx, in)
	must(t, "other fox", err)
	// The name counts in any case, and beside the standing agents.
	_, err = q.InsertAdhocAgent(ctx, adhocAgent(theirs.ID, "p1", "Fox", 4))
	refused(t, "a taken name", err, "23505", "uq_agent_worktree_active_slug_name")
	_, err = q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: ptr("p1"), AgentName: ptr("fox"), Surface: ptr("project.agent"), Harness: apigen.AgentHarnessClaude.String(), CreatedAt: at(5), QueuedAt: ptr(at(5))})
	refused(t, "a standing agent of that name", err, "23505", "uq_agent_worktree_active_slug_name")

	all, err := q.ListActiveAdhocAgents(ctx)
	must(t, "active", err)
	sameAgents(t, "active", all, fox, owl, other)
	own, err := q.ListLiveAdhocAgentsByLeader(ctx, "alice")
	must(t, "alice's", err)
	sameAgents(t, "alice's, newest first", own, owl, fox)
	named, err := q.ListActiveNamedAgentsByProject(ctx, "p1")
	must(t, "named", err)
	if len(named) != 2 {
		t.Fatalf("named %v", agentIDs(named))
	}
	owl.State = apigen.AgentStateRemoved.String()
	save(t, q, owl)
	if own, _ = q.ListLiveAdhocAgentsByLeader(ctx, "alice"); len(own) != 1 {
		t.Fatalf("a removed agent is listed: %v", agentIDs(own))
	}
	bad := adhocAgent(mine.ID, "p1", "crane", 6)
	bad.WrapperBranch = nil
	_, err = q.InsertAdhocAgent(ctx, bad)
	refused(t, "no branch", err, "23514", "ck_agent_worktree_work_fields")
}

func TestAgentSessionNameQueries(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "slot", err)
	fox, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "fox", 1))
	must(t, "fox", err)
	owl, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "owl", 2))
	must(t, "owl", err)
	must(t, "name", q.SetAgentSessionName(ctx, store.SetAgentSessionNameParams{ID: fox.ID, SessionName: "fox 1/2"}))
	save(t, q, fox) // a row read before does not take the name back
	if got, err := q.GetAgent(ctx, fox.ID); err != nil || got.SessionName == nil || *got.SessionName != "fox 1/2" {
		t.Fatalf("%+v %v", got.SessionName, err)
	}
	if got, err := q.GetAgent(ctx, owl.ID); err != nil || got.SessionName != nil {
		t.Fatalf("owl %v %v", got.SessionName, err)
	}

	for _, a := range []uuid.UUID{fox.ID, owl.ID} {
		c, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: a, EntityID: ptr("e1"),
			QualifiedID: "qits-1", Archetype: "TICKET", Title: "x", ClaimedAt: at(3)})
		must(t, "claim", err)
		must(t, "release", errOf(q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{ID: c.ID, ReleasedAt: ptr(at(4))})))
		if a == fox.ID { // held twice, listed once
			must(t, "claim again", errOf(q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: a, EntityID: ptr("e1"),
				QualifiedID: "qits-1", Archetype: "TICKET", Title: "x", ClaimedAt: at(5)})))
		}
	}
	owl.State = apigen.AgentStateRemoved.String()
	save(t, q, owl)
	for entity, want := range map[string]int{"e1": 1, "e2": 0} {
		if ids, err := q.ListAgentIDsNamedForClaimedEntity(ctx, store.ListAgentIDsNamedForClaimedEntityParams{EntityID: entity}); err != nil || len(ids) != want || (want == 1 && ids[0] != fox.ID) {
			t.Fatalf("%s: %v %v", entity, ids, err)
		}
	}
}

func TestWorkAgentsAndAllTheirClaims(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertAdhocSlot(ctx, store.InsertAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "slot", err)
	fox, err := q.InsertAdhocAgent(ctx, adhocAgent(w.ID, "p1", "fox", 1))
	must(t, "fox", err)
	one, two, gone := newAgent(t, q, "1", 1), newAgent(t, q, "2", 2), newAgent(t, q, "3", 3)
	gone.State = apigen.AgentStateRemoved.String()
	save(t, q, gone)
	work, err := q.ListActiveWorkAgents(ctx)
	must(t, "work agents", err)
	sameAgents(t, "work agents", work, one, two)

	claim := func(agent uuid.UUID, qid string, minute int) uuid.UUID {
		c, err := q.InsertStandingClaim(ctx, store.InsertStandingClaimParams{ID: uuid.New(), AgentID: agent, EntityID: ptr("e-" + qid),
			QualifiedID: qid, Archetype: "TICKET", Title: "x", ClaimedAt: at(minute)})
		must(t, "claim", err)
		return c.ID
	}
	first, second := claim(one.ID, "qits-1", 3), claim(one.ID, "nodes-2", 4)
	claim(fox.ID, "qits-9", 3)
	must(t, "release", errOf(q.ReleaseStandingClaim(ctx, store.ReleaseStandingClaimParams{ID: first, ReleasedAt: ptr(at(5))})))
	if got, err := q.ListStandingClaimsByAgent(ctx, one.ID); err != nil || len(got) != 2 || got[0].ID != first || got[1].ID != second {
		t.Fatalf("claims %+v %v", got, err)
	}
}

func TestInsertNodeAdhocSlot(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	w, err := q.InsertNodeAdhocSlot(ctx, store.InsertNodeAdhocSlotParams{RepositoryID: "r1", Leader: "alice"})
	must(t, "insert node adhoc", err)
	if !w.Adhoc || w.Home == nil || *w.Home != apigen.WorkspaceHomeNodes.String() || w.AdminAgents ||
		w.Leader == nil || *w.Leader != "alice" || w.Standing || w.Host != nil || w.DaemonApiToken != nil ||
		w.RuntimeStatus != apigen.WorkspaceRuntimeStatusStopped.String() {
		t.Fatalf("node adhoc slot: %+v", w)
	}
	adhoc, err := q.ListActiveAdhocWorkspaceIDs(ctx)
	must(t, "list", err)
	sameIDs(t, "ad-hoc", adhoc, w.ID)
}
