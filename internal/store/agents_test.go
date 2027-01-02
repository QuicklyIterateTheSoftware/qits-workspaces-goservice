package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// newAgent inserts an ACTIVE, QUEUED agent of work item work, created at minute.
func newAgent(t *testing.T, q *store.Queries, work string, minute int) store.AgentWorktree {
	t.Helper()
	a, err := q.InsertAgent(context.Background(), store.InsertAgentParams{
		ID: uuid.New(), RepositoryID: "wrapper", WorkID: ptr(work), EntityID: ptr("qits-" + work),
		WrapperBranch: ptr("ticket/" + work), Harness: apigen.AgentHarnessClaude.String(), PendingText: ptr("go"),
		CreatedAt: at(minute), QueuedAt: ptr(at(minute)),
	})
	must(t, "insert agent "+work, err)
	return a
}

// agentUpdate is the update that writes a back as it is.
func agentUpdate(a store.AgentWorktree) store.UpdateAgentParams {
	return store.UpdateAgentParams{
		ID: a.ID, WorkspaceID: a.WorkspaceID, WorkID: a.WorkID,
		EntityID: a.EntityID, TicketID: a.TicketID, EpicID: a.EpicID, WrapperBranch: a.WrapperBranch,
		Harness: a.Harness, State: a.State, RunState: a.RunState, SessionID: a.SessionID,
		CommandID: a.CommandID, EntityTitle: a.EntityTitle, EntityStatus: a.EntityStatus,
		EntityBlocked: a.EntityBlocked, BlockSource: a.BlockSource, BlockAuthor: a.BlockAuthor,
		PendingText: a.PendingText, PendingCompact: a.PendingCompact, SaidID: a.SaidID, SaidText: a.SaidText,
		SaidAt: a.SaidAt, SaidFirstAt: a.SaidFirstAt, SaidTries: a.SaidTries, SaidHeldReason: a.SaidHeldReason,
		CommissionedTokenID: a.CommissionedTokenID, CommissionedTokenSubject: a.CommissionedTokenSubject,
		CommissionedToken: a.CommissionedToken, GitRefs: a.GitRefs, WaitingSince: a.WaitingSince,
		LastActivityAt: a.LastActivityAt, CleanupPromptedAt: a.CleanupPromptedAt,
		ObsoleteAt: a.ObsoleteAt, BranchConsumedAt: a.BranchConsumedAt,
		ConsumedVersion: a.ConsumedVersion, ConsumedCommit: a.ConsumedCommit,
		StartRefusal: a.StartRefusal, StartRefusedAt: a.StartRefusedAt,
		StartedWorkspaceID: a.StartedWorkspaceID, NudgedAt: a.NudgedAt, NudgeCount: a.NudgeCount,
		BlockedAt: a.BlockedAt, DeskAskedAt: a.DeskAskedAt, AttentionCode: a.AttentionCode,
		AttentionReason: a.AttentionReason, AttentionSince: a.AttentionSince,
		AttentionWaitID: a.AttentionWaitID, PlacedAt: a.PlacedAt, StartedAt: a.StartedAt,
		QueuedAt: a.QueuedAt, ProvisionFailures: a.ProvisionFailures,
		ProvisionFailureCause: a.ProvisionFailureCause, ProvisionFailureSlots: a.ProvisionFailureSlots,
		RemovedAt: a.RemovedAt, Surface: a.Surface, Description: a.Description,
	}
}

func save(t *testing.T, q *store.Queries, a store.AgentWorktree) {
	t.Helper()
	if n, err := q.UpdateAgent(context.Background(), agentUpdate(a)); err != nil || n != 1 {
		wid := ""
		if a.WorkID != nil {
			wid = *a.WorkID
		}
		t.Fatalf("update agent %s: %d %v", wid, n, err)
	}
}

func agentIDs(as []store.AgentWorktree) []uuid.UUID {
	out := make([]uuid.UUID, len(as))
	for i, a := range as {
		out[i] = a.ID
	}
	return out
}

func sameAgents(t *testing.T, what string, got []store.AgentWorktree, want ...store.AgentWorktree) {
	t.Helper()
	if fmt.Sprint(agentIDs(got)) != fmt.Sprint(agentIDs(want)) {
		t.Fatalf("%s: %v, want %v", what, agentIDs(got), agentIDs(want))
	}
}

