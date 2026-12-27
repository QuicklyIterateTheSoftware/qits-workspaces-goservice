package waits

// Java DeskWaitsTest, case by case: a project desk's waits (qits-1618) and the
// outbox of their DeskWaitClosed (qits-1867).

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func deskRun(t *testing.T, run string) Declaration {
	return decl("ci run "+run, sel(t, "DeskTestBuildStatusChanged", group(exact("runId", run))), nil)
}

func TestADeskDeclaresListsAndCancelsItsWaits(t *testing.T) {
	e := newEnv(t)
	project, other := uuid.New(), uuid.New()
	w := must(e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "1"), "tok-desk"))(t)
	eq(t, w.State, apigen.AgentWaitStateOpen.String())
	eq(t, deref(w.ProjectSlug), of(project).slug)
	if w.AgentID != nil {
		t.Fatal("a desk wait has no agent")
	}
	eq(t, len(must(e.s.ListForDesk(e.ctx(), of(project), nil))(t)), 1)
	eq(t, len(must(e.s.ListForDesk(e.ctx(), of(other), nil))(t)), 0)
	_, err := e.s.GetForDesk(e.ctx(), of(other), w.ID)
	eq(t, status(err), 404)
	_, err = e.s.CancelForDesk(e.ctx(), of(other), w.ID)
	eq(t, status(err), 404)

	c := must(e.s.CancelForDesk(e.ctx(), of(project), w.ID))(t)
	eq(t, c.State, apigen.AgentWaitStateCancelled.String())
	if c.ClosedEventID != nil {
		t.Fatal("a desk's cancel records no announcement")
	}
	eq(t, len(e.bus.all()), 0, "a desk's cancel announces nothing")
}

func TestADesksCapAndTimeoutsAreItsProjects(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	w := must(e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "1"), ""))(t)
	eq(t, w.ExpiresAt.Sub(w.CreatedAt), DefaultTimeout)
	d := deskRun(t, "2")
	d.Timeout = hours(24)
	must(e.s.CreateForDesk(e.ctx(), of(project), d, ""))(t)
	for _, bad := range []Declaration{{Selection: d.Selection, Timeout: hours(25)}, {Selection: d.Selection, Timeout: timeout(0)}, {}} {
		_, err := e.s.CreateForDesk(e.ctx(), of(project), bad, "")
		eq(t, status(err), 400)
	}
	for range MaxOpen - 2 {
		must(e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "3"), ""))(t)
	}
	_, err := e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "4"), "")
	eq(t, status(err), 409)
	contains(t, err.Error(), "8 open waits")
	must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), deskRun(t, "4"), ""))(t)
}

func TestTheDesksOwnCommentNeverMatchesAndAWaitWithNoWaiterTakesAny(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	s := sel(t, EntityCommented, group(exact("entityId", "e-1")))
	own := must(e.s.CreateForDesk(e.ctx(), of(project), decl("own", s, nil), "tok-desk"))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "c-1", EntityCommented, nil, comment("e-1", "tok-desk", "x")))(t), 0)
	eq(t, e.wait(own.ID).State, apigen.AgentWaitStateOpen.String())

	anyone := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), decl("any", s, nil), ""))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "c-2", EntityCommented, nil, comment("e-1", "tok-desk", "x")))(t), 1)
	eq(t, e.wait(anyone.ID).State, apigen.AgentWaitStateMatched.String())
	eq(t, e.wait(own.ID).State, apigen.AgentWaitStateOpen.String())
}

