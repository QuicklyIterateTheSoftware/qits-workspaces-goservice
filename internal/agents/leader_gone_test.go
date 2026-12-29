package agents_test

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

// People as qits-idp names them. alice and bob are leaders that are no user id.
const (
	carol = "00000000-0000-4000-8000-00000000ca01"
	dave  = "00000000-0000-4000-8000-00000000da7e"
)

func ledBy(person string) func(*agents.AdhocRequest) {
	return func(r *agents.AdhocRequest) { r.Caller = agents.AdhocPerson(person) }
}

// newLeaderEnv is newAdhocEnv that keeps the log.
func newLeaderEnv(t *testing.T) (*env, *testkit.Logs) {
	logs := &testkit.Logs{}
	return newEnvWith(t, func(s *agents.Service) {
		adhocProject(s)
		s.Log = slog.New(slog.NewTextHandler(logs, nil))
	}), logs
}

// said are the lines of a log that hold text.
func said(logs *testkit.Logs, text string) []string {
	return slices.DeleteFunc(logs.Take(), func(l string) bool { return !strings.Contains(l, text) })
}

func (e *env) userDeleted(person string) error {
	e.t.Helper()
	return e.hear(agents.DeletedLeadersID, agents.NameUserDeleted, "ev-"+person, map[string]any{"userId": person, "username": "someone"})
}

func (e *env) removed(id string) bool {
	e.t.Helper()
	return e.row(id).State == apigen.AgentStateRemoved.String()
}

func (e *env) loseToken(id string) {
	e.t.Helper()
	e.setAgent(id, func(r *store.AgentWorktree) {
		r.CommissionedTokenID, r.CommissionedToken, r.CommissionedTokenSubject = nil, nil, nil
	})
}

const endedLine = "the ad-hoc agents they led ended"

func TestADeletedUsersAgentsEnd(t *testing.T) {
	e, logs := newLeaderEnv(t)
	work, _ := e.placed("work-1", "do it")
	running := e.runningAdhoc("fox", ledBy(carol), asAdmin)
	beside := e.runningAdhoc("owl", ledBy(carol), inWorkspace(running.Workspace.WorkspaceID))
	stopped := e.runningAdhoc("newt", ledBy(carol))
	if _, err := e.svc.StopAdhoc(t.Context(), agents.AdhocPerson(carol), "newt", "", "carol"); err != nil {
		t.Fatal(err)
	}
	others := []string{work, e.runningAdhoc("crane", ledBy(dave)).AgentID, e.runningAdhoc("seal").AgentID}
	theirs := []agents.AdhocAgent{running, beside, stopped}
	var tokens []string
	for _, a := range theirs {
		tokens = append(tokens, deref(e.row(a.AgentID).CommissionedTokenID))
	}
	logs.Take()

	if err := e.userDeleted(carol); err != nil {
		t.Fatal(err)
	}
	for _, a := range theirs {
		r := e.row(a.AgentID)
		if !e.removed(a.AgentID) || r.RunState != apigen.AgentRunStateStopped.String() || r.CommissionedToken != nil {
			t.Errorf("%s: %+v", a.Name, r)
		}
		if w := e.workspace(a.Workspace.ID); w.Status != apigen.WorkspaceStatusAbandoned.String() || w.LeaseID != nil || w.RemovedByLeaderAt != nil {
			t.Errorf("the workspace of %s: %+v", a.Name, w)
		}
	}
	slices.Sort(tokens)
	if gone := e.tokens.deletedIDs(); !slices.Equal(slices.Sorted(slices.Values(gone)), tokens) {
		t.Errorf("deleted tokens %v, want %v", gone, tokens)
	}
	events := e.payloads(agents.EventRemoved)
	for _, p := range events {
		if p["reason"] != agents.RemovedDiscarded || p["detail"] != "its leader was deleted" {
			t.Errorf("AgentRemoved %v", p)
		}
	}
	if len(events) != 3 {
		t.Errorf("%d AgentRemoved", len(events))
	}
	// The harnesses stop, and nothing is asked that deletes a file.
	for _, a := range theirs {
		if !slices.ContainsFunc(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield), func(c call) bool { return strings.Contains(c.path, a.AgentID) }) {
			t.Errorf("the harness of %s was not stopped", a.Name)
		}
	}
	if n := len(e.daemon.callsTo(http.MethodDelete, "")); n != 0 {
		t.Errorf("%d removals asked of the daemon", n)
	}
	for _, id := range others {
		if e.removed(id) || e.row(id).RunState != apigen.AgentRunStateRunning.String() || e.row(id).CommissionedToken == nil {
			t.Errorf("another's agent: %+v", e.row(id))
		}
	}
	if l := said(logs, endedLine); len(l) != 1 || !strings.Contains(l[0], "agents=3") || !strings.Contains(l[0], "level=INFO") {
		t.Errorf("log %q", l)
	}

	// The same event again changes nothing.
	rows, published, discards := e.rows(), len(e.events()), len(e.life.adhocDiscards)
	if err := e.userDeleted(carol); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.rows(), rows) || len(e.events()) != published || len(e.life.adhocDiscards) != discards || len(e.tokens.deletedIDs()) != 3 {
		t.Error("a second delivery changed something")
	}
	if l := said(logs, endedLine); len(l) != 1 || !strings.Contains(l[0], "agents=0") {
		t.Errorf("log %q", l)
	}
}