// An agent row reads back as written, and every finder answers the rows Java's would.
func TestAgentQueriesReadWhatTheyWrite(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	slot, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "wrapper"})
	must(t, "slot", err)

	queued := newAgent(t, q, "w1", 1)
	if queued.State != apigen.AgentStateActive.String() || queued.RunState != apigen.AgentRunStateQueued.String() || queued.NudgeCount != 0 ||
		queued.PendingCompact || queued.ProvisionFailures != 0 || *queued.PendingText != "go" {
		t.Fatalf("a new agent: %+v", queued)
	}
	running := newAgent(t, q, "w2", 2)
	running.WorkspaceID, running.RunState = &slot.ID, apigen.AgentRunStateRunning.String()
	running.CommandID, running.SessionID = ptr("cmd-2"), ptr("session-2")
	running.CommissionedTokenID, running.CommissionedTokenSubject = ptr("tok-2"), ptr("tok-agent-2")
	running.EntityStatus = ptr("Implementing")
	running.AttentionCode, running.AttentionReason = ptr("IDLE"), ptr("quiet")
	running.ProvisionFailures, running.ProvisionFailureSlots = 2, ptr("1,2")
	said := uuid.New()
	running.SaidID, running.SaidText, running.SaidTries = &said, ptr("go"), 2
	running.SaidFirstAt, running.SaidAt, running.SaidHeldReason = ptr(at(4)), ptr(at(5)), ptr("DIALOG")
	save(t, q, running)
	obsolete := newAgent(t, q, "w2-old", 0)
	obsolete.WorkID, obsolete.State, obsolete.ObsoleteAt = ptr("w2"), apigen.AgentStateObsolete.String(), ptr(at(9))
	obsolete.WorkspaceID, obsolete.RunState = &slot.ID, apigen.AgentRunStateRunning.String()
	obsolete.StartedWorkspaceID = &slot.ID
	obsolete.CommandID = ptr("cmd-old")
	obsolete.EntityStatus = ptr("VERIFIED")
	obsolete.BranchConsumedAt = ptr(at(8))
	save(t, q, obsolete)
	removed := newAgent(t, q, "w2-gone", 3)
	removed.WorkID, removed.State, removed.RemovedAt = ptr("w2"), apigen.AgentStateRemoved.String(), ptr(at(10))
	removed.WorkspaceID, removed.RunState = &slot.ID, apigen.AgentRunStateStopped.String()
	removed.CommissionedTokenID, removed.CommissionedTokenSubject = ptr("tok-gone"), ptr("tok-agent-gone")
	save(t, q, removed)

	got, err := q.GetAgent(ctx, running.ID)
	must(t, "get", err)
	if *got.WorkspaceID != slot.ID || got.RunState != apigen.AgentRunStateRunning.String() || *got.CommandID != "cmd-2" ||
		got.ProvisionFailures != 2 || *got.ProvisionFailureSlots != "1,2" || *got.AttentionCode != "IDLE" {
		t.Fatalf("after the update: %+v", got)
	}
	if *got.SaidID != said || *got.SaidText != "go" || got.SaidTries != 2 || !got.SaidFirstAt.Equal(at(4)) || !got.SaidAt.Equal(at(5)) ||
		*got.SaidHeldReason != "DIALOG" {
		t.Fatalf("the message after the update: %+v", got)
	}
	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	if locked, err := q.WithTx(tx).LockAgent(ctx, running.ID); err != nil || locked.ID != running.ID {
		t.Fatalf("lock: %v %v", locked.ID, err)
	}
	must(t, "rollback", tx.Rollback(ctx))
	if _, err := q.GetAgent(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown agent: %v", err)
	}

	if a, err := q.FindActiveAgentByWork(ctx, store.FindActiveAgentByWorkParams{WorkID: "w2"}); err != nil || a.ID != running.ID {
		t.Fatalf("active by work: %v %v", a.ID, err)
	}
	live, err := q.ListLiveAgentsByWork(ctx, store.ListLiveAgentsByWorkParams{WorkID: "w2"})
	must(t, "live by work", err)
	sameAgents(t, "live by work, ACTIVE first", live, running, obsolete)
	gone, err := q.ListRemovedAgentsByWork(ctx, store.ListRemovedAgentsByWorkParams{WorkID: "w2"})
	must(t, "removed by work", err)
	sameAgents(t, "removed by work", gone, removed)
	byWorks, err := q.ListAgentsByWorks(ctx, store.ListAgentsByWorksParams{BareWorkIds: []string{"w1", "w2"}})
	must(t, "by works", err)
	sameAgents(t, "by works, newest first", byWorks, removed, running, queued, obsolete)
	inSlot, err := q.ListAgentsByWorkspace(ctx, slot.ID)
	must(t, "by workspace", err)
	sameAgents(t, "by workspace", inSlot, obsolete, running, removed)
	liveInSlot, err := q.ListLiveAgentsByWorkspace(ctx, slot.ID)
	must(t, "live by workspace", err)
	sameAgents(t, "live by workspace", liveInSlot, obsolete, running)
	if a, err := q.FindAgentByCommandInWorkspace(ctx, store.FindAgentByCommandInWorkspaceParams{CommandID: "cmd-old", WorkspaceID: slot.ID}); err != nil || a.ID != obsolete.ID {
		t.Fatalf("by command: %v %v", a.ID, err)
	}
	if _, err := q.FindAgentByCommandInWorkspace(ctx, store.FindAgentByCommandInWorkspaceParams{CommandID: "cmd-2", WorkspaceID: slot.ID + 1}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a command in another workspace: %v", err)
	}
	for subject, want := range map[string]bool{"tok-agent-2": true, "tok-agent-gone": false, "nobody": false} {
		if on, err := q.ExistsLiveAgentWithTokenSubject(ctx, store.ExistsLiveAgentWithTokenSubjectParams{WorkspaceID: slot.ID, Subject: subject}); err != nil || on != want {
			t.Fatalf("token subject %s: %v %v", subject, on, err)
		}
	}
	if a, err := q.FindActiveAgentByTokenSubject(ctx, "tok-agent-2"); err != nil || a.ID != running.ID {
		t.Fatalf("active by token subject: %v %v", a.ID, err)
	}
	for _, subject := range []string{"tok-agent-gone", "nobody"} {
		if _, err := q.FindActiveAgentByTokenSubject(ctx, subject); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("no ACTIVE agent holds %s: %v", subject, err)
		}
	}
	queuedList, err := q.ListQueuedAgents(ctx)
	must(t, "queued", err)
	sameAgents(t, "queued", queuedList, queued)
	placed, err := q.ListPlacedLiveAgents(ctx)
	must(t, "placed live", err)
	sameAgents(t, "placed live", placed, obsolete, running)
	obsoleteList, err := q.ListObsoleteAgents(ctx)
	must(t, "obsolete", err)
	sameAgents(t, "obsolete", obsoleteList, obsolete)
	onBranch, err := q.ListActiveAgentsByWrapperBranch(ctx, store.ListActiveAgentsByWrapperBranchParams{RepositoryID: "wrapper", Branch: "ticket/w2"})
	must(t, "by wrapper branch", err)
	sameAgents(t, "by wrapper branch", onBranch, running)
	byStatus, err := q.ListActiveAgentsByEntityStatus(ctx, "implementing")
	must(t, "by status", err)
	sameAgents(t, "by status, any case", byStatus, running)
	unconsumed, err := q.ListActiveUnconsumedAgentsByEntityStatuses(ctx, []string{"IMPLEMENTING", "VERIFIED"})
	must(t, "unconsumed", err)
	sameAgents(t, "unconsumed", unconsumed, running)
	running.BranchConsumedAt = ptr(at(11))
	save(t, q, running)
	consumed, err := q.ListActiveConsumedAgentsByEntityStatuses(ctx, []string{"IMPLEMENTING"})
	must(t, "consumed", err)
	sameAgents(t, "consumed", consumed, running)
	attention, err := q.ListAttentionCandidates(ctx)
	must(t, "attention", err)
	sameAgents(t, "attention", attention, queued, running)

	search, err := q.SearchAgents(ctx, store.SearchAgentsParams{})
	must(t, "search all", err)
	sameAgents(t, "search all", search, removed, running, queued, obsolete)
	search, err = q.SearchAgents(ctx, store.SearchAgentsParams{ByWork: true, WorkID: "w2", WorkspaceID: &slot.ID, State: ptr(apigen.AgentStateActive.String())})
	must(t, "search", err)
	sameAgents(t, "search", search, running)
	byRef, err := q.ListPlacedAgentsByWorkRef(ctx, store.ListPlacedAgentsByWorkRefParams{WorkID: "qits-w1"})
	must(t, "by ref", err)
	sameAgents(t, "an unplaced agent by ref", byRef)
	byRef, err = q.ListPlacedAgentsByWorkRef(ctx, store.ListPlacedAgentsByWorkRefParams{WorkID: "w2"})
	must(t, "by ref", err)
	sameAgents(t, "by ref", byRef, removed, running, obsolete)
	tokens, err := q.LiveAgentTokenIDs(ctx)
	if err != nil || fmt.Sprint(tokens) != "[tok-2]" {
		t.Fatalf("live tokens: %v %v", tokens, err)
	}
}

