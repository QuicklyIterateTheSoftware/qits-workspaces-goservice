package agents_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java AgentServiceTest: dispatch, placement and the phases.

func TestARegularAgentQueuesWhileALeaseWaitsAndARepressAnswersIt(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	first := e.dispatch("w-queued", "go")
	if !first.Fresh || first.AgentLaunch.String() != apigen.AgentLaunchQueued.String() || first.Agent.WorkspaceRowID != nil ||
		first.Agent.RunState.String() != apigen.AgentRunStateQueued.String() || first.Agent.Slot.String() != "QUEUED" {
		t.Fatalf("a lease waits already: %+v", first)
	}
	var refs []string
	_ = json.Unmarshal([]byte(*e.row(first.Agent.AgentID).GitRefs), &refs)
	if !slices.Equal(refs, []string{"refs/heads/ticket/w-queued", "refs/heads/ticket/w-queued-*"}) {
		t.Fatalf("git refs %v", refs)
	}
	again := e.dispatch("w-queued", "go")
	if again.Fresh || again.Agent.AgentID != first.Agent.AgentID {
		t.Fatalf("a repress: %+v", again)
	}
}

func TestAQueuedAgentReadsQueuedSinceItWasQueued(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	d := e.dispatch("w-phase-queued", "go")
	row := e.row(d.Agent.AgentID)
	if row.RunState != apigen.AgentRunStateQueued.String() || row.QueuedAt == nil || !row.QueuedAt.Equal(row.CreatedAt) || row.PlacedAt != nil {
		t.Fatalf("row %+v", row)
	}
	if d.Agent.Phase == nil || d.Agent.Phase.String() != "QUEUED" || !d.Agent.PhaseSince.Equal(*row.QueuedAt) || d.Agent.PhaseDetail != nil {
		t.Fatalf("phase %v %v %v", d.Agent.Phase, d.Agent.PhaseSince, d.Agent.PhaseDetail)
	}
}

func phase(a agents.Agent) string {
	if a.Phase == nil {
		return ""
	}
	return a.Phase.String()
}

