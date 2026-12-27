package waits

// Java WaitHolderLogTest and AgentWaitListenerTest, and what the brief adds:
// a match wakes its waiter exactly once, across a redelivery and a restart
// (the outbox), and hostile payloads and stored selections neither crash nor
// match.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
)

// --- WaitHolderLogTest ------------------------------------------------------------------------

func onlyLine(t *testing.T, e *env, msg string) string {
	t.Helper()
	lines := e.logs.with(msg)
	eq(t, len(lines), 1, "one line: ", lines)
	if strings.Contains(lines[0], "null") || strings.Contains(lines[0], "<nil>") {
		t.Fatal(lines[0])
	}
	return lines[0]
}

func TestAProjectAgentsLookedUpSubjectNamesTheProjectAgentAndItsWorkItem(t *testing.T) {
	e := newEnv(t)
	run := uuid.NewString()
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING", StateAt: tp(time.Now())})
	must(e.paCreate(uuid.New(), item{uuid.New(), "qits-2573"}, decl("run r-1 ends", runEnds(t, run), nil)))(t)
	contains(t, onlyLine(t, e, "a wait's subject moved (looked up)"),
		"holder=project-agent "+paSubject+" for qits-2573 label=run r-1 ends subject="+run+" state=RUNNING")
}

func TestADesksLookedUpSubjectNamesTheDesk(t *testing.T) {
	e := newEnv(t)
	project, run := uuid.New(), uuid.NewString()
	e.resolver.answer(run, Resolved{SubjectID: run, State: "RUNNING", StateAt: tp(time.Now())})
	must(e.s.CreateForDesk(e.ctx(), of(project), decl("run r-1 ends", runEnds(t, run), nil), ""))(t)
	contains(t, onlyLine(t, e, "a wait's subject moved (looked up)"), "holder=desk "+of(project).slug+" label=")
}

func TestAProjectAgentsSubjectFromAnEventNamesTheProjectAgent(t *testing.T) {
	e := newEnv(t)
	run := uuid.NewString()
	must(e.paCreate(uuid.New(), item{uuid.New(), "qits-2573"}, decl("run r-1 ends", runEnds(t, run), nil)))(t)
	must(e.s.OnEvent(e.ctx(), "b-1", "ReleaseRequestStepChanged", nil, runPayload(run, "RUNNING")))(t)
	contains(t, onlyLine(t, e, "a wait's subject moved"),
		"holder=project-agent "+paSubject+" for qits-2573 label=run r-1 ends subject="+run+" state=RUNNING")
}

// --- AgentWaitListenerTest --------------------------------------------------------------------

func frame(id, name, payload string) eventstream.Frame {
	return eventstream.Frame{ID: id, Name: name, OccurredAt: time.Now(), Payload: payload, Environment: "dev"}
}

func TestTheListenerSubscribesToEverythingAndSelectsOnlyWhatAnOpenWaitNames(t *testing.T) {
	e := newEnv(t)
	l := e.s.Listener()
	eq(t, l.ConsumerID, ListenerID)
	eq(t, slices.Equal(l.Names, []string{"*"}), true)
	if l.ReplayFromEpoch {
		t.Fatal("a new consumer starts at the head of the log")
	}
	eq(t, l.Selects(frame("e-0", "ReleaseRequestStepChanged", "{}")), false, "no wait yet")

	id := e.agent("w-listener")
	w := must(e.s.Create(e.ctx(), id, decl("ci run 7", sel(t, "ReleaseRequestStepChanged", group(exact("stepRunId", "7"))), nil)))(t)
	eq(t, l.Selects(frame("e-0", "SomethingElse", "{}")), false)
	eq(t, l.Selects(frame("e-1", "ReleaseRequestStepChanged", `{"stepRunId":"6"}`)), true)

	if err := l.Handle(e.ctx(), nil, frame("e-1", "ReleaseRequestStepChanged", `{"stepRunId":"6"}`)); err != nil {
		t.Fatal(err)
	}
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	if err := l.Handle(e.ctx(), nil, frame("e-2", "ReleaseRequestStepChanged", `{"stepRunId":"7","state":"SUCCEEDED"}`)); err != nil {
		t.Fatal(err)
	}
	m := must(e.s.Get(e.ctx(), id, w.ID))(t)
	eq(t, m.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(m.MatchedEventID), "e-2")
	eq(t, l.Selects(frame("e-3", "ReleaseRequestStepChanged", "{}")), false, "the name is no OPEN wait's any more")
}