// The agent checks and keys refuse what the Java ones refuse.
func TestAgentChecks(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w1", 1)

	_, err := q.InsertAgent(ctx, store.InsertAgentParams{ID: uuid.New(), RepositoryID: "wrapper",
		WorkID: ptr("w1"), WrapperBranch: ptr("b"), Harness: apigen.AgentHarnessAgy.String(), CreatedAt: at(2)})
	refused(t, "a second ACTIVE agent of a work item", err, uniqueViolation, "uq_agent_worktree_active_work")
	_, err = q.InsertAgent(ctx, store.InsertAgentParams{ID: uuid.New(), RepositoryID: "wrapper",
		WorkID: ptr("w-agy"), WrapperBranch: ptr("b-agy"), Harness: apigen.AgentHarnessAgy.String(), CreatedAt: at(2)})
	must(t, "an AGY agent", err)
	_, err = q.InsertAgent(ctx, store.InsertAgentParams{ID: uuid.New(), RepositoryID: "wrapper",
		WorkID: ptr("w9"), WrapperBranch: ptr("b"), Harness: "CODEX", CreatedAt: at(2)})
	refused(t, "an unknown harness", err, checkViolation, "ck_agent_worktree_harness")

	bad := a
	bad.State = "LOST"
	_, err = q.UpdateAgent(ctx, agentUpdate(bad))
	refused(t, "an unknown state", err, checkViolation, "ck_agent_worktree_state")
	slot, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "wrapper"})
	must(t, "slot", err)
	bad = a
	bad.RunState, bad.WorkspaceID = "PAUSED", &slot.ID
	_, err = q.UpdateAgent(ctx, agentUpdate(bad))
	refused(t, "an unknown run state", err, checkViolation, "ck_agent_worktree_run_state")
	bad = a
	bad.RunState, bad.WorkspaceID = "YIELDED", &slot.ID
	_, err = q.UpdateAgent(ctx, agentUpdate(bad))
	refused(t, "the retired YIELDED run state (qits-4237)", err, checkViolation, "ck_agent_worktree_run_state")
	bad = a
	bad.RunState = apigen.AgentRunStateRunning.String()
	_, err = q.UpdateAgent(ctx, agentUpdate(bad))
	refused(t, "RUNNING with no slot", err, checkViolation, "ck_agent_worktree_placed")
	bad = a
	bad.RunState = apigen.AgentRunStateStopped.String()
	if _, err := q.UpdateAgent(ctx, agentUpdate(bad)); err != nil {
		t.Fatalf("a STOPPED agent needs no slot: %v", err)
	}
	bad.WorkspaceID = ptr(int64(424242))
	_, err = q.UpdateAgent(ctx, agentUpdate(bad))
	refused(t, "a missing slot", err, fkViolation, "fk_agent_worktree_workspace")

	// An OBSOLETE agent frees its work item for a new ACTIVE one.
	a.State = apigen.AgentStateObsolete.String()
	save(t, q, a)
	newAgent(t, q, "w1", 3)
}