func TestAnAgentsPhaseTimesFollowItsPlacementStartStopAndRequeue(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dispatchedAt := time.Now()
	d := e.dispatch("w-phase", "go")
	id := uuid.MustParse(d.Agent.AgentID)
	slot := *d.Agent.WorkspaceRowID
	placed := e.row(d.Agent.AgentID)
	if placed.RunState != apigen.AgentRunStateRunning.String() || placed.PlacedAt == nil || placed.PlacedAt.Before(dispatchedAt) || placed.StartedAt != nil {
		t.Fatalf("placed %+v", placed)
	}
	if got, _ := e.svc.Get(ctx, id); phase(got) != "PROVISIONING" || !got.PhaseSince.Equal(*placed.PlacedAt) {
		t.Fatalf("no daemon yet: %s", phase(got))
	}
	e.up(slot)
	list, _ := e.svc.List(ctx, ptr("w-phase"), nil, ptr(apigen.AgentStateActive.String()), "")
	if len(list) != 1 || list[0].RunState.String() != apigen.AgentRunStateRunning.String() || list[0].Activity != nil || phase(list[0]) != "STARTING" ||
		list[0].Slot.String() != "HELD" {
		t.Fatalf("starting: %+v", list)
	}
	e.pass()
	started := e.row(d.Agent.AgentID)
	if !e.svc.IsStarted(id) || started.StartedAt == nil || !started.PlacedAt.Equal(*placed.PlacedAt) {
		t.Fatalf("started %+v", started)
	}
	if got, _ := e.svc.Get(ctx, id); phase(got) != "READY" || !got.PhaseSince.Equal(*started.StartedAt) {
		t.Fatalf("ready: %s", phase(got))
	}
	stopped, err := e.svc.Stop(ctx, id, "alice")
	if err != nil || stopped.Phase != nil || stopped.PhaseSince != nil {
		t.Fatalf("stopped %+v %v", stopped, err)
	}
	if r := e.row(d.Agent.AgentID); r.PlacedAt != nil || r.StartedAt != nil {
		t.Fatal("a stop takes the placement and the start")
	}
	e.idle()
	promptedAt := time.Now()
	if _, err := e.svc.Deliver(ctx, id, "carry on", false, "alice"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	resumed := e.row(d.Agent.AgentID)
	if resumed.RunState != apigen.AgentRunStateRunning.String() || resumed.PlacedAt == nil || resumed.PlacedAt.Before(promptedAt) ||
		resumed.StartedAt == nil || resumed.StartedAt.Before(promptedAt) {
		t.Fatalf("resumed %+v", resumed)
	}
	goneAt := time.Now()
	e.setWorkspace(slot, func(w *store.Workspace) { w.Status = apigen.WorkspaceStatusAbandoned.String() })
	e.leaseWaits()
	e.pass()
	requeued := e.row(d.Agent.AgentID)
	if requeued.WorkspaceID != nil || requeued.StartedAt != nil || requeued.PlacedAt != nil || requeued.QueuedAt.Before(goneAt) ||
		requeued.RunState != apigen.AgentRunStateQueued.String() {
		t.Fatalf("requeued %+v", requeued)
	}
	if got, _ := e.svc.Get(ctx, id); phase(got) != "QUEUED" || !got.PhaseSince.Equal(*requeued.QueuedAt) {
		t.Fatalf("queued again: %s", phase(got))
	}
	if !slices.Contains(e.events(), agents.EventRequeued) {
		t.Fatalf("no AgentRequeued: %v", e.events())
	}
}

func TestAnAgentNeedsAWorkItemAndABranchOtherThanTheDefault(t *testing.T) {
	e := newEnv(t)
	if _, err := e.dispatchErr(" ", ""); err == nil {
		t.Fatal("a blank work item")
	} else {
		refusal(t, err, http.StatusBadRequest)
	}
	_, err := e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: repoID, WrapperBranch: "main", WorkID: "w-main"})
	refusal(t, err, http.StatusBadRequest)
	_, err = e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: "nope", WrapperBranch: "ticket/x", WorkID: "x"})
	refusal(t, err, http.StatusNotFound)
	_, err = e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: repoID, WrapperBranch: "ticket/x", WorkID: "x", Harness: "GPT"})
	refusal(t, err, http.StatusBadRequest)
}

// qits-3344 review: a work item's agent in another repository is never the
// answer to a dispatch naming this one; an OBSOLETE one there is not revived.
func TestADispatchNeverReachesTheItemsAgentInAnotherRepository(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	other, err := e.svc.Dispatch(context.Background(), agents.Request{RepositoryID: "other", WrapperBranch: "ticket/w-x", WorkID: "w-x"})
	if err != nil {
		t.Fatal(err)
	}
	e.idle()
	_, err = e.dispatchErr("w-x", "go")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeOtherRepository {
		t.Fatalf("code %s", r.Code)
	}
	e.setAgent(other.Agent.AgentID, func(a *store.AgentWorktree) { a.State = apigen.AgentStateObsolete.String() })
	d := e.dispatch("w-x", "go")
	if !d.Fresh || d.Agent.AgentID == other.Agent.AgentID || e.row(other.Agent.AgentID).State != apigen.AgentStateObsolete.String() {
		t.Fatalf("the obsolete agent of another repository was revived: %+v", d)
	}
}

