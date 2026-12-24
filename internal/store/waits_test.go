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

// agentWait is an OPEN wait of agent on event, declared at minute.
func agentWait(agent uuid.UUID, event string, minute int) store.InsertWaitParams {
	return store.InsertWaitParams{ID: uuid.New(), AgentID: &agent, Label: "wait " + event,
		Selection: ptr(`{"event":"` + event + `"}`), EventName: ptr(event), CreatedAt: at(minute)}
}

// waitUpdate is the update that writes w back as it is.
func waitUpdate(w store.AgentWait) store.UpdateWaitParams {
	return store.UpdateWaitParams{
		ID: w.ID, State: w.State, ExpiresAt: w.ExpiresAt, ExpiryIsCeiling: w.ExpiryIsCeiling,
		MatchedEventID: w.MatchedEventID, ClosedAt: w.ClosedAt, BrokenReason: w.BrokenReason,
		ClosedEventID: w.ClosedEventID, ClosedTurn: w.ClosedTurn, AnnouncedAt: w.AnnouncedAt,
		SubjectKind: w.SubjectKind, SubjectRef: w.SubjectRef, SubjectID: w.SubjectID,
		SubjectQualifiedID: w.SubjectQualifiedID, TargetStates: w.TargetStates,
		SubjectState: w.SubjectState, SubjectStateAt: w.SubjectStateAt,
		SubjectExpectedBy: w.SubjectExpectedBy, SubjectResolvedAt: w.SubjectResolvedAt,
		SubjectError: w.SubjectError,
	}
}

func insertWait(t *testing.T, q *store.Queries, p store.InsertWaitParams) store.AgentWait {
	t.Helper()
	w, err := q.InsertWait(context.Background(), p)
	must(t, "insert wait "+p.Label, err)
	return w
}

func waitIDs(ws []store.AgentWait) []uuid.UUID {
	out := make([]uuid.UUID, len(ws))
	for i, w := range ws {
		out[i] = w.ID
	}
	return out
}

func sameWaits(t *testing.T, what string, got []store.AgentWait, want ...store.AgentWait) {
	t.Helper()
	if fmt.Sprint(waitIDs(got)) != fmt.Sprint(waitIDs(want)) {
		t.Fatalf("%s: %v, want %v", what, waitIDs(got), waitIDs(want))
	}
}

