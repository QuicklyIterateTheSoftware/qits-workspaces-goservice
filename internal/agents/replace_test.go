package agents_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// The replace of an ad-hoc workspace's container (qits-4990).

const (
	currentImage = "2026.1223.120000"
	olderDaemon  = "2026.1201.90000"
)

func newReplaceEnv(t *testing.T) *env {
	t.Helper()
	return newEnvWith(t, func(s *agents.Service) {
		adhocProject(s)
		s.ImageVersion = currentImage
	})
}

// hello is a daemon's connection to row, saying its version.
func (e *env) hello(row int64, version string) {
	e.t.Helper()
	e.daemon.setLive(row, true)
	e.svc.Listener().DaemonConnected(daemonhost.Info{WorkspaceID: row, ConnectedAt: time.Now(), DaemonVersion: version})
	e.idle()
}

// gone is the daemon of row going with its container.
func (e *env) gone(row int64) {
	e.t.Helper()
	e.daemon.setLive(row, false)
	e.svc.Listener().DaemonDisconnected(row)
	e.idle()
}

// runningOn is an ad-hoc agent started by a daemon of version.
func (e *env) runningOn(version, name string, change ...func(*agents.AdhocRequest)) agents.AdhocAgent {
	e.t.Helper()
	a := e.adhoc(name, change...)
	e.setWorkspace(a.Workspace.ID, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(a.Workspace.ID, version)
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(a.AgentID)) {
		e.t.Fatalf("not started: %+v", e.row(a.AgentID))
	}
	return e.adhocOf(a.AgentID)
}

// says is the agent's daemon reporting its state.
func (e *env) says(a agents.AdhocAgent, state string) {
	e.t.Helper()
	command := e.row(a.AgentID).CommandID
	e.sent(a.Workspace.ID, daemonproto.AgentActivity{AgentID: &a.AgentID, CommandID: command, State: &state, At: time.Now().UnixMilli()})
}