func TestAStartCarriesTheAgentsOwnCommitIdentityAndItsToken(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-identity", "go")
	starts := e.daemon.starts()
	if len(starts) != 1 {
		t.Fatalf("%d starts", len(starts))
	}
	env, _ := starts[0].body["env"].(map[string]any)
	if env["GIT_AUTHOR_EMAIL"] != "agent-"+id+"@qits.example.test" || env["GIT_COMMITTER_EMAIL"] != "agent-"+id+"@qits.example.test" {
		t.Fatalf("env %v", env)
	}
	if !strings.Contains(fmtEnv(env), "secret-"+id) {
		t.Fatalf("the agent's token is not handed over: %v", env)
	}
	if starts[0].body["instruction"] != "go" || starts[0].body["surface"] != "ticket.dispatch" || starts[0].body["mode"] != "INTERACTIVE" {
		t.Fatalf("start %v", starts[0].body)
	}
	if _, ok := starts[0].body["agentConfig"]; ok {
		t.Fatal("no agentConfig while its properties are blank")
	}
	if r := e.row(id); r.PendingText != nil || r.CommandID == nil || r.SessionID == nil || *r.SessionID != "session-1" {
		t.Fatalf("row %+v", r)
	}
	if !slices.Contains(e.events(), agents.EventStarted) || !slices.Contains(e.events(), agents.EventPlaced) {
		t.Fatalf("events %v", e.events())
	}
}

func fmtEnv(env map[string]any) string {
	raw, _ := json.Marshal(env)
	return string(raw)
}

func TestAStartCarriesTheAgentConfigWhenBothPropertiesAreSet(t *testing.T) {
	e := newEnv(t, func(c *configAgents) {
		c.AgentConfigRepositoryID, c.AgentConfigRepositoryPath = "cfg", "/config"
	})
	e.placed("w-config", "go")
	cfg, _ := e.daemon.starts()[0].body["agentConfig"].(map[string]any)
	if cfg["repositoryId"] != "cfg" || cfg["repositoryPath"] != "/config" {
		t.Fatalf("agentConfig %v", cfg)
	}
	e2 := newEnv(t, func(c *configAgents) { c.AgentConfigRepositoryID = "cfg" })
	e2.placed("w-config-half", "go")
	if _, ok := e2.daemon.starts()[0].body["agentConfig"]; ok {
		t.Fatal("one property alone sends nothing")
	}
}

func TestADeliveryReachesARunningAgentAtItsNextTurn(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-deliver", "go")
	d, err := e.svc.DeliverToWork(context.Background(), "w-deliver", "more", false)
	if err != nil || !d.Delivered || *d.AgentID != id {
		t.Fatalf("delivery %+v %v", d, err)
	}
	e.pass()
	if turns := e.daemon.turns(); !slices.Equal(turns, []string{"more"}) {
		t.Fatalf("turns %v", turns)
	}
	if e.row(id).PendingText != nil {
		t.Fatal("the said turn is cleared")
	}
}

func TestADeliveryForAnItemNobodyWorksOnSaysSoAndCreatesNothing(t *testing.T) {
	e := newEnv(t)
	d, err := e.svc.DeliverToWork(context.Background(), "w-nobody", "hello", false)
	if err != nil || d.Delivered || d.AgentID != nil || !strings.Contains(d.Detail, "No agent works on work item w-nobody") {
		t.Fatalf("%+v %v", d, err)
	}
	if list, _ := e.svc.List(context.Background(), ptr("w-nobody"), nil, nil, ""); len(list) != 0 {
		t.Fatal("an agent was created")
	}
}

func TestARemovedAgentHearsNothing(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	d := e.dispatch("w-removed", "go")
	id := uuid.MustParse(d.Agent.AgentID)
	if _, err := e.svc.Discard(context.Background(), id, true, "alice"); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Deliver(context.Background(), id, "hello", false, "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeRemoved {
		t.Fatalf("code %s", r.Code)
	}
}