// A push is recorded once per branch; a later push moves its sha.
func TestAgentBranches(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	a, b := newAgent(t, q, "w1", 1), newAgent(t, q, "w2", 2)
	push := func(agent store.AgentWorktree, repo, branch, sha string, minute int) {
		t.Helper()
		must(t, "push", q.UpsertAgentBranch(ctx, store.UpsertAgentBranchParams{
			AgentID: agent.ID, RepositoryID: repo, Branch: branch, Sha: ptr(sha), PushedAt: at(minute)}))
	}
	push(a, "r1", "ticket/w1", "s1", 1)
	push(a, "r2", "ticket/w1", "s2", 2)
	push(b, "r1", "ticket/w1", "s3", 3)
	push(a, "r1", "ticket/w1", "s4", 4)

	branches, err := q.ListAgentBranches(ctx, a.ID)
	must(t, "branches", err)
	if len(branches) != 2 || branches[0].Repository().Key() != "r2" || *branches[1].Sha != "s4" || !branches[1].PushedAt.Equal(at(4)) {
		t.Fatalf("branches of a, oldest push first: %+v", branches)
	}
	both, err := q.ListAgentBranchesOfAgents(ctx, []uuid.UUID{a.ID, b.ID})
	if err != nil || len(both) != 3 {
		t.Fatalf("branches of both: %+v %v", both, err)
	}
	on, err := q.AgentsOnBranch(ctx, store.AgentsOnBranchParams{RepositoryID: "r1", Branch: "ticket/w1"})
	if err != nil || fmt.Sprint(on) != fmt.Sprint([]uuid.UUID{b.ID, a.ID}) {
		t.Fatalf("agents on the branch: %v %v", on, err)
	}
	err = q.UpsertAgentBranch(ctx, store.UpsertAgentBranchParams{AgentID: uuid.New(), RepositoryID: "r1", Branch: "x", PushedAt: at(5)})
	refused(t, "a push of a missing agent", err, fkViolation, "fk_agent_branch_agent")
	if _, err := pool.Exec(ctx, "delete from agent_worktree where id = $1", a.ID); err != nil {
		t.Fatal(err)
	}
	if branches, err := q.ListAgentBranches(ctx, a.ID); err != nil || len(branches) != 0 {
		t.Fatalf("the branches outlived their agent: %v %v", branches, err)
	}
}