// An agent's waits: declared, listed, counted, matched and closed.
func TestAgentWaitQueries(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	a, b := newAgent(t, q, "w1", 1), newAgent(t, q, "w2", 2)

	first := insertWait(t, q, agentWait(a.ID, "CiRunFinished", 1))
	if first.State != apigen.AgentWaitStateOpen.String() || first.ExpiryIsCeiling || first.ClosedAt != nil || *first.EventName != "CiRunFinished" {
		t.Fatalf("a new wait: %+v", first)
	}
	if first.Preset != nil {
		t.Fatalf("a wait declared by its selection has no preset: %+v", first)
	}
	preset := agentWait(a.ID, "ReleaseRequestChanged", 2)
	preset.Preset = ptr("RELEASE_REQUEST") // qits-3651
	itemID := uuid.New()                   // qits-5106
	preset.WorkID, preset.WorkQualifiedID = &itemID, ptr("qits-7")
	second := insertWait(t, q, preset)
	if second.Preset == nil || *second.Preset != "RELEASE_REQUEST" {
		t.Fatalf("the preset is stored: %+v", second)
	}
	other := insertWait(t, q, agentWait(b.ID, "CiRunFinished", 3))
	timer := agentWait(b.ID, "", 4)
	timer.Selection, timer.EventName, timer.SubjectKind = nil, nil, ptr("TIMER")
	timer.ExpiresAt = ptr(at(30))
	timerWait := insertWait(t, q, timer)

	if n, err := q.CountOpenWaitsOfAgent(ctx, a.ID); err != nil || n != 2 {
		t.Fatalf("open of a: %d %v", n, err)
	}
	ofA, err := q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: a.ID})
	must(t, "waits of a", err)
	sameWaits(t, "waits of a, newest first", ofA, second, first)
	for _, in := range []store.ListWaitsOfAgentParams{{QualifiedID: "qits-7"}, {WorkID: &itemID}, {QualifiedID: "qits-7", WorkID: ptr(uuid.New())}} {
		in.AgentID, in.ByWork = a.ID, true
		ofA, err := q.ListWaitsOfAgent(ctx, in)
		must(t, "waits of a for an item", err)
		sameWaits(t, "waits of a for an item", ofA, second)
	}
	for _, in := range []store.ListWaitsOfAgentParams{{QualifiedID: "qits-8"}, {WorkID: ptr(uuid.New())}, {}} {
		in.AgentID, in.ByWork = a.ID, true
		if none, err := q.ListWaitsOfAgent(ctx, in); err != nil || len(none) != 0 {
			t.Fatalf("waits of a for another item: %v %v", none, err)
		}
	}
	open, err := q.ListOpenWaitsOfAgents(ctx, []uuid.UUID{a.ID, b.ID})
	must(t, "open of both", err)
	sameWaits(t, "open of both, oldest first", open, first, second, other, timerWait)
	names, err := q.OpenWaitEventNames(ctx)
	if err != nil || fmt.Sprint(names) != "[CiRunFinished ReleaseRequestChanged]" {
		t.Fatalf("event names: %v %v", names, err)
	}

	// A delivery locks the OPEN waits of its event and closes one.
	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	locked, err := q.WithTx(tx).LockOpenWaitsByEvent(ctx, "CiRunFinished")
	must(t, "lock by event", err)
	sameWaits(t, "locked by event", locked, first, other)
	matched := locked[0]
	matched.State, matched.ClosedAt, matched.MatchedEventID = apigen.AgentWaitStateMatched.String(), ptr(at(5)), ptr("evt-1")
	if n, err := q.WithTx(tx).UpdateWait(ctx, waitUpdate(matched)); err != nil || n != 1 {
		t.Fatalf("match: %d %v", n, err)
	}
	must(t, "commit", tx.Commit(ctx))
	ofA, err = q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: a.ID, State: ptr(apigen.AgentWaitStateOpen.String())})
	must(t, "open waits of a", err)
	sameWaits(t, "open waits of a", ofA, second)
	got, err := q.GetWait(ctx, first.ID)
	if err != nil || got.State != apigen.AgentWaitStateMatched.String() || *got.MatchedEventID != "evt-1" {
		t.Fatalf("the matched wait: %+v %v", got, err)
	}
	if _, err := q.GetWait(ctx, uuid.New()); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an unknown wait: %v", err)
	}

	// The sweep: the timer expired, and b stopped being ACTIVE.
	tx, err = pool.Begin(ctx)
	must(t, "begin", err)
	expired, err := q.WithTx(tx).LockExpiredWaits(ctx, at(31))
	must(t, "expired", err)
	sameWaits(t, "expired", expired, timerWait)
	if w, err := q.WithTx(tx).LockWait(ctx, second.ID); err != nil || w.ID != second.ID {
		t.Fatalf("lock wait: %v", err)
	}
	must(t, "rollback", tx.Rollback(ctx))
	none, err := q.LockOpenWaitsOfInactiveAgents(ctx)
	must(t, "inactive, none", err)
	sameWaits(t, "inactive while ACTIVE", none)
	b.State = apigen.AgentStateObsolete.String()
	save(t, q, b)
	inactive, err := q.LockOpenWaitsOfInactiveAgents(ctx)
	must(t, "inactive", err)
	sameWaits(t, "inactive", inactive, other, timerWait)

	// The waits go with their agent.
	if _, err := pool.Exec(ctx, "delete from agent_worktree where id = $1", a.ID); err != nil {
		t.Fatal(err)
	}
	if ws, err := q.ListWaitsOfAgent(ctx, store.ListWaitsOfAgentParams{AgentID: a.ID}); err != nil || len(ws) != 0 {
		t.Fatalf("the waits outlived their agent: %v %v", ws, err)
	}
}