func TestAnAdhocWorkspaceSaysWhetherItsDaemonIsOutdated(t *testing.T) {
	e := newReplaceEnv(t)
	a := e.adhoc("fox")
	if w := a.Workspace; w.DaemonVersion != nil || w.ImageVersion != currentImage || w.DaemonOutdated {
		t.Fatalf("no daemon: %+v", w)
	}
	e.setWorkspace(a.Workspace.ID, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	for _, c := range []struct {
		version  string
		outdated bool
	}{{currentImage, false}, {olderDaemon, true}, {"", false}} {
		e.hello(a.Workspace.ID, c.version)
		w := e.adhocOf("fox").Workspace
		if w.DaemonOutdated != c.outdated || w.ImageVersion != currentImage || !w.DaemonConnected {
			t.Errorf("%q: %+v", c.version, w)
		}
		if c.version == "" && w.DaemonVersion != nil || c.version != "" && (w.DaemonVersion == nil || *w.DaemonVersion != c.version) {
			t.Errorf("%q: version %v", c.version, w.DaemonVersion)
		}
	}
	e.hello(a.Workspace.ID, olderDaemon)
	e.gone(a.Workspace.ID)
	if w := e.adhocOf("fox").Workspace; w.DaemonVersion != nil || w.DaemonOutdated || w.DaemonConnected {
		t.Fatalf("gone: %+v", w)
	}
	// The list says it too.
	e.hello(a.Workspace.ID, olderDaemon)
	list, err := e.svc.AdhocAgents(context.Background(), agents.AdhocPerson(alice))
	if err != nil || len(list) != 1 || !list[0].Workspace.DaemonOutdated {
		t.Fatalf("list %+v %v", list, err)
	}
}

func TestAReplaceOfACurrentDaemonIsRefused(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	a := e.runningOn(currentImage, "fox")
	e.says(a, apigen.AgentActivityStateIdle.String())
	_, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocDaemonCurrent {
		t.Fatalf("%+v", r)
	}
	// Only the leader replaces it.
	if r := refusal(t, errOf(e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(bob), a.AgentID, false, "bob")), 403); r.Code != agents.CodeAdhocNotLeader {
		t.Fatalf("bob: %+v", r)
	}
	e.gone(a.Workspace.ID)
	_, err = e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocDaemonCurrent {
		t.Fatalf("not connected: %+v", r)
	}
	if len(e.life.adhocStops) != 0 {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
}

// A minute after its turn the harness says WAITING, with no dialog open (qits-5072).
func TestAnAgentThatRestsForLongerIsReplaced(t *testing.T) {
	e := newReplaceEnv(t)
	a := e.runningOn(olderDaemon, "fox")
	e.says(a, apigen.AgentActivityStateIdle.String())
	e.notice(*a.WorkspaceRowID, uuid.MustParse(a.AgentID), apigen.AgentActivityStateWaiting.String(), ptr("Notification"), nil)
	if _, err := e.svc.ReplaceAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", false, "alice"); err != nil {
		t.Fatal(err)
	}
	if len(e.life.adhocStops) != 1 {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
}

func TestNoContainerIsReplacedInTheMiddleOfATurn(t *testing.T) {
	for name, c := range map[string]func(e *env, busy agents.AdhocAgent){
		"busy": func(e *env, a agents.AdhocAgent) { e.says(a, apigen.AgentActivityStateBusy.String()) },
		"asking": func(e *env, a agents.AdhocAgent) {
			e.notice(*a.WorkspaceRowID, uuid.MustParse(a.AgentID), apigen.AgentActivityStateWaiting.String(), ptr("Notification"), ptr(true))
		},
		"unknown": func(*env, agents.AdhocAgent) {},
		"a message on its way": func(e *env, a agents.AdhocAgent) {
			e.says(a, apigen.AgentActivityStateIdle.String())
			now := time.Now()
			e.setAgent(a.AgentID, func(r *store.AgentWorktree) {
				r.PendingText, r.SaidText, r.SaidID, r.SaidAt, r.SaidTries = ptr("hello"), ptr("hello"), ptr(uuid.New()), &now, 1
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newReplaceEnv(t)
			idle := e.runningOn(olderDaemon, "fox")
			e.says(idle, apigen.AgentActivityStateIdle.String())
			other := e.adhoc("owl", inWorkspace(idle.Workspace.WorkspaceID))
			e.pass()
			other = e.adhocOf(other.AgentID)
			c(e, other)
			_, err := e.svc.ReplaceAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", false, "alice")
			if r := refusal(t, err, 409); r.Code != agents.CodeAdhocAgentBusy || !strings.Contains(r.Message, "owl") {
				t.Fatalf("%+v", r)
			}
			if len(e.life.adhocStops) != 0 || len(e.life.adhocStarts) != 2 {
				t.Fatalf("lifecycle %+v", e.life)
			}
			if row := e.row(other.AgentID); row.StartedAt == nil || row.RunState != apigen.AgentRunStateRunning.String() {
				t.Fatalf("row %+v", row)
			}
		})
	}
}

func TestAReplaceStartsEveryRunningAgentAgainOnTheNewDaemon(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	owl := e.adhoc("owl", inWorkspace(fox.Workspace.WorkspaceID))
	crane := e.adhoc("crane", inWorkspace(fox.Workspace.WorkspaceID))
	e.pass()
	for _, a := range []agents.AdhocAgent{fox, owl, crane} {
		e.says(e.adhocOf(a.AgentID), apigen.AgentActivityStateIdle.String())
	}
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "crane", "", "alice"); err != nil {
		t.Fatal(err)
	}
	row := fox.Workspace.ID
	oldLease := *fox.Workspace.LeaseID
	starts := len(e.daemon.starts())

	got, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Workspace.LeaseID == nil || *got.Workspace.LeaseID == oldLease || got.Workspace.RuntimeStatus.String() != apigen.WorkspaceRuntimeStatusQueued.String() ||
		got.RunState.String() != apigen.AgentRunStateRunning.String() {
		t.Fatalf("answer %+v", got)
	}
	if !slices.Equal(e.life.adhocStops, []int64{row}) {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
	// The old daemon is still there until its container goes: it starts nothing, and nothing stops.
	e.pass()
	e.gone(row)
	e.pass()
	e.pass()
	if n := len(e.daemon.starts()); n != starts {
		t.Fatalf("%d starts before the new daemon", n-starts)
	}
	for _, a := range []agents.AdhocAgent{fox, owl} {
		if r := e.row(a.AgentID); r.RunState != apigen.AgentRunStateRunning.String() || r.State != apigen.AgentStateActive.String() || r.SessionID == nil {
			t.Fatalf("%s while replaced: %+v", a.Name, r)
		}
	}
	// The new container claims its lease, its daemon connects and starts each on its session.
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, currentImage)
	e.pass()
	again := e.daemon.starts()[starts:]
	if len(again) != 2 {
		t.Fatalf("starts %+v", again)
	}
	for _, s := range again {
		if s.body["sessionId"] != "session-1" || s.body["instruction"] != nil || s.body["adhoc"] != true {
			t.Fatalf("start %v", s.body)
		}
	}
	for _, a := range []agents.AdhocAgent{fox, owl} {
		v := e.adhocOf(a.AgentID)
		if v.RunState.String() != apigen.AgentRunStateRunning.String() || !e.svc.IsStarted(uuid.MustParse(a.AgentID)) || v.CommandID == nil {
			t.Fatalf("%s after: %+v", a.Name, v)
		}
		if v.Workspace.DaemonOutdated || v.Workspace.DaemonVersion == nil || *v.Workspace.DaemonVersion != currentImage {
			t.Fatalf("workspace %+v", v.Workspace)
		}
	}
	if r := e.row(crane.AgentID); r.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("crane %+v", r)
	}
}