func TestADesksMatchIsAnnouncedOnceWithItsTurn(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	w := must(e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "9"), ""))(t)
	when := time.Now().Add(time.Second)
	eq(t, must(e.s.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", &when, `{"runId":"9"}`))(t), 1)

	row := e.wait(w.ID)
	evs := e.bus.of(NameDeskWaitClosed, w.ID)
	eq(t, len(evs), 1)
	ev := evs[0]
	p := payloadOf[deskWaitClosed](t, ev.Payload)
	eq(t, ev.ID, row.ClosedEventID.String())
	eq(t, p.Label, "ci run 9")
	eq(t, p.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(p.EventName), "DeskTestBuildStatusChanged")
	eq(t, deref(p.MatchedEventID), "m-1")
	eq(t, p.ClosedAt, javaInstant(*row.ClosedAt))
	eq(t, ev.OccurredAt.Equal(*row.ClosedAt), true)
	eq(t, deref(p.Turn), deref(row.ClosedTurn))
	sl := sel(t, "DeskTestBuildStatusChanged", group(exact("runId", "9")))
	eq(t, deref(p.Turn), matchedTurn(`"ci run 9"`, *sl, "m-1", &when, map[string]any{"runId": "9"}))
	if row.AnnouncedAt == nil {
		t.Fatal("not marked announced")
	}

	eq(t, must(e.s.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", &when, `{"runId":"9"}`))(t), 0)
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 1)
}

func TestADesksTimeoutAndTimerAreAnnouncedWithTheirTurns(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	d := deskRun(t, "9")
	d.Timeout = hours(2)
	w := must(e.s.CreateForDesk(e.ctx(), of(project), d, ""))(t)
	timer := must(e.s.CreateForDesk(e.ctx(), of(project), decl("look again", nil, minutes(60)), ""))(t)
	e.expire(w.ID, 2*time.Hour)
	e.expire(timer.ID, time.Hour)
	e.s.Sweep(e.ctx())

	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateTimedOut.String())
	p := payloadOf[deskWaitClosed](t, e.bus.of(NameDeskWaitClosed, w.ID)[0].Payload)
	eq(t, p.State, apigen.AgentWaitStateTimedOut.String())
	eq(t, deref(p.Turn), `Your wait "ci run 9" timed out after 2h: no DeskTestBuildStatusChanged event matched it. `+
		`It is closed; declare a new one if you still need to wait.`)
	tp := payloadOf[deskWaitClosed](t, e.bus.of(NameDeskWaitClosed, timer.ID)[0].Payload)
	eq(t, deref(tp.Turn), `Your timer "look again" is up (set 60m ago).`)
	if tp.EventName != nil {
		t.Fatal("a timer names no event")
	}
}

func TestAStaleSnapshotOfAnAnnouncedCloseIsNotPublishedAgain(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	w := must(e.s.CreateForDesk(e.ctx(), of(project), deskRun(t, "9"), ""))(t)
	var stale *eventstream.Event
	e.bus.beforeNext(func(ev eventstream.Event) bool { return ev.Name == NameDeskWaitClosed }, func(ev eventstream.Event) {
		// Taken while the first publish is in flight, before the mark.
		snap := deskClosedEvent(e.wait(w.ID))
		stale = &snap
	})
	must(e.s.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", nil, `{"runId":"9"}`))(t)
	if stale == nil {
		t.Fatal("no snapshot taken")
	}
	e.s.announceClosed(e.ctx(), *stale, w.ID)
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 1)
}

func TestTheSweepNeverCancelsADesksWait(t *testing.T) {
	e := newEnv(t)
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), deskRun(t, "1"), ""))(t)
	e.s.Sweep(e.ctx())
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
}

func TestTheSweepPublishesAnUnannouncedDeskCloseAgainUnderItsId(t *testing.T) {
	e := newEnv(t)
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), deskRun(t, "9"), ""))(t)
	must(e.s.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", nil, `{"runId":"9"}`))(t)
	first := e.bus.of(NameDeskWaitClosed, w.ID)[0]
	e.exec("update agent_wait set announced_at = null where id = $1", w.ID)

	e.s.Sweep(e.ctx())
	evs := e.bus.of(NameDeskWaitClosed, w.ID)
	eq(t, len(evs), 2)
	eq(t, evs[1].ID, first.ID)
	eq(t, jsonOf(t, evs[1].Payload), jsonOf(t, first.Payload), "the same facts")
	if e.wait(w.ID).AnnouncedAt == nil {
		t.Fatal("not marked")
	}
	e.s.Sweep(e.ctx())
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 2, "a further sweep publishes nothing")
}