// A desk's and a project agent's waits, and the announcement of a close.
func TestDeskAndProjectAgentWaits(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	q := store.New(pool)
	project, otherProject := uuid.New(), uuid.New()
	item, otherItem := uuid.New(), uuid.New()

	desk1 := insertWait(t, q, store.InsertWaitParams{ID: uuid.New(), DeskProjectID: &project,
		Label: "desk 1", Selection: ptr("{}"), EventName: ptr("EntityCommented"), CreatedAt: at(1),
		WaiterSubject: ptr("desk-subject")})
	desk2 := insertWait(t, q, store.InsertWaitParams{ID: uuid.New(), DeskProjectID: &project,
		Label: "desk 2", Selection: ptr("{}"), EventName: ptr("EntityCommented"), CreatedAt: at(2)})
	insertWait(t, q, store.InsertWaitParams{ID: uuid.New(), DeskProjectID: &otherProject,
		Label: "other desk", Selection: ptr("{}"), EventName: ptr("EntityCommented"), CreatedAt: at(3)})
	pa := func(label string, work uuid.UUID, minute int) store.AgentWait {
		return insertWait(t, q, store.InsertWaitParams{ID: uuid.New(),
			ProjectAgentSubject: ptr("tok-project-agent-dev"), ProjectAgentProjectID: &project,
			WorkID: &work, WorkQualifiedID: ptr("qits-1"), Label: label, Selection: ptr("{}"),
			EventName: ptr("CiRunFinished"), CreatedAt: at(minute)})
	}
	pa1, pa2, pa3 := pa("pa 1", item, 4), pa("pa 2", item, 5), pa("pa 3", otherItem, 6)

	if n, err := q.CountOpenWaitsOfDesk(ctx, store.CountOpenWaitsOfDeskParams{ProjectID: project}); err != nil || n != 2 {
		t.Fatalf("open of the desk: %d %v", n, err)
	}
	ofDesk, err := q.ListWaitsOfDesk(ctx, store.ListWaitsOfDeskParams{ProjectID: project})
	must(t, "desk", err)
	sameWaits(t, "desk, newest first", ofDesk, desk2, desk1)
	if n, err := q.CountOpenWaitsOfProjectAgent(ctx, store.CountOpenWaitsOfProjectAgentParams{Subject: "tok-project-agent-dev", WorkID: &item}); err != nil || n != 2 {
		t.Fatalf("open of the project agent on the item: %d %v", n, err)
	}
	ofPA, err := q.ListWaitsOfProjectAgent(ctx, store.ListWaitsOfProjectAgentParams{Subject: "tok-project-agent-dev", ProjectID: project})
	must(t, "project agent", err)
	sameWaits(t, "project agent, every item", ofPA, pa3, pa2, pa1)
	ofPA, err = q.ListWaitsOfProjectAgent(ctx, store.ListWaitsOfProjectAgentParams{Subject: "tok-project-agent-dev", ProjectID: project, ByWork: true, WorkID: &item, State: ptr(apigen.AgentWaitStateOpen.String())})
	must(t, "project agent on an item", err)
	sameWaits(t, "project agent on an item", ofPA, pa2, pa1)
	onItem, err := q.ListOpenProjectAgentWaitsOnItem(ctx, store.ListOpenProjectAgentWaitsOnItemParams{WorkID: &item})
	must(t, "on item", err)
	sameWaits(t, "on item, oldest first", onItem, pa1, pa2)

	// The advisory locks serialise in a transaction and need no row.
	tx, err := pool.Begin(ctx)
	must(t, "begin", err)
	must(t, "lock desk", q.WithTx(tx).LockDesk(ctx, project))
	must(t, "lock project agent", q.WithTx(tx).LockProjectAgent(ctx, store.LockProjectAgentParams{Subject: "tok-project-agent-dev", WorkID: item}))
	must(t, "rollback", tx.Rollback(ctx))

	// A closed desk wait is owed its announcement until it is marked.
	closed := desk1
	closed.State, closed.ClosedAt = apigen.AgentWaitStateTimedOut.String(), ptr(at(7))
	closed.ClosedEventID, closed.ClosedTurn = ptr(uuid.New()), ptr("timed out")
	_, err = q.UpdateWait(ctx, waitUpdate(closed))
	must(t, "close desk wait", err)
	cancelled := pa1
	cancelled.State, cancelled.ClosedAt, cancelled.ClosedEventID = apigen.AgentWaitStateCancelled.String(), ptr(at(6)), ptr(uuid.New())
	_, err = q.UpdateWait(ctx, waitUpdate(cancelled))
	must(t, "cancel project agent wait", err)
	owed, err := q.ListUnannouncedWaits(ctx)
	must(t, "unannounced", err)
	sameWaits(t, "unannounced, oldest close first", owed, pa1, desk1)
	if on, err := q.IsWaitOwed(ctx, desk1.ID); err != nil || !on {
		t.Fatalf("owed: %v %v", on, err)
	}
	must(t, "mark", q.MarkWaitAnnounced(ctx, store.MarkWaitAnnouncedParams{ID: desk1.ID, At: at(8)}))
	must(t, "mark again", q.MarkWaitAnnounced(ctx, store.MarkWaitAnnouncedParams{ID: desk1.ID, At: at(9)}))
	got, _ := q.GetWait(ctx, desk1.ID)
	if !got.AnnouncedAt.Equal(at(8)) {
		t.Fatalf("a second mark moved the time: %v", got.AnnouncedAt)
	}
	if on, err := q.IsWaitOwed(ctx, desk1.ID); err != nil || on {
		t.Fatalf("still owed after the mark: %v %v", on, err)
	}
	if on, err := q.IsWaitOwed(ctx, desk2.ID); err != nil || on {
		t.Fatalf("an OPEN wait is owed: %v %v", on, err)
	}
}