// A session is asked to end, and ends, only while the agent has it, and a write of the whole row leaves both alone (V0044).
func TestTheEndOfASession(t *testing.T) {
	q, ctx := store.New(testkit.Database(t)), context.Background()
	slot, err := q.InsertSlot(ctx, store.InsertSlotParams{RepositoryID: "wrapper"})
	must(t, "slot", err)
	a, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "wrapper", ProjectSlug: ptr("qits"), AgentName: ptr("desk"),
		Surface: ptr("project.work"), TokenKind: ptr("desk-delivery"), TokenContext: ptr("p"), SessionID: ptr("s1"),
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateQueued.String(), CreatedAt: at(1), QueuedAt: ptr(at(1))})
	must(t, "insert", err)
	ask := func(session *string, want int64) {
		t.Helper()
		if n, err := q.AskEndSession(ctx, store.AskEndSessionParams{ID: a.ID, SessionID: session, AskedAt: ptr(at(5))}); err != nil || n != want {
			t.Fatalf("asked to end %v: %d %v", session, n, err)
		}
	}
	listed := func(want int) {
		t.Helper()
		if l, err := q.ListEndSessions(ctx); err != nil || len(l) != want {
			t.Fatalf("%d agents, want %d, %v", len(l), want, err)
		}
	}
	ask(nil, 0)
	ask(ptr("another"), 0)
	ask(ptr("s1"), 1)
	listed(1)
	ask(nil, 1)
	listed(0)
	ask(ptr("s1"), 1)

	a, err = q.LockAgent(ctx, a.ID)
	must(t, "read", err)
	a.RunState, a.QueuedAt = apigen.AgentRunStateRunning.String(), nil
	a.WorkspaceID, a.CommandID, a.StartedAt, a.WaitingSince, a.PendingText, a.CommissionedToken = &slot.ID, ptr("c"), ptr(at(2)), ptr(at(3)), ptr("a line"), ptr("tok")
	stale := a
	stale.EndSessionID, stale.EndSessionAskedAt = nil, nil
	save(t, q, stale)
	listed(1)

	if n, err := q.EndSession(ctx, store.EndSessionParams{ID: a.ID, SessionID: "another"}); err != nil || n != 0 {
		t.Fatalf("ended another session: %d %v", n, err)
	}
	if n, err := q.EndSession(ctx, store.EndSessionParams{ID: a.ID, SessionID: "s1"}); err != nil || n != 1 {
		t.Fatalf("end: %d %v", n, err)
	}
	listed(0)
	now, err := q.LockAgent(ctx, a.ID)
	must(t, "read", err)
	if now.SessionID != nil || now.CommandID != nil || now.StartedAt != nil || now.WaitingSince != nil || now.EndSessionID != nil || now.EndSessionAskedAt != nil ||
		now.EndedSessionID == nil || *now.EndedSessionID != "s1" || now.PendingText == nil || now.CommissionedToken == nil ||
		now.WorkspaceID == nil || now.RunState != a.RunState {
		t.Fatalf("after the end: %+v", now)
	}
	save(t, q, a) // a write from before it
	for session, want := range map[string]bool{"s1": true, "s2": false} {
		if got, err := q.IsSessionEnded(ctx, session); err != nil || got != want {
			t.Errorf("%s is ended: %v %v", session, got, err)
		}
	}

	other := newAgent(t, q, "w1", 1)
	if n, err := q.AskEndSession(ctx, store.AskEndSessionParams{ID: other.ID, SessionID: other.SessionID, AskedAt: ptr(at(5))}); err != nil || n != 0 {
		t.Fatalf("a ticket agent was asked: %d %v", n, err)
	}
}