func TestAReplaceThatFindsTheOldContainerStoppingGoesOnWhenAskedAgain(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	e.says(fox, apigen.AgentActivityStateIdle.String())
	row := fox.Workspace.ID
	stopping := &lifecycle.Refusal{Status: http.StatusConflict, Code: lifecycle.CodeStillStopping, Message: "still stopping"}
	e.life.mu.Lock()
	e.life.startErr = stopping
	e.life.mu.Unlock()
	_, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if r := refusal(t, err, 409); r.Code != lifecycle.CodeStillStopping {
		t.Fatalf("%+v", r)
	}
	e.gone(row)
	e.pass()
	if r := e.row(fox.AgentID); r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("stopped while its container is replaced: %+v", r)
	}
	e.life.mu.Lock()
	e.life.startErr = nil
	e.life.mu.Unlock()
	// No daemon is connected now, and the replace goes on all the same.
	got, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if err != nil || got.Workspace.LeaseID == nil || got.Workspace.RuntimeStatus.String() != apigen.WorkspaceRuntimeStatusQueued.String() {
		t.Fatalf("%+v %v", got, err)
	}
	if len(e.life.adhocStops) != 1 {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, currentImage)
	e.pass()
	if n := len(e.daemon.starts()); n != 2 || !e.svc.IsStarted(uuid.MustParse(fox.AgentID)) {
		t.Fatalf("%d starts", n)
	}
}

// What an agent had still to hear when its container was replaced, and what came meanwhile, the
// new daemon is given, once.
func TestAHeldNoticeReachesTheNewDaemon(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	e.says(fox, apigen.AgentActivityStateIdle.String())
	row := fox.Workspace.ID
	e.setAgent(fox.AgentID, func(r *store.AgentWorktree) { r.PendingText = ptr("the build is green") })
	if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice"); err != nil {
		t.Fatal(err)
	}
	e.gone(row)
	if _, err := e.svc.Deliver(ctx, uuid.MustParse(fox.AgentID), "the review is in", false, ""); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if turns := e.daemon.turns(); len(turns) != 0 {
		t.Fatalf("told the old daemon %q", turns)
	}
	if v := e.adhocOf("fox"); !enum.Or(v.MessageUnheard) {
		t.Fatalf("not held: %+v", v)
	}
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, currentImage)
	e.pass()
	e.pass()
	starts := e.daemon.starts()
	said := strings.Join(e.daemon.turns(), "\n") + " " + strings.TrimSpace(func() string {
		if s, ok := starts[len(starts)-1].body["instruction"].(string); ok {
			return s
		}
		return ""
	}())
	for _, text := range []string{"the build is green", "the review is in"} {
		if strings.Count(said, text) != 1 {
			t.Errorf("%q said %d times: %q", text, strings.Count(said, text), said)
		}
	}
	if len(starts) != 2 || starts[1].body["sessionId"] != "session-1" {
		t.Fatalf("starts %+v", starts)
	}
}

func TestTheOldDaemonBackForAMomentStartsNothingAfterAReplace(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	e.says(e.adhocOf(fox.AgentID), apigen.AgentActivityStateIdle.String())
	row := fox.Workspace.ID
	starts := len(e.daemon.starts())
	if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice"); err != nil {
		t.Fatal(err)
	}
	e.gone(row)
	// The old container's daemon reconnects before its lease ended: it is not the new one.
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, olderDaemon)
	e.pass()
	if n := len(e.daemon.starts()); n != starts {
		t.Fatalf("the old daemon was given %d starts", n-starts)
	}
	if r := e.row(fox.AgentID); r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("fox %+v", r)
	}
	e.gone(row)
	e.hello(row, currentImage)
	e.pass()
	if n := len(e.daemon.starts()); n != starts+1 {
		t.Fatalf("the new daemon was given %d starts", n-starts)
	}
}