// The lookup pass reads OPEN waits with a parsed subject, the longest unread first, at most the
// limit.
func TestOpenDueWaits(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w1", 1)
	kinds := func(kind string, minute int, resolved *int) store.AgentWait {
		p := agentWait(a.ID, "E", minute)
		p.SubjectKind = ptr(kind)
		w := insertWait(t, q, p)
		if resolved != nil {
			w.SubjectResolvedAt = ptr(at(*resolved))
			_, err := q.UpdateWait(ctx, waitUpdate(w))
			must(t, "resolve", err)
		}
		return w
	}
	never := kinds("CI_RUN", 5, nil)
	old := kinds("RELEASE_REQUEST", 1, ptr(3))
	kinds("WORK_ITEM", 2, ptr(20))
	kinds("OTHER", 0, nil)
	kinds("TIMER", 0, nil)
	insertWait(t, q, agentWait(a.ID, "E", 0))

	due, err := q.ListOpenDueWaits(ctx, store.ListOpenDueWaitsParams{ResolvedBefore: at(10), MaxRows: 10})
	must(t, "due", err)
	sameWaits(t, "due", due, old, never)
	due, err = q.ListOpenDueWaits(ctx, store.ListOpenDueWaitsParams{ResolvedBefore: at(10), MaxRows: 1})
	must(t, "due, limited", err)
	sameWaits(t, "due, limited", due, old)
}

// The wait checks refuse what the Java ones refuse.
func TestWaitChecks(t *testing.T) {
	ctx := context.Background()
	q := store.New(testkit.Database(t))
	a := newAgent(t, q, "w1", 1)
	project, work := uuid.New(), uuid.New()

	none := agentWait(a.ID, "E", 1)
	none.AgentID = nil
	_, err := q.InsertWait(ctx, none)
	refused(t, "no holder", err, checkViolation, "ck_agent_wait_holder")
	two := agentWait(a.ID, "E", 1)
	two.DeskProjectID = &project
	_, err = q.InsertWait(ctx, two)
	refused(t, "two holders", err, checkViolation, "ck_agent_wait_holder")
	half := store.InsertWaitParams{ID: uuid.New(), ProjectAgentSubject: ptr("tok-pa"),
		ProjectAgentProjectID: &project, WorkID: &work, Label: "x", CreatedAt: at(1)}
	_, err = q.InsertWait(ctx, half)
	refused(t, "a project agent's wait with no qualified id", err, checkViolation, "ck_agent_wait_project_agent")
	_, err = q.InsertWait(ctx, agentWait(uuid.New(), "E", 1))
	refused(t, "a missing agent", err, fkViolation, "fk_agent_wait_agent")

	w := insertWait(t, q, agentWait(a.ID, "E", 1))
	bad := w
	bad.State = "LOST"
	bad.ClosedAt = ptr(at(2))
	_, err = q.UpdateWait(ctx, waitUpdate(bad))
	refused(t, "an unknown state", err, checkViolation, "ck_agent_wait_state")
	bad = w
	bad.State = apigen.AgentWaitStateBroken.String()
	_, err = q.UpdateWait(ctx, waitUpdate(bad))
	refused(t, "closed with no time", err, checkViolation, "ck_agent_wait_closed")
	bad = w
	bad.ClosedAt = ptr(at(2))
	_, err = q.UpdateWait(ctx, waitUpdate(bad))
	refused(t, "OPEN with a close time", err, checkViolation, "ck_agent_wait_closed")
	bad.State, bad.BrokenReason = apigen.AgentWaitStateBroken.String(), ptr("the request was rejected")
	if _, err := q.UpdateWait(ctx, waitUpdate(bad)); err != nil {
		t.Fatalf("a broken wait: %v", err)
	}
}