func TestAStoppedAgentIsLeftAloneByTheSchedulerAndAPromptStartsItAgain(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, slot := e.placed("w-stopped", "go")
	if _, err := e.svc.Stop(ctx, uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	if len(e.daemon.callsTo(http.MethodPost, "/yield")) != 1 {
		t.Fatal("a stop stops the harness")
	}
	e.daemon.forget()
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || len(e.daemon.starts()) != 0 {
		t.Fatalf("the scheduler touched a stopped agent: %+v", r)
	}
	if !slices.Contains(e.events(), agents.EventStopped) {
		t.Fatalf("events %v", e.events())
	}
	d, err := e.svc.Deliver(ctx, uuid.MustParse(id), "go on", false, "alice")
	if err != nil || !d.Resumed {
		t.Fatalf("prompt %+v %v", d, err)
	}
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() || *r.WorkspaceID != slot || len(e.daemon.starts()) != 1 {
		t.Fatalf("not started again: %+v", r)
	}
}

func TestAMachineDeliveryLeavesAStoppedAgentStopped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-machine", "go")
	_, _ = e.svc.Stop(ctx, uuid.MustParse(id), "alice")
	d, err := e.svc.DeliverToWork(ctx, "w-machine", "news", false)
	if err != nil || !d.Delivered || !strings.Contains(d.Detail, "STOPPED") {
		t.Fatalf("%+v %v", d, err)
	}
	if r := e.row(id); r.RunState != apigen.AgentRunStateStopped.String() || r.PendingText == nil || *r.PendingText != "news" {
		t.Fatalf("row %+v", r)
	}
}

func TestADispatchOfAStoppedAgentsItemStartsItAgainWithEveryWaitingTurn(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-restart-dispatch", "go")
	_, _ = e.svc.Stop(ctx, uuid.MustParse(id), "alice")
	_, _ = e.svc.DeliverToWork(ctx, "w-restart-dispatch", "first", false)
	e.daemon.forget()
	d := e.dispatch("w-restart-dispatch", "second")
	if d.Fresh || d.Agent.AgentID != id {
		t.Fatalf("%+v", d)
	}
	e.pass()
	if r := e.row(id); r.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("row %+v", r)
	}
	said := strings.Join(append(e.daemon.turns(), startInstructions(e)...), "\n")
	if !strings.Contains(said, "first") || !strings.Contains(said, "second") {
		t.Fatalf("said %q", said)
	}
}

func startInstructions(e *env) []string {
	var out []string
	for _, c := range e.daemon.starts() {
		if s, ok := c.body["instruction"].(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestADispatchOfAnAgentStoppedWhileQueuedQueuesItAgain(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	d := e.dispatch("w-stop-queued", "go")
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(d.Agent.AgentID), "alice"); err != nil {
		t.Fatal(err)
	}
	again := e.dispatch("w-stop-queued", "")
	if again.AgentLaunch.String() != apigen.AgentLaunchQueued.String() || e.row(d.Agent.AgentID).RunState != apigen.AgentRunStateQueued.String() {
		t.Fatalf("%+v", again)
	}
}

func TestAStopWithNoDaemonAnsweringStillStops(t *testing.T) {
	e := newEnv(t)
	id, slot := e.placed("w-stop-dead", "go")
	e.daemon.setLive(slot, false)
	if _, err := e.svc.Stop(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	if e.row(id).RunState != apigen.AgentRunStateStopped.String() {
		t.Fatal("not stopped")
	}
}

func TestARestartOfARunningAgentStartsItsHarnessAgainOnItsSession(t *testing.T) {
	e := newEnv(t)
	id, _ := e.placed("w-restart", "go")
	e.daemon.forget()
	if _, err := e.svc.Restart(context.Background(), uuid.MustParse(id), "alice"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	starts := e.daemon.starts()
	if len(starts) == 0 || starts[len(starts)-1].body["sessionId"] != "session-1" {
		t.Fatalf("starts %v", starts)
	}
}

// placedOn places an agent while a lease waits elsewhere: on a slot made
// for it by hand.
func (e *env) placedOn(t *testing.T, workID string) (string, int64) {
	t.Helper()
	slot := e.slot(apigen.WorkspaceRuntimeStatusRunning.String())
	e.daemon.setLive(slot, true)
	d := e.dispatch(workID, "go")
	if d.Agent.WorkspaceRowID == nil || *d.Agent.WorkspaceRowID != slot {
		t.Fatalf("not placed on the empty slot %d: %+v", slot, d.Agent)
	}
	e.pass()
	return d.Agent.AgentID, slot
}

func TestAnInterruptReachesARunningHarnessAndNeverChangesItsRunState(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	id, _ := e.placed("w-interrupt", "go")
	i, err := e.svc.Interrupt(ctx, uuid.MustParse(id), "alice")
	if err != nil || !i.Interrupted {
		t.Fatalf("%+v %v", i, err)
	}
	if e.row(id).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatal("the run state moved")
	}
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/interrupt") {
			return answer(404, `{"message":"No such endpoint"}`), nil
		}
		return nil, nil
	})
	_, err = e.svc.Interrupt(ctx, uuid.MustParse(id), "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeNotInterruptible {
		t.Fatalf("an old daemon: %s", r.Code)
	}
	e.leaseWaits()
	q := e.dispatch("w-interrupt-queued", "go")
	_, err = e.svc.Interrupt(ctx, uuid.MustParse(q.Agent.AgentID), "alice")
	if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeNotStarted && r.Code != agents.CodeNotRunning {
		t.Fatalf("a queued agent: %s", r.Code)
	}
}

