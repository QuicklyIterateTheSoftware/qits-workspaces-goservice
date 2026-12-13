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
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

// Ported from Java AgentServiceTest: dispatch, placement and the phases.

func TestARegularAgentQueuesWhileALeaseWaitsAndARepressAnswersIt(t *testing.T) {
	e := newEnv(t)
	e.leaseWaits()
	first := e.dispatch("w-queued", "go")
	if !first.Fresh || first.AgentLaunch != agents.LaunchQueued || first.Agent.WorkspaceRowID != nil ||
		first.Agent.RunState != store.RunQueued || first.Agent.Slot != "QUEUED" {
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
	if row.RunState != store.RunQueued || row.QueuedAt == nil || !row.QueuedAt.Equal(row.CreatedAt) || row.PlacedAt != nil {
		t.Fatalf("row %+v", row)
	}
	if d.Agent.Phase == nil || *d.Agent.Phase != "QUEUED" || !d.Agent.PhaseSince.Equal(*row.QueuedAt) || d.Agent.PhaseDetail != nil {
		t.Fatalf("phase %v %v %v", d.Agent.Phase, d.Agent.PhaseSince, d.Agent.PhaseDetail)
	}
}

func phase(a agents.Agent) string {
	if a.Phase == nil {
		return ""
	}
	return *a.Phase
}

func TestAnAgentsPhaseTimesFollowItsPlacementStartStopAndRequeue(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	dispatchedAt := time.Now()
	d := e.dispatch("w-phase", "go")
	id := uuid.MustParse(d.Agent.AgentID)
	slot := *d.Agent.WorkspaceRowID
	placed := e.row(d.Agent.AgentID)
	if placed.RunState != store.RunRunning || placed.PlacedAt == nil || placed.PlacedAt.Before(dispatchedAt) || placed.StartedAt != nil {
		t.Fatalf("placed %+v", placed)
	}
	if got, _ := e.svc.Get(ctx, id); phase(got) != "PROVISIONING" || !got.PhaseSince.Equal(*placed.PlacedAt) {
		t.Fatalf("no daemon yet: %s", phase(got))
	}
	e.up(slot)
	list, _ := e.svc.List(ctx, ptr("w-phase"), nil, ptr(store.AgentActive), "")
	if len(list) != 1 || list[0].RunState != store.RunRunning || list[0].Activity != nil || phase(list[0]) != "STARTING" ||
		list[0].Slot != "HELD" {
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
	if resumed.RunState != store.RunRunning || resumed.PlacedAt == nil || resumed.PlacedAt.Before(promptedAt) ||
		resumed.StartedAt == nil || resumed.StartedAt.Before(promptedAt) {
		t.Fatalf("resumed %+v", resumed)
	}
	goneAt := time.Now()
	e.setWorkspace(slot, func(w *store.Workspace) { w.Status = store.WorkspaceAbandoned })
	e.leaseWaits()
	e.pass()
	requeued := e.row(d.Agent.AgentID)
	if requeued.WorkspaceID != nil || requeued.StartedAt != nil || requeued.PlacedAt != nil || requeued.QueuedAt.Before(goneAt) ||
		requeued.RunState != store.RunQueued {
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
	e.setAgent(other.Agent.AgentID, func(a *store.AgentWorktree) { a.State = store.AgentObsolete })
	d := e.dispatch("w-x", "go")
	if !d.Fresh || d.Agent.AgentID == other.Agent.AgentID || e.row(other.Agent.AgentID).State != store.AgentObsolete {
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
	if r := e.row(id); r.RunState != store.RunStopped || len(e.daemon.starts()) != 0 {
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
	if r := e.row(id); r.RunState != store.RunRunning || *r.WorkspaceID != slot || len(e.daemon.starts()) != 1 {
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
	if r := e.row(id); r.RunState != store.RunStopped || r.PendingText == nil || *r.PendingText != "news" {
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
	if r := e.row(id); r.RunState != store.RunRunning {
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
	if again.AgentLaunch != agents.LaunchQueued || e.row(d.Agent.AgentID).RunState != store.RunQueued {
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
	if e.row(id).RunState != store.RunStopped {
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

func TestOnlyARunningAgentYieldsAndItsHarnessKeepsRunning(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.leaseWaits()
	id, _ := e.placedOn(t, "w-yield")
	queued := e.dispatch("w-yield-queued", "go")
	_, err := e.svc.Yield(ctx, uuid.MustParse(queued.Agent.AgentID), "alice")
	refusal(t, err, http.StatusConflict)
	e.daemon.forget()
	a, err := e.svc.Yield(ctx, uuid.MustParse(id), "alice")
	if err != nil || a.RunState != store.RunYielded {
		t.Fatalf("%+v %v", a, err)
	}
	if len(e.daemon.callsTo(http.MethodPost, "/yield")) != 0 {
		t.Fatal("a yield frees the slot only; the harness keeps running")
	}
	if !slices.Contains(e.events(), agents.EventYielded) {
		t.Fatalf("events %v", e.events())
	}
}

// placedOn places an agent while a lease waits elsewhere: on a slot made
// for it by hand.
func (e *env) placedOn(t *testing.T, workID string) (string, int64) {
	t.Helper()
	slot := e.slot(store.RuntimeRunning)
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
	if e.row(id).RunState != store.RunRunning {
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
	e := newEnvReading(t, &lifecycle.RepositoryClient{URL: githost.URL, HTTP: githost.Client()})
	d, err := e.dispatchErr("w-wrapper", "go")
	if err != nil {
		t.Fatalf("the dispatch onto the wrapper: %v (asked %v)", err, paths())
	}
	e.idle()
	if !d.Fresh || d.Agent.RepositoryID != repoID {
		t.Fatalf("dispatch %+v", d)
	}
	if !slices.Contains(paths(), "/githost/api/repository-records/"+repoID) {
		t.Fatalf("the githost was asked %v", paths())
	}
}