// The next harness and a forced end (V0055): a request is done once, also of an agent without a session.
func TestAForcedEndIsAskedAndDoneOnce(t *testing.T) {
	ctx, q := context.Background(), store.New(testkit.Database(t))
	a, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "r1", ProjectSlug: ptr("qits"), AgentName: ptr("desk"),
		Surface: ptr("project.work"), TokenKind: ptr("desk-session"), TokenContext: ptr("p1"), Harness: "CLAUDE", RunState: apigen.AgentRunStateQueued.String(), CreatedAt: at(1)})
	must(t, "insert", err)
	ask := func(p store.AskEndSessionParams, want int64) store.AgentWorktree {
		t.Helper()
		p.ID = a.ID
		if n, err := q.AskEndSession(ctx, p); err != nil || n != want {
			t.Fatalf("%+v: %d %v", p, n, err)
		}
		now, err := q.GetAgent(ctx, a.ID)
		must(t, "read", err)
		return now
	}
	end := func(session string) store.AgentWorktree {
		t.Helper()
		if n, err := q.EndSession(ctx, store.EndSessionParams{ID: a.ID, SessionID: session}); err != nil || n != 1 {
			t.Fatalf("end: %d %v", n, err)
		}
		now, err := q.GetAgent(ctx, a.ID)
		must(t, "read", err)
		return now
	}
	agy := ptr("AGY")
	if now := ask(store.AskEndSessionParams{NextHarness: agy}, 1); now.Harness != "CLAUDE" || *now.NextHarness != "AGY" || now.EndSessionAskedAt != nil {
		t.Fatalf("the choice alone: %+v", now)
	}
	ask(store.AskEndSessionParams{NextHarness: agy}, 0)
	ask(store.AskEndSessionParams{NextHarness: agy, SessionID: ptr("s0"), AskedAt: ptr(at(5))}, 0) // not forced, and it has no session
	if now := ask(store.AskEndSessionParams{NextHarness: agy, AskedAt: ptr(at(5)), Force: true}, 1); now.EndSessionID != nil || !now.EndSessionAskedAt.Equal(at(5)) || !now.EndSessionForce {
		t.Fatalf("forced without a session: %+v", now)
	}
	if now := end(""); now.Harness != "AGY" || *now.EndedSessionID != "none" || !now.EndedSessionAskedAt.Equal(at(5)) || now.EndSessionAskedAt != nil || !now.EndSessionForce {
		t.Fatalf("ended without a session: %+v", now)
	}
	ask(store.AskEndSessionParams{NextHarness: agy, AskedAt: ptr(at(5)), Force: true}, 0) // done
	if now := ask(store.AskEndSessionParams{NextHarness: agy, AskedAt: ptr(at(6)), Force: true}, 1); !now.EndSessionAskedAt.Equal(at(6)) {
		t.Fatalf("a later one: %+v", now)
	}
	if n, err := q.WithdrawEndSession(ctx, store.WithdrawEndSessionParams{ID: a.ID, AskedAt: at(5)}); err != nil || n != 0 {
		t.Fatalf("an older request withdrew a newer one: %d %v", n, err)
	}
	if now := ask(store.AskEndSessionParams{}, 1); now.EndSessionAskedAt != nil || now.EndSessionForce || now.NextHarness != nil {
		t.Fatalf("withdrawn: %+v", now)
	}

	row, err := q.LockAgent(ctx, a.ID)
	must(t, "lock", err)
	row.SessionID = ptr("s1")
	save(t, q, row)
	must(t, "limit", q.SetAgentUsageLimit(ctx, store.SetAgentUsageLimitParams{ID: a.ID, Since: at(7), Command: ptr("c")}))
	ask(store.AskEndSessionParams{SessionID: ptr("s0"), AskedAt: ptr(at(8)), Force: true}, 0) // another one's
	if now := ask(store.AskEndSessionParams{AskedAt: ptr(at(8)), Force: true}, 1); *now.EndSessionID != "s1" {
		t.Fatalf("forced, naming none: %+v", now)
	}
	if now := ask(store.AskEndSessionParams{SessionID: ptr("s1"), AskedAt: ptr(at(9))}, 1); now.EndSessionForce {
		t.Fatalf("at rest after all: %+v", now)
	}
	if now := end("s1"); now.Harness != "AGY" || *now.EndedSessionID != "s1" || now.UsageLimitSince != nil || now.UsageLimitCommand != nil || !now.UsageLimitOver.Equal(at(7)) {
		t.Fatalf("ended: %+v", now)
	}
	if h, err := q.FindSessionHarness(ctx, "s1"); err == nil {
		t.Fatalf("no row has the session, but it ran on %s", h)
	}
}