// TestADispatchResolvesTheWrapperRepositoryAtTheGithost (qits-3839): every
// dispatch provisions its workspace on the project's wrapper (archetype
// PROJECT), and the repository rows live at the githost, not at qits-projects,
// which answers 404 for every one of them since it left them (epic qits-3368).
// The real client reads the wrapper's row from a githost that holds it.
func TestADispatchResolvesTheWrapperRepositoryAtTheGithost(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	paths := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(asked) }
	githost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Path)
		mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/githost/api/repository-records/"+repoID {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"repository":{"id":"`+repoID+`","name":"qits-qits","mainBranch":"main",`+
			`"archetype":"PROJECT","component":null,"projectId":"`+projectID+`","projectSlug":"qits","archived":false,`+
			`"names":["qits-qits"],"namesRevision":0}}`)
	}))
	t.Cleanup(githost.Close)
	e := newEnvReading(t, &lifecycle.RepositoryClient{URL: githost.URL, HTTP: githost.Client(),
		ProjectID: func(_ context.Context, slug string) (string, bool, error) { return projectID, slug == "qits", nil }})
	d, err := e.dispatchErr("w-wrapper", "go")
	if err != nil {
		t.Fatalf("the dispatch onto the wrapper: %v (asked %v)", err, paths())
	}
	e.idle()
	if !d.Fresh || *e.row(d.Agent.AgentID).RepositoryID != repoID {
		t.Fatalf("dispatch %+v", d)
	}
	if !slices.Contains(paths(), "/githost/api/repository-records/"+repoID) {
		t.Fatalf("the githost was asked %v", paths())
	}
}

// unread is the error of an answer whose status arrived and whose body did not.
func unread(status int) error {
	return &daemonhost.Unread{Method: "POST", Path: daemonhost.AgentWorktrees, Status: status, Err: io.ErrUnexpectedEOF}
}