// The first start replays every UserDeleted there is: only the user id of a leader ends anything.
func TestAUserDeletedEndsNobodyElsesAgents(t *testing.T) {
	e, _ := newLeaderEnv(t)
	e.placed("work-1", "do it")
	e.runningAdhoc("fox", ledBy(carol))
	e.runningAdhoc("owl")
	e.runningAdhoc("newt", ledBy(uuid.Nil.String()))
	var l eventstream.Listener
	for _, l = range e.svc.Listeners() {
		if l.ConsumerID == agents.DeletedLeadersID {
			break
		}
	}
	if !l.ReplayFromEpoch || !slices.Equal(l.Names, []string{"UserDeleted"}) {
		t.Fatalf("listener %+v", l)
	}
	before, published := e.rows(), len(e.events())
	for _, payload := range []string{``, `{`, `[]`, `{}`, `{"userId":null}`, `{"userId":""}`, `{"userId":" "}`, `{"userId":7}`,
		`{"userId":"` + alice + `"}`, `{"userId":"` + uuid.Nil.String() + `"}`, `{"userId":"` + dave + `","username":"` + carol + `"}`} {
		if err := l.Handle(t.Context(), nil, eventstream.Frame{ID: "ev", Name: "UserDeleted", OccurredAt: time.Now(), Payload: payload}); err != nil {
			t.Errorf("%s: %v", payload, err)
		}
		e.idle()
		if !slices.Equal(e.rows(), before) || len(e.events()) != published || len(e.life.adhocDiscards) != 0 {
			t.Fatalf("%s ended something", payload)
		}
	}
}

// An agent that could not be ended keeps the event owed, and the next delivery ends it.
func TestAUserDeletedComesAgainWhileAnAgentIsLeft(t *testing.T) {
	e, logs := newLeaderEnv(t)
	left, ended := e.runningAdhoc("fox", ledBy(carol)), e.runningAdhoc("owl", ledBy(carol))
	e.exec(`create function refuse() returns trigger language plpgsql as $$ begin raise exception 'refused'; end $$`)
	e.exec(`create trigger refuse before update on agent_worktree for each row when (new.state = 'REMOVED' and new.agent_name = 'fox') execute function refuse()`)
	logs.Take()
	if err := e.userDeleted(carol); err == nil {
		t.Fatal("the event is settled with an agent left")
	}
	if e.removed(left.AgentID) || !e.removed(ended.AgentID) || e.workspace(left.Workspace.ID).Status != apigen.WorkspaceStatusActive.String() {
		t.Error("not the one agent is left")
	}
	if l := said(logs, endedLine); len(l) != 0 {
		t.Errorf("log %q", l)
	}
	e.exec(`drop trigger refuse on agent_worktree`)
	if err := e.userDeleted(carol); err != nil || !e.removed(left.AgentID) || e.workspace(left.Workspace.ID).Status != apigen.WorkspaceStatusAbandoned.String() {
		t.Errorf("the next delivery: %v", err)
	}
}