// A noted token renewal (V0054) keeps its first request, and is over with the token it was for.
func TestATokenRenewalIsNoted(t *testing.T) {
	ctx, q := context.Background(), store.New(testkit.Database(t))
	noted := func(want ...store.AgentWorktree) {
		t.Helper()
		l, err := q.ListTokenRenewals(ctx)
		must(t, "list", err)
		sameAgents(t, "noted", l, want...)
	}
	ask := func(a store.AgentWorktree, minute int, by string) (store.AgentWorktree, error) {
		return q.AskTokenRenewal(ctx, store.AskTokenRenewalParams{ID: a.ID, AskedAt: at(minute), AskedBy: by})
	}
	a, b := newAgent(t, q, "1", 1), newAgent(t, q, "2", 2)
	if _, err := ask(a, 1, "alice"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an agent without a token: %v", err)
	}
	a.CommissionedTokenID, a.CommissionedToken = ptr("tok"), ptr("one")
	b.CommissionedTokenID, b.CommissionedToken = ptr("tok-b"), ptr("b")
	save(t, q, a)
	save(t, q, b)
	for minute, by := range []string{5: "alice", 6: "bob"} {
		if by == "" {
			continue
		}
		if got, err := ask(a, minute, by); err != nil || *got.TokenRenewalRequestedBy != "alice" || !got.TokenRenewalRequestedAt.Equal(at(5)) {
			t.Fatalf("asked by %s: %v %v %v", by, got.TokenRenewalRequestedBy, got.TokenRenewalRequestedAt, err)
		}
	}
	_, err := ask(b, 3, "bob")
	must(t, "ask", err)
	noted(b, a)
	for want := int32(1); want < 3; want++ {
		if n, err := q.FailTokenRenewal(ctx, store.FailTokenRenewalParams{ID: a.ID, FailedAt: at(7), Error: "why"}); err != nil || n != want {
			t.Fatalf("failure %d: %d %v", want, n, err)
		}
	}
	save(t, q, a) // a row that was read before it was noted
	if got, err := q.GetAgent(ctx, a.ID); err != nil || got.TokenRenewalFailures != 2 || *got.TokenRenewalError != "why" || got.TokenRenewalRequestedAt == nil {
		t.Fatalf("a write that keeps the token: %+v %v", got.TokenRenewalFailures, err)
	}
	a.CommissionedToken = ptr("two") // the same id: rotated in place
	save(t, q, a)
	if got, err := q.GetAgent(ctx, a.ID); err != nil || got.TokenRenewalFailures != 0 || got.TokenRenewalError != nil || got.TokenRenewalFailedAt != nil ||
		got.TokenRenewalRequestedAt != nil || got.TokenRenewalRequestedBy != nil {
		t.Fatalf("a new token: %v", err)
	}
	noted(b)
	if _, err := q.FailTokenRenewal(ctx, store.FailTokenRenewalParams{ID: a.ID, FailedAt: at(8), Error: "why"}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a failure of nothing: %v", err)
	}
	for _, want := range []int64{1, 0} {
		if n, err := q.CancelTokenRenewal(ctx, b.ID); err != nil || n != want {
			t.Fatalf("taken back: %d %v", n, err)
		}
	}
	_, err = ask(b, 9, "bob")
	must(t, "ask", err)
	b.State = apigen.AgentStateRemoved.String()
	save(t, q, b)
	noted()
}

// Only SetAgentTurnOpen writes turn_open: a write of the whole row leaves it alone (V0061).
func TestWhetherATurnIsOpen(t *testing.T) {
	q, ctx := store.New(testkit.Database(t)), context.Background()
	a, err := q.InsertProjectAgent(ctx, store.InsertProjectAgentParams{ID: uuid.New(), RepositoryID: "wrapper", ProjectSlug: ptr("qits"), AgentName: ptr("desk"),
		Surface: ptr("project.work"), TokenKind: ptr("desk-delivery"), TokenContext: ptr("p"),
		Harness: apigen.AgentHarnessClaude.String(), RunState: apigen.AgentRunStateQueued.String(), CreatedAt: at(1), QueuedAt: ptr(at(1))})
	must(t, "insert", err)
	if a.TurnOpen {
		t.Fatal("a new agent is in a turn")
	}
	for _, open := range []bool{true, true, false} {
		must(t, "set", q.SetAgentTurnOpen(ctx, store.SetAgentTurnOpenParams{ID: a.ID, TurnOpen: open}))
		save(t, q, a) // read before it
		if now, err := q.GetAgent(ctx, a.ID); err != nil || now.TurnOpen != open {
			t.Fatalf("open %v, want %v: %v", now.TurnOpen, open, err)
		}
	}
}

// Only SetAgentHarnessPinned writes harness_pinned: UpdateAgent leaves it alone (V0070).
func TestHarnessPinned(t *testing.T) {
	q, ctx := store.New(testkit.Database(t)), context.Background()
	a := newAgent(t, q, "w-pin", 1)
	if a.HarnessPinned {
		t.Fatal("new agent should start with harness_pinned = false")
	}
	for _, pinned := range []bool{true, true, false} {
		got, err := q.SetAgentHarnessPinned(ctx, store.SetAgentHarnessPinnedParams{ID: a.ID, HarnessPinned: pinned})
		must(t, "set harness_pinned", err)
		if got.HarnessPinned != pinned {
			t.Fatalf("returned HarnessPinned = %v, want %v", got.HarnessPinned, pinned)
		}
		save(t, q, a) // stale snapshot must not overwrite harness_pinned
		if now, err := q.GetAgent(ctx, a.ID); err != nil || now.HarnessPinned != pinned {
			t.Fatalf("persisted HarnessPinned = %v, want %v: %v", now.HarnessPinned, pinned, err)
		}
	}
}