// A 2xx to a start that cannot be read is not started, but the harness may run by then: the
// agent keeps its slot, the reason is on its row, and the next pass asks the same daemon again,
// which attaches. What the harness was started with is not said to it twice (qits-4372).
func TestAStartWhoseAnswerCannotBeReadIsAskedAgainAndAttached(t *testing.T) {
	cases := map[string]func() (*daemonhostAnswer, error){
		"cut":       func() (*daemonhostAnswer, error) { return answer(200, `{"commandId":"cmd-9","sess`), nil },
		"empty":     func() (*daemonhostAnswer, error) { return answer(200, ``), nil },
		"wrong":     func() (*daemonhostAnswer, error) { return answer(200, `{"commandId":7}`), nil },
		"not whole": func() (*daemonhostAnswer, error) { return nil, unread(200) },
	}
	for name, first := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			d := e.dispatch("w-unread", "go")
			id, slot := d.Agent.AgentID, *d.Agent.WorkspaceRowID
			n := 0
			e.daemon.on(func(c call) (*daemonhostAnswer, error) {
				if c.path != daemonhost.AgentWorktrees {
					return nil, nil
				}
				if n++; n == 1 {
					return first()
				}
				return answer(200, `{"commandId":"cmd-9","sessionId":"session-9","launched":false}`), nil
			})
			e.up(slot)
			e.svc.Reconcile(context.Background())
			row := e.row(id)
			if e.svc.IsStarted(uuid.MustParse(id)) || row.CommandID != nil || row.PendingText == nil {
				t.Fatalf("counted as started: %+v", row)
			}
			if row.StartedWorkspaceID == nil || *row.StartedWorkspaceID != slot || row.RunState != apigen.AgentRunStateRunning.String() {
				t.Fatalf("its worktree is not known: %+v", row)
			}
			if row.StartRefusal == nil || !strings.Contains(*row.StartRefusal, "could not be read") {
				t.Fatalf("no reason: %+v", row.StartRefusal)
			}
			e.pass()
			// The launch prompt.
			e.svc.Listener().DaemonFrame(slot, daemonproto.AgentActivity{CommandID: ptr("cmd-9"), State: ptr(apigen.AgentActivityStateBusy.String()),
				HookEvent: ptr("UserPromptSubmit"), At: time.Now().UnixMilli(), AgentID: ptr(id), AwaitingInput: ptr(false)})
			e.idle()
			row = e.row(id)
			if !e.svc.IsStarted(uuid.MustParse(id)) || *row.CommandID != "cmd-9" || *row.SessionID != "session-9" ||
				row.StartRefusal != nil || row.PendingText != nil || *row.WorkspaceID != slot {
				t.Fatalf("not attached: %+v", row)
			}
			e.pass()
			if starts := e.daemon.starts(); len(starts) != 2 || starts[1].row != slot || len(e.daemon.turns()) != 0 {
				t.Fatalf("starts %v, turns %v", starts, e.daemon.turns())
			}
		})
	}
}

// A harness that ran before the unread start was attached to by it, so it has not heard the
// turn; and what was added after the unread start is never lost.
func TestATurnTheHarnessDidNotHearIsSaidAfterAnUnreadStart(t *testing.T) {
	for name, c := range map[string]struct {
		unread              bool
		command, more, said string
	}{
		"attached before": {true, "cmd-old", "", "next"},
		"added to":        {true, "cmd-new", "next\n\nmore", "more"},
		// The service restarted and does not know what that harness was asked.
		"unknown harness": {false, "cmd-new", "", "next"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id, slot := e.placed("w-heard", "go")
			e.setAgent(id, func(a *store.AgentWorktree) { a.CommandID, a.PendingText = ptr("cmd-old"), ptr("next") })
			n := 0
			e.daemon.on(func(k call) (*daemonhostAnswer, error) {
				if k.path != daemonhost.AgentWorktrees {
					return nil, nil
				}
				if n++; n == 1 && c.unread {
					return nil, unread(200)
				}
				return answer(200, `{"commandId":"`+c.command+`","launched":false}`), nil
			})
			e.svc.Listener().DaemonDisconnected(slot) // it is no longer known as started
			e.idle()
			if n != 1 {
				t.Fatalf("%d starts", n)
			}
			if c.more != "" {
				e.setAgent(id, func(a *store.AgentWorktree) { a.PendingText = ptr(c.more) })
			}
			e.pass()
			if c.more != "" {
				// The launch prompt of the harness that the unread start launched.
				e.frame(slot, id, apigen.AgentActivityStateBusy.String(), "UserPromptSubmit", ptr(false))
				e.frame(slot, id, apigen.AgentActivityStateIdle.String(), "Stop", ptr(true))
			}
			e.pass()
			if turns := e.daemon.turns(); !slices.Equal(turns, []string{c.said}) {
				t.Fatalf("turns %q", turns)
			}
		})
	}
}