func TestTheListenerMatchesADesksWaitAndMarksItAnnounced(t *testing.T) {
	e := newEnv(t)
	project := uuid.New()
	l := e.s.Listener()
	w := must(e.s.CreateForDesk(e.ctx(), of(project), decl("desk ci run 8",
		sel(t, "DeskListenerBuildStatusChanged", group(exact("runId", "8"))), nil), ""))(t)
	eq(t, l.Selects(frame("d-1", "DeskListenerBuildStatusChanged", "{}")), true)
	if err := l.Handle(e.ctx(), nil, frame("d-1", "DeskListenerBuildStatusChanged", `{"runId":"8"}`)); err != nil {
		t.Fatal(err)
	}
	m := must(e.s.GetForDesk(e.ctx(), of(project), w.ID))(t)
	eq(t, m.State, apigen.AgentWaitStateMatched.String())
	eq(t, deref(m.MatchedEventID), "d-1")
	if m.ClosedEventID == nil || m.AnnouncedAt == nil {
		t.Fatal("recorded and marked once the bus took it")
	}
	eq(t, l.Selects(frame("d-2", "DeskListenerBuildStatusChanged", "{}")), false)
}

func TestTheListenerSelectsEverythingUntilItCanReadTheNames(t *testing.T) {
	e := newEnv(t)
	l := e.s.Listener()
	e.db.Close()
	eq(t, l.Selects(frame("e-0", "Anything", "{}")), true, "handled, and owed if that fails")
}

// --- exactly once, across a redelivery and a restart -----------------------------------------

func TestAMatchWakesTheAgentExactlyOnceAcrossARedeliveryAndARestart(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-once")
	w := must(e.s.Create(e.ctx(), id, decl("ci run 7", runEnds(t, "7"), nil)))(t)
	p := runPayload("7", "SUCCEEDED")
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, p))(t), 1)
	turn := e.pending(id)
	eq(t, strings.Count(turn, "Wait closed"), 1)
	eq(t, e.agents.kicked(), 1)

	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, p))(t), 0, "a redelivery")
	restarted := e.service()
	eq(t, must(restarted.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, p))(t), 0, "a redelivery after a restart")
	restarted.Sweep(e.ctx())
	eq(t, e.pending(id), turn, "one turn")
	eq(t, e.agents.kicked(), 1, "one kick")
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
}

func TestADesksCloseTheBusRefusedIsPublishedOnceByTheNextSweepAfterARestart(t *testing.T) {
	e := newEnv(t)
	w := must(e.s.CreateForDesk(e.ctx(), of(uuid.New()), deskRun(t, "9"), ""))(t)
	e.bus.failNext(1)
	eq(t, must(e.s.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", nil, `{"runId":"9"}`))(t), 1)
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 0, "the bus refused it")
	row := e.wait(w.ID)
	if row.ClosedEventID == nil || row.AnnouncedAt != nil {
		t.Fatal("recorded, not marked")
	}

	restarted := e.service()
	eq(t, must(restarted.OnEvent(e.ctx(), "m-1", "DeskTestBuildStatusChanged", nil, `{"runId":"9"}`))(t), 0)
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 0, "a redelivery publishes nothing")
	restarted.Sweep(e.ctx())
	evs := e.bus.of(NameDeskWaitClosed, w.ID)
	eq(t, len(evs), 1)
	eq(t, evs[0].ID, row.ClosedEventID.String())
	restarted.Sweep(e.ctx())
	eq(t, len(e.bus.of(NameDeskWaitClosed, w.ID)), 1, "a further sweep publishes nothing")
}

func TestAProjectAgentsCloseTheBusRefusedIsPublishedOnceByTheNextSweepAfterARestart(t *testing.T) {
	e := newEnv(t)
	w := must(e.paCreate(uuid.New(), newItem("2573"), decl("x", runEnds(t, "7"), nil)))(t)
	e.bus.failNext(1)
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, runPayload("7", "SUCCEEDED")))(t), 1)
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 0)

	restarted := e.service()
	eq(t, must(restarted.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, runPayload("7", "SUCCEEDED")))(t), 0)
	restarted.Sweep(e.ctx())
	evs := e.bus.of(NameProjectAgentWaitClosed, w.ID)
	eq(t, len(evs), 1)
	eq(t, evs[0].ID, e.wait(w.ID).ClosedEventID.String())
	restarted.Sweep(e.ctx())
	eq(t, len(e.bus.of(NameProjectAgentWaitClosed, w.ID)), 1)
}