func TestSearchAgentsFiltersAndPagination(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)

	// ACTIVE agent created newest: must not appear in ARCHIVED.
	active := newAgent(t, q, "w-active", 30)
	active.EntityTitle = ptr("Active feature 100% done")
	save(t, q, active)

	// REMOVED WORK agent (CLAUDE), removed at minute 25.
	removedWork := newAgent(t, q, "w-rem", 10)
	removedWork.State = apigen.AgentStateRemoved.String()
	removedWork.RunState = apigen.AgentRunStateStopped.String()
	removedWork.RemovedAt = ptr(at(25))
	removedWork.EntityTitle = ptr("Fix 100% invoice_rounding bug")
	save(t, q, removedWork)
	if _, err := pool.Exec(ctx, `update agent_worktree set work_qualified_id = 'qits-901' where id = $1`, removedWork.ID); err != nil {
		t.Fatal(err)
	}

	// OBSOLETE WORK agent (AGY), obsolete at minute 20.
	obsoleteWork := newAgent(t, q, "w-obs", 15)
	obsoleteWork.State = apigen.AgentStateObsolete.String()
	obsoleteWork.RunState = apigen.AgentRunStateStopped.String()
	obsoleteWork.Harness = apigen.AgentHarnessAgy.String()
	obsoleteWork.ObsoleteAt = ptr(at(20))
	obsoleteWork.EntityTitle = ptr("Export ledger CSV")
	save(t, q, obsoleteWork)
	if _, err := pool.Exec(ctx, `update agent_worktree set session_name = 'csv-exporter' where id = $1`, obsoleteWork.ID); err != nil {
		t.Fatal(err)
	}

	// REMOVED WORKER agent (AGY), removed at minute 28 (newest archived!).
	workerID := uuid.New()
	removedWorker, err := q.InsertWorkerAgent(ctx, store.InsertWorkerAgentParams{
		ID: workerID, RepositoryID: "wrapper", Harness: apigen.AgentHarnessAgy.String(), CreatedAt: at(5),
	})
	must(t, "insert worker", err)
	if _, err := pool.Exec(ctx, `update agent_worktree set agent_name = 'worker-archive-1' where id = $1`, workerID); err != nil {
		t.Fatal(err)
	}
	removedWorker, err = q.GetAgent(ctx, workerID)
	must(t, "get worker", err)
	removedWorker.State = apigen.AgentStateRemoved.String()
	removedWorker.RunState = apigen.AgentRunStateStopped.String()
	removedWorker.RemovedAt = ptr(at(28))
	save(t, q, removedWorker)

	// state=ARCHIVED: REMOVED + OBSOLETE ordered by coalesce(removed_at, obsolete_at, last_activity_at, created_at) desc.
	archived, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED")})
	must(t, "archived", err)
	sameAgents(t, "archived newest first", archived, removedWorker, removedWork, obsoleteWork)

	// state=ACTIVE preserves created_at desc.
	activeOnly, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ACTIVE")})
	must(t, "active", err)
	sameAgents(t, "active", activeOnly, active)

	// kind filter.
	workers, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED"), Kind: ptr("WORKER")})
	must(t, "workers", err)
	sameAgents(t, "archived workers", workers, removedWorker)

	// harness filter.
	agy, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED"), Harness: ptr("AGY")})
	must(t, "agy", err)
	sameAgents(t, "archived agy", agy, removedWorker, obsoleteWork)

	// search_pattern across agent_name, session_name, work_qualified_id, entity_title (with % and _ escaped), wrapper_branch, id::text.
	for name, pat := range map[string]struct {
		pattern string
		want    store.AgentWorktree
	}{
		"agent_name":        {"%archive-1%", removedWorker},
		"session_name":      {"%CSV-EXPORTER%", obsoleteWork},
		"work_qualified_id": {"%qits-901%", removedWork},
		"escaped_like":      {`%100\% invoice\_rounding%`, removedWork},
		"wrapper_branch":    {"%ticket/w-obs%", obsoleteWork},
		"id_text":           {"%" + removedWorker.ID.String()[:8] + "%", removedWorker},
	} {
		got, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED"), SearchPattern: ptr(pat.pattern)})
		must(t, "search "+name, err)
		sameAgents(t, "search "+name, got, pat.want)
	}

	// Pagination: limit + offset.
	lim, off := int32(2), int32(0)
	page1, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED"), RowLimit: &lim, RowOffset: &off})
	must(t, "page 1", err)
	sameAgents(t, "page 1", page1, removedWorker, removedWork)

	off = 2
	page2, err := q.SearchAgents(ctx, store.SearchAgentsParams{State: ptr("ARCHIVED"), RowLimit: &lim, RowOffset: &off})
	must(t, "page 2", err)
	sameAgents(t, "page 2", page2, obsoleteWork)
}