// An agent stopped while its start is on its way has its harness stopped, also when the start's
// answer cannot be read.
func TestAnAgentStoppedDuringAnUnreadStartIsYielded(t *testing.T) {
	e := newEnv(t)
	d := e.dispatch("w-stopped-unread", "go")
	id := d.Agent.AgentID
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if c.path != daemonhost.AgentWorktrees {
			return nil, nil
		}
		e.setAgent(id, func(a *store.AgentWorktree) { a.RunState = apigen.AgentRunStateStopped.String() })
		return nil, unread(200)
	})
	e.up(*d.Agent.WorkspaceRowID)
	e.pass()
	if n := len(e.daemon.callsTo(http.MethodPost, "/"+daemonhost.VerbYield)); n != 1 {
		t.Fatalf("%d yields", n)
	}
}

// Another status whose body cannot be read is what its status says: refused, with the reason.
func TestARefusedStartThatCannotBeReadIsRefused(t *testing.T) {
	d := newDaemon()
	d.setLive(1, true)
	for status, want := range map[int]daemonhost.Outcome{400: daemonhost.OutcomeRefused, 409: daemonhost.OutcomeRefused,
		500: daemonhost.OutcomeUnreachable} {
		d.on(func(call) (*daemonhostAnswer, error) { return nil, unread(status) })
		got, detail := agents.NewDaemonClient(d).Start(context.Background(), 1, agents.StartRequest{AgentID: uuid.NewString()})
		if got != want || !strings.Contains(detail, "could not be read") {
			t.Errorf("%d: %s %q", status, got, detail)
		}
	}
}

// A turn, a yield or an interrupt is done when the daemon said so, whatever became of the body.
func TestAnUnreadBodyDoesNotUndoWhatTheStatusSays(t *testing.T) {
	d := newDaemon()
	d.setLive(1, true)
	d.on(func(call) (*daemonhostAnswer, error) { return nil, unread(200) })
	c, ctx, id := agents.NewDaemonClient(d), context.Background(), uuid.New()
	interrupted, _ := c.Interrupt(ctx, 1, id)
	for name, got := range map[string]daemonhost.Outcome{"turn": c.Turn(ctx, 1, id, "hi"), "yield": c.Yield(ctx, 1, id),
		"interrupt": interrupted, "remove": c.Remove(ctx, 1, id, false)} {
		if got != daemonhost.OutcomeOK {
			t.Errorf("%s: %s", name, got)
		}
	}
	d.on(func(call) (*daemonhostAnswer, error) { return nil, unread(409) })
	if got := c.Remove(ctx, 1, id, false); got != daemonhost.OutcomeUnreachable {
		t.Errorf("a removal refused for a reason nobody read: %s", got)
	}
}