func TestTwoConcurrentDeliveriesCloseAWaitOnce(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-race")
	w := must(e.s.Create(e.ctx(), id, decl("x", runEnds(t, "7"), nil)))(t)
	other := e.service()
	results := make(chan int, 2)
	for _, s := range []*Service{e.s, other} {
		go func() {
			n, _ := s.OnEvent(context.WithoutCancel(e.ctx()), "r-1", "ReleaseRequestStepChanged", nil, runPayload("7", "SUCCEEDED"))
			results <- n
		}()
	}
	eq(t, <-results+<-results, 1)
	eq(t, strings.Count(e.pending(id), "Wait closed"), 1)
	eq(t, len(e.bus.of(NameAgentWaitClosed, w.ID)), 1)
}

// --- hostile input ---------------------------------------------------------------------------

func TestHostilePayloadsNeitherCrashNorMatch(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-hostile")
	w := must(e.s.Create(e.ctx(), id, decl("x", runEnds(t, "7"), nil)))(t)
	deep := strings.Repeat(`{"a":`, 100_000) + `"7"` + strings.Repeat(`}`, 100_000)
	huge := `{"stepRunId":"7","state":"SUCCEEDED","pad":"` + strings.Repeat("x", 5<<20) + `"}`
	for _, p := range []string{deep, huge, "not json", `{"stepRunId":`, "", "null", "[]", `"7"`,
		`{"stepRunId":["7"],"state":["SUCCEEDED"]}`, `{"stepRunId":{"x":"7"},"state":"SUCCEEDED"}`, "\x00\xff"} {
		eq(t, must(e.s.OnEvent(e.ctx(), "h", "ReleaseRequestStepChanged", nil, p))(t), 0, p[:min(len(p), 40)])
	}
	eq(t, e.wait(w.ID).State, apigen.AgentWaitStateOpen.String())
	eq(t, must(e.s.OnEvent(e.ctx(), "ok", "ReleaseRequestStepChanged", nil, runPayload("7", "SUCCEEDED")))(t), 1, "it still matches")
}

func TestAHostileStoredSelectionIsSkippedAndTheOthersStillMatch(t *testing.T) {
	e := newEnv(t)
	id := e.agent("w-hostile")
	good := must(e.s.Create(e.ctx(), id, decl("good", runEnds(t, "7"), nil)))(t)
	var bad []uuid.UUID
	for _, stored := range []string{"not json", `{"event":"ReleaseRequestStepChanged","when":"x"}`,
		`{"event":"ReleaseRequestStepChanged","when":[[{"path":"","op":"exact","value":"7"}]]}`,
		strings.Repeat("[", 100_000), `{"event":"ReleaseRequestStepChanged","when":[[{"path":"stepRunId","op":"nope","value":"7"}]]}`} {
		w := must(e.s.Create(e.ctx(), id, decl("bad", runEnds(t, "7"), nil)))(t)
		e.exec("update agent_wait set selection = $2 where id = $1", w.ID, stored)
		bad = append(bad, w.ID)
	}
	eq(t, must(e.s.OnEvent(e.ctx(), "r-1", "ReleaseRequestStepChanged", nil, runPayload("7", "SUCCEEDED")))(t), 1)
	eq(t, e.wait(good.ID).State, apigen.AgentWaitStateMatched.String())
	for _, id := range bad {
		eq(t, e.wait(id).State, apigen.AgentWaitStateOpen.String(), "an unreadable selection never matches")
	}
	e.s.ResolveUnresolved(e.ctx())
	e.s.Sweep(e.ctx())
}

func TestAnEventWithNoNameMatchesNothing(t *testing.T) {
	e := newEnv(t)
	must(e.s.Create(e.ctx(), e.agent("w-noname"), decl("x", sel(t, "SCMRelease"), nil)))(t)
	eq(t, must(e.s.OnEvent(e.ctx(), "x", "", nil, "{}"))(t), 0)
	eq(t, must(e.s.OnEvent(e.ctx(), "x", "  ", nil, "{}"))(t), 0)
}