// A release moves the image on while the new container is pulled: its daemon,
// the image's at the replace, is still the new one and starts them.
func TestTheNewDaemonStartsThemThoughTheImageMovedOnMeanwhile(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	e.says(fox, apigen.AgentActivityStateIdle.String())
	row := fox.Workspace.ID
	starts := len(e.daemon.starts())
	if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice"); err != nil {
		t.Fatal(err)
	}
	e.gone(row)
	e.svc.ImageVersion = "2026.1224.80000"
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, currentImage)
	e.pass()
	again := e.daemon.starts()[starts:]
	if len(again) != 1 || again[0].body["sessionId"] != "session-1" || !e.svc.IsStarted(uuid.MustParse(fox.AgentID)) {
		t.Fatalf("starts %+v", again)
	}
	if r := e.row(fox.AgentID); r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("fox %+v", r)
	}
}

// A lease that does not end leaves the agents to the daemon that runs them.
func TestAReplaceWhoseStopFailsLeavesTheAgentsRunning(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	e.says(fox, apigen.AgentActivityStateIdle.String())
	starts := len(e.daemon.starts())
	before := e.row(fox.AgentID).StartedAt
	e.life.mu.Lock()
	e.life.stopErr = &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "qits-system did not answer"}
	e.life.mu.Unlock()
	if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice"); refusal(t, err, http.StatusServiceUnavailable).Message == "" {
		t.Fatal("no refusal")
	}
	e.pass()
	e.pass()
	r := e.row(fox.AgentID)
	if r.RunState != apigen.AgentRunStateRunning.String() || r.StartedAt == nil || !r.StartedAt.Equal(*before) || !e.svc.IsStarted(uuid.MustParse(fox.AgentID)) {
		t.Fatalf("fox %+v", r)
	}
	if n := len(e.daemon.starts()); n != starts {
		t.Fatalf("%d starts on the old daemon", n-starts)
	}
	if len(e.life.adhocStarts) != 1 {
		t.Fatalf("lease starts %v", e.life.adhocStarts)
	}
}

// --- with force (qits-5151) ---------------------------------------------------------------------

const cutOff = "<q.n>(your workspace was updated while you were working: go on; what ran in the background is gone)</q.n>"

// heardSince is every text the agent's harness was given since its daemon's first starts and turns.
func (e *env) heardSince(a agents.AdhocAgent, starts, turns int) string {
	e.t.Helper()
	var out []string
	for _, s := range e.daemon.starts()[starts:] {
		if text, ok := s.body["instruction"].(string); ok && s.body["agentId"] == a.AgentID {
			out = append(out, text)
		}
	}
	for _, c := range e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbTurn)[turns:] {
		if strings.Contains(c.path, a.AgentID) {
			out = append(out, c.body["text"].(string))
		}
	}
	return strings.Join(out, "\n")
}

// newContainer is the next container of row, with a daemon of the current image.
func (e *env) newContainer(row int64) {
	e.t.Helper()
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.hello(row, currentImage)
	e.pass()
	e.pass()
	e.pass()
}

func TestAForcedReplaceTellsOnlyTheAgentWhoseTurnItCutOff(t *testing.T) {
	e := newReplaceEnv(t)
	ctx := context.Background()
	fox := e.runningOn(olderDaemon, "fox")
	row := fox.Workspace.ID
	in := inWorkspace(fox.Workspace.WorkspaceID)
	named := map[string]agents.AdhocAgent{"fox": fox}
	for _, name := range []string{"owl", "crane", "heron", "mole"} {
		named[name] = e.adhoc(name, in)
	}
	e.pass()
	for name := range named {
		named[name] = e.adhocOf(named[name].AgentID)
	}
	e.says(named["fox"], apigen.AgentActivityStateIdle.String())
	e.says(named["owl"], apigen.AgentActivityStateBusy.String())
	e.notice(row, uuid.MustParse(named["crane"].AgentID), apigen.AgentActivityStateWaiting.String(), ptr("Notification"), ptr(true))
	e.says(named["heron"], apigen.AgentActivityStateBusy.String())
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "heron", "", "alice"); err != nil {
		t.Fatal(err)
	}
	// The mole rests, but its own background work runs.
	state, mole := apigen.AgentActivityStateIdle.String(), named["mole"]
	e.sent(row, daemonproto.AgentActivity{AgentID: &mole.AgentID, CommandID: e.row(mole.AgentID).CommandID, State: &state,
		At: time.Now().UnixMilli(), BackgroundWork: ptr(true)})

	if r := refusal(t, errOf(e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(bob), fox.AgentID, true, "bob")), 403); r.Code != agents.CodeAdhocNotLeader {
		t.Fatalf("bob: %+v", r)
	}
	if r := refusal(t, errOf(e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")), 409); r.Code != agents.CodeAdhocAgentBusy {
		t.Fatalf("without force: %+v", r)
	}
	starts, turns := len(e.daemon.starts()), len(e.daemon.turns())
	if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", true, "alice"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	e.gone(row)
	e.pass()
	if n, m := len(e.daemon.starts()), len(e.daemon.turns()); n != starts || m != turns {
		t.Fatalf("the old daemon was given %d starts and %d turns", n-starts, m-turns)
	}
	e.newContainer(row)
	if n := len(e.daemon.starts()); n != starts+4 {
		t.Fatalf("%d starts", n-starts)
	}
	for name, want := range map[string]string{"fox": "", "owl": cutOff, "crane": "", "heron": "", "mole": cutOff} {
		if got := e.heardSince(named[name], starts, turns); got != want {
			t.Errorf("%s heard %q", name, got)
		}
		run := apigen.AgentRunStateRunning.String()
		if name == "heron" {
			run = apigen.AgentRunStateStopped.String()
		}
		if r := e.row(named[name].AgentID); r.RunState != run || r.PendingText != nil {
			t.Errorf("%s: %s, pending %v", name, r.RunState, r.PendingText)
		}
	}
}