func TestAnAgentsWaitIsNoDesksAndIsNotAnnouncedAsOne(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	id := e.agent("w-desk-agent")
	w := must(e.s.Create(e.ctx(), id, decl("agent's", sel(t, "DeskTestRequestFinalized", group(exact("id", "1"))), nil)))(t)
	_, err := e.s.GetForDesk(e.ctx(), of(project), w.ID)
	eq(t, status(err), 404)
	eq(t, must(e.s.OnEvent(e.ctx(), "f-1", "DeskTestRequestFinalized", nil, `{"id":"1"}`))(t), 1)
	row := e.wait(w.ID)
	if row.ClosedEventID != nil || row.ClosedTurn != nil {
		t.Fatal("an agent's close records no announcement")
	}
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 0)
	if !strings.HasPrefix(e.pending(id), `Your wait "agent's" matched: DeskTestRequestFinalized`) {
		t.Fatalf("turn %q", e.pending(id))
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Each lock of its holder holds a declaration back.
func TestADeclarationTakesTheLocksOfItsHolder(t *testing.T) {
	project, it := uuid.New(), newItem("9")
	desk := func(e *env) error {
		_, err := e.s.CreateForDesk(e.ctx(), inQits(project), deskRun(t, "1"), "")
		return err
	}
	agent := func(e *env) error { _, err := e.paCreate(project, it, decl("x", runEnds(t, "7"), nil)); return err }
	for name, c := range map[string]struct {
		declare func(*env) error
		lock    func(*env, *store.Queries) error
	}{
		"a desk": {desk, func(e *env, q *store.Queries) error { return q.LockDeskBySlug(e.ctx(), "qits") }},
		"an agent by the UUID": {agent, func(e *env, q *store.Queries) error {
			return q.LockProjectAgent(e.ctx(), store.LockProjectAgentParams{Subject: paSubject, WorkID: it.id})
		}},
		"an agent by the item's": {agent, func(e *env, q *store.Queries) error {
			return q.LockProjectAgentByItem(e.ctx(), store.LockProjectAgentByItemParams{Subject: paSubject, QualifiedID: it.qid})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			tx, err := e.db.Begin(e.ctx())
			if err != nil {
				t.Fatal(err)
			}
			if err := c.lock(e, store.New(tx)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.declare(e) }()
			select {
			case err := <-done:
				t.Errorf("declared while the lock is held: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Rollback(e.ctx()); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("never declared")
			}
		})
	}
}

// The version before runs beside this one: it takes a lock by the project's UUID and then the one by the slug,
// this one that alone. No desk gets more waits than it may have.
func TestADesksCapHoldsBesideTheVersionBefore(t *testing.T) {
	e := newEnv(t)
	project := inQits(uuid.New())
	for range MaxOpen - 1 {
		must(e.s.CreateForDesk(e.ctx(), project, deskRun(t, "1"), ""))(t)
	}
	tx, err := e.db.Begin(e.ctx())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, sql := range []string{
		`select pg_advisory_xact_lock(hashtextextended('desk:' || '` + project.id.String() + `', 0))`,
		`select pg_advisory_xact_lock(hashtextextended('desk-of:' || 'qits', 0))`,
		`insert into agent_wait (id, project_slug, label, created_at) values (gen_random_uuid(), 'qits', 'the last', now())`,
	} {
		if _, err := tx.Exec(e.ctx(), sql); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { _, err := e.s.CreateForDesk(e.ctx(), project, deskRun(t, "2"), ""); done <- err }()
	select {
	case err := <-done:
		t.Errorf("did not wait for the version before: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(e.ctx()); err != nil {
		t.Fatal(err)
	}
	eq(t, status(<-done), 409)
}