func TestDiscardOnRemovedStandingAgentChecksOrForcesWorkspaceRemoval(t *testing.T) {
	ctx := context.Background()

	t.Run("stopped workspace refuses without force and deletes with force", func(t *testing.T) {
		e, sp, sa, slot := retiredStandingFixture(t)
		e.daemon.setLive(slot, false)
		e.setWorkspace(slot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String() })

		sp.mu.Lock()
		sp.projects[0].StandingAgents = nil
		sp.mu.Unlock()
		e.svc.ReconcileStandingAgents(ctx)
		e.idle()

		// Without force: refuses 409 AGENT_DAEMON_UNREACHABLE.
		_, err := e.svc.Discard(ctx, sa.ID, false, "alice")
		if r := refusal(t, err, http.StatusConflict); r.Code != agents.CodeUnreachable {
			t.Fatalf("expected AGENT_DAEMON_UNREACHABLE, got %+v", r)
		}
		if e.workspace(slot).Status != apigen.WorkspaceStatusActive.String() {
			t.Fatal("workspace was discarded despite 409 refusal")
		}

		// With force: deletes workspace and announces removal.
		got, err := e.svc.Discard(ctx, sa.ID, true, "alice")
		if err != nil || got.State.String() != apigen.AgentStateRemoved.String() {
			t.Fatalf("forced discard failed: %+v %v", got, err)
		}
		if e.workspace(slot).Status != apigen.WorkspaceStatusAbandoned.String() {
			t.Fatalf("workspace %d was not discarded on force", slot)
		}
		var announced []string
		e.life.read(func(f *fakeLife) { announced = append([]string(nil), f.removed...) })
		if !slices.Contains(announced, itoa(slot)+":"+lifecycle.RemovedNoAgentLeft) {
			t.Fatalf("missing WorkspaceRemoved announcement: %v", announced)
		}

		// Idempotent once workspace is gone.
		if again, err := e.svc.Discard(ctx, sa.ID, false, "alice"); err != nil || again.State.String() != apigen.AgentStateRemoved.String() {
			t.Fatalf("second discard not idempotent: %+v %v", again, err)
		}
	})

	t.Run("live daemon refuses dirty, busy, or non-whole and deletes clean", func(t *testing.T) {
		e, _, sa, slot := retiredStandingFixture(t)
		// Mark agent REMOVED directly while keeping daemon live (e.g. retired before cleanup pass).
		e.setAgent(sa.ID.String(), func(a *store.AgentWorktree) {
			a.State = apigen.AgentStateRemoved.String()
			a.RunState = apigen.AgentRunStateStopped.String()
		})

		// Dirty -> 409 AGENT_HAS_LEFTOVER_WORK.
		e.cleanupAnswers(`{"clean":false,"dirty":["qits-ci-service"],"whole":true}`)
		if _, err := e.svc.Discard(ctx, sa.ID, false, "alice"); refusal(t, err, http.StatusConflict).Code != agents.CodeLeftoverWork {
			t.Fatalf("expected AGENT_HAS_LEFTOVER_WORK, got %v", err)
		}

		// Busy -> 409 AGENT_BUSY.
		e.cleanupAnswers(`{"clean":false,"busy":true}`)
		if _, err := e.svc.Discard(ctx, sa.ID, false, "alice"); refusal(t, err, http.StatusConflict).Code != agents.CodeBusy {
			t.Fatalf("expected AGENT_BUSY, got %v", err)
		}

		// Pre-qits-5499 daemon (whole=false) -> 409 AGENT_DAEMON_UNREACHABLE.
		e.cleanupAnswers(`{"clean":true,"whole":false}`)
		if _, err := e.svc.Discard(ctx, sa.ID, false, "alice"); refusal(t, err, http.StatusConflict).Code != agents.CodeUnreachable {
			t.Fatalf("expected AGENT_DAEMON_UNREACHABLE on whole=false, got %v", err)
		}

		// Clean + whole=true -> succeeds and discards workspace.
		e.cleanupAnswers(`{"clean":true,"dirty":[],"unpushed":[],"inRelease":[],"whole":true}`)
		got, err := e.svc.Discard(ctx, sa.ID, false, "alice")
		if err != nil || got.State.String() != apigen.AgentStateRemoved.String() {
			t.Fatalf("clean discard failed: %+v %v", got, err)
		}
		if e.workspace(slot).Status != apigen.WorkspaceStatusAbandoned.String() {
			t.Fatalf("clean standing workspace %d was not discarded", slot)
		}
	})

	t.Run("force discard on ACTIVE standing agent also removes its workspace", func(t *testing.T) {
		e, _, sa, slot := retiredStandingFixture(t)
		e.daemon.setLive(slot, false) // unreachable daemon must not block force discard

		got, err := e.svc.Discard(ctx, sa.ID, true, "alice")
		if err != nil || got.State.String() != apigen.AgentStateRemoved.String() {
			t.Fatalf("force discard of ACTIVE standing agent failed: %+v %v", got, err)
		}
		if e.workspace(slot).Status != apigen.WorkspaceStatusAbandoned.String() {
			t.Fatalf("force discard of ACTIVE standing agent left workspace %d active", slot)
		}
	})
}