func TestAForcedReplaceOfACurrentDaemonIsRefused(t *testing.T) {
	e := newReplaceEnv(t)
	a := e.runningOn(currentImage, "fox")
	e.says(a, apigen.AgentActivityStateBusy.String())
	if r := refusal(t, errOf(e.svc.ReplaceAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", true, "alice")), 409); r.Code != agents.CodeAdhocDaemonCurrent {
		t.Fatalf("%+v", r)
	}
	if len(e.life.adhocStops) != 0 {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
}

// What waited for the agent, on its way or not, reaches it with the word of the update, each once,
// also when the replace is asked again while the old container stops.
func TestAForcedReplaceLosesNoMessageAndSaysItsOwnOnce(t *testing.T) {
	for name, onItsWay := range map[string]bool{"not said yet": false, "on its way": true} {
		t.Run(name, func(t *testing.T) {
			e := newReplaceEnv(t)
			ctx := context.Background()
			fox := e.runningOn(olderDaemon, "fox")
			row := fox.Workspace.ID
			e.says(fox, apigen.AgentActivityStateBusy.String())
			now := time.Now()
			e.setAgent(fox.AgentID, func(r *store.AgentWorktree) {
				r.PendingText = ptr("the build is green")
				if onItsWay {
					r.SaidText, r.SaidID, r.SaidAt, r.SaidFirstAt, r.SaidTries = r.PendingText, ptr(uuid.New()), &now, &now, 1
				}
			})
			starts, turns := len(e.daemon.starts()), len(e.daemon.turns())
			e.life.mu.Lock()
			e.life.startErr = &lifecycle.Refusal{Status: http.StatusConflict, Code: lifecycle.CodeStillStopping, Message: "still stopping"}
			e.life.mu.Unlock()
			for range 3 {
				if r := refusal(t, errOf(e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", true, "alice")), 409); r.Code != lifecycle.CodeStillStopping {
					t.Fatalf("%+v", r)
				}
				e.pass()
			}
			e.gone(row)
			e.life.mu.Lock()
			e.life.startErr = nil
			e.life.mu.Unlock()
			if _, err := e.svc.ReplaceAdhoc(ctx, agents.AdhocPerson(alice), "fox", true, "alice"); err != nil {
				t.Fatal(err)
			}
			e.newContainer(row)
			got := e.heardSince(fox, starts, turns)
			for _, text := range []string{"the build is green", cutOff} {
				if strings.Count(got, text) != 1 {
					t.Errorf("%q in %q", text, got)
				}
			}
			if r := e.row(fox.AgentID); r.PendingText != nil {
				t.Errorf("left %q", *r.PendingText)
			}
		})
	}
}

// A lease that does not end cuts nothing off, so nobody is told to go on.
func TestAForcedReplaceWhoseStopFailsTellsNobody(t *testing.T) {
	e := newReplaceEnv(t)
	fox := e.runningOn(olderDaemon, "fox")
	e.says(fox, apigen.AgentActivityStateBusy.String())
	e.life.mu.Lock()
	e.life.stopErr = &lifecycle.Refusal{Status: http.StatusServiceUnavailable, Message: "qits-system did not answer"}
	e.life.mu.Unlock()
	refusal(t, errOf(e.svc.ReplaceAdhoc(context.Background(), agents.AdhocPerson(alice), "fox", true, "alice")), http.StatusServiceUnavailable)
	e.pass()
	if r := e.row(fox.AgentID); r.PendingText != nil || r.StartedAt == nil {
		t.Fatalf("%+v", r)
	}
}