// Each commission names the leader of an ad-hoc agent, and nobody for a leader that is no user id or for another agent.
func TestAnAdhocAgentsTokenNamesItsLeader(t *testing.T) {
	ctx := context.Background()
	for leader, want := range map[string]string{carol: carol, strings.ToUpper(dave): dave, alice: "", "user:" + carol: "", uuid.Nil.String(): ""} {
		t.Run(leader, func(t *testing.T) {
			e := newAdhocEnv(t)
			asked := func(what string) {
				t.Helper()
				e.idle()
				e.tokens.set(func(f *fakeTokens) {
					if !slices.Equal(f.people, []string{want}) {
						t.Errorf("%s names %q, want %q", what, f.people, want)
					}
					f.people = nil
				})
			}
			a := e.adhoc("fox", ledBy(leader))
			asked("the create")
			e.loseToken(a.AgentID)
			e.svc.ReconcileStandingAgents(ctx)
			asked("the reconcile")
			e.claimed(a.Workspace.ID)
			e.loseToken(a.AgentID)
			e.pass()
			asked("the start of the harness")
			if _, err := e.svc.RenewToken(ctx, uuid.MustParse(a.AgentID), true, "alice"); err != nil {
				t.Fatal(err)
			}
			asked("the renewal")
			e.loseToken(a.AgentID)
			if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(leader), "fox", "alice"); err != nil || e.row(a.AgentID).CommissionedToken == nil {
				t.Fatal("no token at the start", err)
			}
			asked("the start")
		})
	}
	e := newAdhocEnv(t)
	id, _ := e.placed("work-1", "do it")
	if _, err := e.svc.RenewToken(ctx, uuid.MustParse(id), true, "alice"); err != nil {
		t.Fatal(err)
	}
	e.tokens.set(func(f *fakeTokens) {
		if !slices.Equal(f.people, []string{"", ""}) {
			t.Errorf("a dispatched agent's names %q", f.people)
		}
	})
}

// qits-idp says that the leader is gone, maybe before the event does: no token is stored, and the caller is told.
func TestNoTokenForAnAgentWhoseLeaderIsGone(t *testing.T) {
	e, logs := newLeaderEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox", ledBy(carol))
	other := e.runningAdhoc("seal", ledBy(dave))
	held := deref(e.row(a.AgentID).CommissionedTokenID)
	e.tokens.set(func(f *fakeTokens) { f.gone = carol })
	refused := func(what string, err error) {
		t.Helper()
		if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeAdhocLeaderGone {
			t.Errorf("%s: %+v", what, r)
		}
	}

	refused("the renewal", errOf(e.svc.RenewToken(ctx, uuid.MustParse(a.AgentID), true, "carol")))
	if got := e.row(a.AgentID); deref(got.CommissionedTokenID) != held || got.RunState != apigen.AgentRunStateRunning.String() {
		t.Errorf("the refused renewal changed %+v", got)
	}

	// A create leaves nothing: neither in a workspace of its own nor in one that has another agent.
	for _, change := range [][]func(*agents.AdhocRequest){{ledBy(carol)}, {ledBy(carol), inWorkspace(a.Workspace.WorkspaceID)}} {
		r := agents.AdhocRequest{ProjectID: "qits", Name: "owl"}
		for _, c := range change {
			c(&r)
		}
		refused("the create", errOf(e.svc.CreateAdhoc(ctx, r)))
	}
	e.idle()
	if live, err := e.q.ListLiveAdhocAgentsByLeader(ctx, carol); err != nil || len(live) != 1 || live[0].ID.String() != a.AgentID {
		t.Errorf("live %+v %v", live, err)
	}
	if slots, err := e.q.ListActiveSlots(ctx); err != nil || len(slots) != 2 {
		t.Errorf("%d workspaces, want fox's and seal's: %v", len(slots), err)
	}

	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(carol), "fox", "", "carol"); err != nil {
		t.Fatal(err)
	}
	e.loseToken(a.AgentID)
	starts := len(e.life.adhocStarts)
	refused("the start", errOf(e.svc.StartAdhoc(ctx, agents.AdhocPerson(carol), "fox", "carol")))
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	if got := e.row(a.AgentID); got.CommissionedToken != nil || got.RunState != apigen.AgentRunStateStopped.String() || len(e.life.adhocStarts) != starts {
		t.Errorf("the refused start left %+v", got)
	}
	if l := said(logs, "level=WARN"); len(l) != 0 {
		t.Errorf("warnings %q", l)
	}
	if _, err := e.svc.RenewToken(ctx, uuid.MustParse(other.AgentID), true, "dave"); err != nil {
		t.Errorf("another leader's agent: %v", err)
	}
}
