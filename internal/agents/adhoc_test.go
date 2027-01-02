package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/config"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonhost/daemontest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/enum"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

const (
	alice = "person-alice"
	bob   = "person-bob"
)

var adhocItem = agents.WorkItem{ID: "00000000-0000-4000-8000-000000000101", QualifiedID: "qits-101", Status: "READY",
	Archetype: "TICKET", ProjectID: projectID, Title: "Fix the login"}

// newAdhocEnv is an env whose project qits has a wrapper repository.
func newAdhocEnv(t *testing.T, change ...func(*config.Agents)) *env {
	t.Helper()
	return newEnvWith(t, adhocProject, change...)
}

// adhocProject gives the service's projects the project qits with its wrapper repository.
func adhocProject(s *agents.Service) {
	p := s.Projects.(*fakeProjects)
	p.decls = []agents.ProjectDecl{{Slug: "qits"}}
	p.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits"}}
	p.items[adhocItem.ID], p.items[adhocItem.QualifiedID] = adhocItem, adhocItem
	p.assigned = map[string][]agents.WorkItem{}
}

func (e *env) adhoc(name string, change ...func(*agents.AdhocRequest)) agents.AdhocAgent {
	e.t.Helper()
	r := agents.AdhocRequest{Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits", Name: name}
	for _, c := range change {
		c(&r)
	}
	a, err := e.svc.CreateAdhoc(context.Background(), r)
	if err != nil {
		e.t.Fatal(err)
	}
	e.idle()
	return a
}

func inWorkspace(ref string) func(*agents.AdhocRequest) {
	return func(r *agents.AdhocRequest) { r.Workspace = ref }
}

// claimed is what the leader's CLI and daemon do: the lease is claimed, the
// container runs and its daemon is connected. There is never a target.
func (e *env) claimed(row int64) {
	e.t.Helper()
	e.setWorkspace(row, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String() })
	e.daemon.setLive(row, true)
}

func (e *env) runningAdhoc(name string, change ...func(*agents.AdhocRequest)) agents.AdhocAgent {
	e.t.Helper()
	a := e.adhoc(name, change...)
	e.claimed(a.Workspace.ID)
	e.pass()
	if !e.svc.IsStarted(uuid.MustParse(a.AgentID)) {
		e.t.Fatalf("not started: %+v", e.row(a.AgentID))
	}
	return a
}

func (e *env) adhocOf(id string) agents.AdhocAgent {
	e.t.Helper()
	a, err := e.svc.AdhocAgent(context.Background(), agents.AdhocPerson(alice), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) sent(row int64, f daemonproto.Message) {
	e.t.Helper()
	e.svc.Listener().DaemonFrame(row, f)
	e.idle()
}

func TestAnAdhocAgentIsCreatedAndStarted(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.adhoc("red-fox")
	if a.Kind.String() != apigen.AgentKindAdhoc.String() || !enum.Or(a.Adhoc) || a.Name != "red-fox" || a.Leader != alice || a.Host != "" ||
		a.RunState.String() != apigen.AgentRunStateRunning.String() || a.WrapperBranch != "external/red-fox" || e.row(a.AgentID).WorkID != nil || a.CommandID != nil {
		t.Fatalf("agent %+v", a)
	}
	if a.Workspace.LeaseID == nil || a.Workspace.RuntimeStatus.String() != apigen.WorkspaceRuntimeStatusQueued.String() || a.Workspace.DaemonConnected {
		t.Fatalf("workspace %+v", a.Workspace)
	}
	if w := e.workspace(a.Workspace.ID); !w.Adhoc || *w.Leader != alice || w.Repository().Key() != repoID {
		t.Fatalf("row %+v", w)
	}
	// Nothing runs before the leader's daemon is there.
	e.pass()
	if n := len(e.daemon.callsTo("", "")) + len(e.daemon.starts()); n != 0 {
		t.Fatalf("%d calls to a daemon that is not there", n)
	}
	e.claimed(a.Workspace.ID)
	e.pass()
	starts := e.daemon.starts()
	if len(starts) != 1 {
		t.Fatalf("starts %+v", starts)
	}
	b := starts[0].body
	if b["adhoc"] != true || b["wrapperBranch"] != "external/red-fox" || b["agentId"] != a.AgentID {
		t.Fatalf("start body %v", b)
	}
	for _, k := range []string{"surface", "standing"} {
		if v, ok := b[k]; ok {
			t.Errorf("the start names %s: %v", k, v)
		}
	}
	if said := fmt.Sprint(b["instruction"]); !strings.Contains(said, "qits help guide") || !strings.Contains(said, "only when you are asked") {
		t.Errorf("the first turn: %q", said)
	}
	if env, _ := b["env"].(map[string]any); env["QITS_GUIDE_VARIANT"] != "adhoc" {
		t.Errorf("the guide of env %v", b["env"])
	}
	for _, k := range []string{"workId", "entityId"} {
		if v := b[k]; v != nil && v != "" {
			t.Errorf("the start names %s: %v", k, v)
		}
	}
	got := e.adhocOf("red-fox")
	if got.CommandID == nil || got.SessionID == nil || !got.Workspace.DaemonConnected {
		t.Fatalf("running agent %+v", got)
	}
	want := []string{"refs/heads/external/red-fox", "refs/heads/external/red-fox-*"}
	if refs := e.tokens.minted[a.AgentID]; !slices.Equal(refs, want) {
		t.Fatalf("refs %v", refs)
	}
	// The scheduler's own lifecycle verbs were never used.
	e.life.read(func(f *fakeLife) {
		if len(f.starts)+len(f.stops)+len(f.created)+len(f.discards) != 0 {
			t.Errorf("lifecycle %+v", f)
		}
	})
}

func TestAnAdhocNameIsUniqueInItsProject(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	e.projects.mu.Lock()
	e.projects.decls[0].StandingAgents = []agents.StandingAgentDecl{{Name: "keeper"}}
	e.projects.mu.Unlock()
	e.adhoc("fox")
	create := func(name string) error {
		_, err := e.svc.CreateAdhoc(ctx, agents.AdhocRequest{Caller: agents.AdhocPerson(bob), ProjectID: projectID, Name: name})
		return err
	}
	for _, name := range []string{"fox", "fox-red", "keeper", "desk"} {
		if r := refusal(t, create(name), 409); r.Code != agents.CodeAdhocNameTaken {
			t.Errorf("%s: %+v", name, r)
		}
	}
	for _, name := range []string{"Fox", "a--b", "-a", "a-", "qits-12", "a/b", "a b", strings.Repeat("a", 51)} {
		refusal(t, create(name), 400)
	}
	if err := create("foxy"); err != nil {
		t.Fatal(err)
	}
	made := e.adhoc("")
	if !strings.HasPrefix(made.Name, "adhoc-") {
		t.Fatalf("made up %s", made.Name)
	}
	// A refused create leaves no workspace behind.
	slots, err := e.q.ListActiveAdhocWorkspaceIDs(ctx)
	if err != nil || len(slots) != 3 {
		t.Fatalf("%d slots, %v", len(slots), err)
	}
	// The name is free again once its agent is removed.
	if _, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := create("fox"); err != nil {
		t.Fatal(err)
	}
}

// answeringProjects is qits-projects with the real client for its work items.
type answeringProjects struct {
	*fakeProjects
	client *agents.ProjectsClient
}

func (p answeringProjects) WorkItem(ctx context.Context, ref string) (agents.WorkItem, bool, error) {
	return p.client.WorkItem(ctx, ref)
}

// An ad-hoc agent may have an item of any project (qits-5428), and stays in its own: whichever id the project
// and the item are named by, and whichever id of the project qits-projects answers (qits-4935).
func TestAnAdhocAgentsItemIsOfAnyProjectByEitherID(t *testing.T) {
	const elsewhere = "00000000-0000-4000-8000-0000000000ef"
	for name, project := range map[string]func(id, slug string) string{
		"both":           func(id, slug string) string { return `"projectId":"` + id + `","projectSlug":"` + slug + `"` },
		"the slug alone": func(_, slug string) string { return `"projectSlug":"` + slug + `"` },
	} {
		t.Run("qits-projects answers "+name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/projects/api/projects":
					_, _ = w.Write([]byte(`{"entries":[{"project":{"id":"` + projectID + `","slug":"qits"}},{"project":{"id":"` + elsewhere + `","slug":"other"}}]}`))
				case "/projects/api/work/qits-101", "/projects/api/work/" + adhocItem.ID:
					_, _ = w.Write([]byte(`{"id":"` + adhocItem.ID + `","qualifiedId":"qits-101","archetype":"TICKET","status":"READY",` + project(projectID, "qits") + `}`))
				case "/projects/api/work/other-101", "/projects/api/work/" + elsewhere:
					_, _ = w.Write([]byte(`{"id":"` + elsewhere + `","qualifiedId":"other-101","archetype":"TICKET","status":"READY",` + project(elsewhere, "other") + `}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			e := newEnvWith(t, func(s *agents.Service) {
				adhocProject(s)
				s.Projects = answeringProjects{s.Projects.(*fakeProjects), &agents.ProjectsClient{URL: srv.URL}}
			})
			n := 0
			for _, of := range []string{"qits", projectID} {
				for _, item := range []string{"qits-101", adhocItem.ID} {
					n++
					a := e.adhoc(fmt.Sprintf("fox%d", n), func(r *agents.AdhocRequest) { r.ProjectID, r.WorkID = of, item })
					if row := e.row(a.AgentID); deref(row.TicketID) != adhocItem.ID || deref(row.EntityID) != "qits-101" || deref(row.ProjectSlug) != "qits" {
						t.Errorf("%s %s: %v %v %v", of, item, deref(row.TicketID), deref(row.EntityID), deref(row.ProjectSlug))
					}
				}
				for _, item := range []string{"other-101", elsewhere} {
					n++
					a := e.adhoc(fmt.Sprintf("fox%d", n), func(r *agents.AdhocRequest) { r.ProjectID, r.WorkID = of, item })
					if row := e.row(a.AgentID); deref(row.TicketID) != elsewhere || deref(row.EntityID) != "other-101" ||
						deref(row.ProjectSlug) != "qits" {
						t.Errorf("%s %s: %v %v %v", of, item, deref(row.TicketID), deref(row.EntityID), deref(row.ProjectSlug))
					}
				}
			}
		})
	}
}

func TestACreateThatCannotBeDone(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	create := func(change func(r *agents.AdhocRequest)) error {
		r := agents.AdhocRequest{Caller: agents.AdhocPerson(alice), ProjectID: "qits", Name: "fox"}
		change(&r)
		_, err := e.svc.CreateAdhoc(ctx, r)
		return err
	}
	refusal(t, create(func(r *agents.AdhocRequest) { r.ProjectID = " " }), 400)
	refusal(t, create(func(r *agents.AdhocRequest) { r.ProjectID = "nowhere" }), 404)
	refusal(t, create(func(r *agents.AdhocRequest) { r.WorkID = "qits-999" }), 404)
	refusal(t, create(func(r *agents.AdhocRequest) { r.Workspace = "ws-999" }), 404)
	refusal(t, create(func(r *agents.AdhocRequest) { r.Workspace = "mine" }), 404)
	e.projects.down = true
	refusal(t, create(func(r *agents.AdhocRequest) { r.WorkID = "qits-101" }), 503)
	e.projects.down = false
	// A lease nobody gives leaves no workspace.
	e.life.startErr = &lifecycle.Refusal{Status: 503, Message: "qits-system did not answer"}
	refusal(t, create(func(*agents.AdhocRequest) {}), 503)
	if len(e.life.adhocDiscards) != 1 {
		t.Fatalf("discards %v", e.life.adhocDiscards)
	}
	e.projects.repos = nil
	refusal(t, create(func(*agents.AdhocRequest) {}), 404)
}

func TestSeveralAgentsShareAnAdhocWorkspace(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	one := e.runningAdhoc("fox")
	two := e.adhoc("owl", inWorkspace(one.Workspace.WorkspaceID))
	three := e.adhoc("crane", inWorkspace(fmt.Sprint(one.Workspace.ID)))
	if two.Workspace.ID != one.Workspace.ID || three.Workspace.ID != one.Workspace.ID || *two.Workspace.LeaseID != *one.Workspace.LeaseID {
		t.Fatalf("workspaces %+v %+v %+v", one.Workspace, two.Workspace, three.Workspace)
	}
	e.pass()
	if n := len(e.daemon.starts()); n != 3 {
		t.Fatalf("%d starts", n)
	}
	if *e.row(one.AgentID).CommissionedTokenSubject == *e.row(two.AgentID).CommissionedTokenSubject {
		t.Fatal("one token for two agents")
	}
	// Another person's workspace is not theirs to use.
	_, err := e.svc.CreateAdhoc(ctx, agents.AdhocRequest{Caller: agents.AdhocPerson(bob), ProjectID: "qits", Name: "newt", Workspace: one.Workspace.WorkspaceID})
	if r := refusal(t, err, 403); r.Code != agents.CodeAdhocNotLeader {
		t.Fatalf("%+v", r)
	}
	// Nor is a workspace on a node.
	slot := e.slot(apigen.WorkspaceRuntimeStatusRunning.String())
	_, err = e.svc.CreateAdhoc(ctx, agents.AdhocRequest{Caller: agents.AdhocPerson(alice), ProjectID: "qits", Name: "newt", Workspace: fmt.Sprint(slot)})
	refusal(t, err, 404)

	// The workspace stops with the last one that runs.
	for i, name := range []string{"fox", "owl"} {
		if a, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), name, "", "alice"); err != nil || a.RunState.String() != apigen.AgentRunStateStopped.String() || a.CommandID != nil {
			t.Fatalf("stop %+v %v", a, err)
		}
		if len(e.life.adhocStops) != 0 {
			t.Fatalf("the workspace stopped after %d of 3", i+1)
		}
	}
	a, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "crane", "", "alice")
	if err != nil || a.Workspace.RuntimeStatus.String() != apigen.WorkspaceRuntimeStatusStopped.String() || a.Workspace.LeaseID != nil {
		t.Fatalf("stop %+v %v", a, err)
	}
	if !slices.Equal(e.life.adhocStops, []int64{one.Workspace.ID}) {
		t.Fatalf("stops %v", e.life.adhocStops)
	}
}

func TestAnAdhocAgentComesBackOnItsSession(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	if again, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil || again.CommandID == nil {
		t.Fatalf("a start of a running agent: %+v %v", again, err)
	}
	e.pass()
	if n := len(e.daemon.starts()); n != 1 {
		t.Fatalf("%d starts", n)
	}
	first := *a.Workspace.LeaseID
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), a.AgentID, "", "alice"); err != nil {
		t.Fatal(err)
	}
	e.daemon.setLive(a.Workspace.ID, false)
	e.pass()
	back, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice")
	if err != nil || back.RunState.String() != apigen.AgentRunStateRunning.String() || back.Workspace.LeaseID == nil || *back.Workspace.LeaseID == first ||
		back.Workspace.RuntimeStatus.String() != apigen.WorkspaceRuntimeStatusQueued.String() || back.CommandID != nil {
		t.Fatalf("back %+v %v", back, err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	starts := e.daemon.starts()
	if len(starts) != 2 || starts[1].body["adhoc"] != true || starts[1].body["sessionId"] != "session-1" ||
		starts[1].body["instruction"] != nil {
		t.Fatalf("starts %+v", starts)
	}
}

// A stop that names a run ends that run or none: not the next one, nor one that only begins (qits-5470).
func TestAStopIsForItsRun(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	first := *e.adhocOf("fox").CommandID
	stop := func(command string) error {
		return errOf(e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "fox", command, "alice"))
	}
	goesOn := func(when string) {
		t.Helper()
		if r := refusal(t, stop(first), 409); r.Code != agents.CodeAdhocOtherRun {
			t.Fatalf("%s: %+v", when, r)
		}
		if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateRunning.String() || len(e.life.adhocStops) != 1 {
			t.Fatalf("%s: row %+v, stops %v", when, row, e.life.adhocStops)
		}
	}
	for range 2 { // the second time nothing runs
		if err := stop(first); err != nil {
			t.Fatal(err)
		}
	}
	e.daemon.setLive(a.Workspace.ID, false)
	e.pass()
	if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	goesOn("it starts")
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if c.method == http.MethodPost && strings.HasSuffix(c.path, "agent-worktrees") {
			return answer(200, `{"commandId":"the-next","sessionId":"s","launched":true}`), nil
		}
		return nil, nil
	})
	e.claimed(a.Workspace.ID)
	e.pass()
	if next := e.adhocOf("fox").CommandID; next == nil || *next != "the-next" {
		t.Fatalf("the next run: %v", next)
	}
	goesOn("it runs")
	if err := stop("the-next"); err != nil {
		t.Fatal(err)
	}
	if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateStopped.String() || len(e.life.adhocStops) != 2 {
		t.Fatalf("row %+v, stops %v", row, e.life.adhocStops)
	}
}

func TestOnlyTheLeaderReachesAnAdhocAgent(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	verbs := map[string]func(leader, ref string) error{
		"get":   func(l, r string) error { _, err := e.svc.AdhocAgent(ctx, agents.AdhocPerson(l), r); return err },
		"start": func(l, r string) error { _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(l), r, l); return err },
		"stop":  func(l, r string) error { _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(l), r, "", l); return err },
		"remove": func(l, r string) error {
			_, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(l), r, true, l)
			return err
		},
	}
	work, _ := e.placed("work-1", "do it")
	for name, verb := range verbs {
		if r := refusal(t, verb(bob, a.AgentID), 403); r.Code != agents.CodeAdhocNotLeader {
			t.Errorf("%s: %+v", name, r)
		}
		refusal(t, verb("", a.AgentID), 403)
		refusal(t, verb(bob, "fox"), 404)
		refusal(t, verb(alice, "nobody"), 404)
		refusal(t, verb(alice, uuid.NewString()), 404)
		refusal(t, verb(alice, work), 404)
	}
	if list, err := e.svc.AdhocAgents(ctx, agents.AdhocPerson(bob)); err != nil || len(list) != 0 {
		t.Fatalf("bob's agents %v %v", list, err)
	}
	if list, err := e.svc.AdhocAgents(ctx, agents.AdhocPerson(alice)); err != nil || len(list) != 1 || list[0].AgentID != a.AgentID {
		t.Fatalf("alice's agents %v %v", list, err)
	}
	// The agent API's verbs are not for it, whoever asks.
	id := uuid.MustParse(a.AgentID)
	for instead, err := range map[string]error{
		"Use: qits agents adhoc stop fox":                                      errOf(e.svc.Stop(ctx, id, "admin")),
		"Use: qits agents adhoc stop fox, then: qits agents adhoc restore fox": errOf(e.svc.Restart(ctx, id, "admin")),
		"Press Esc in its terminal.":                                           errOf(e.svc.Interrupt(ctx, id, "admin")),
		"Use: qits agents adhoc remove fox":                                    errOf(e.svc.Discard(ctx, id, true, "admin")),
	} {
		if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != 409 || r.Code != agents.CodeAdhocAgent || r.Message != "This is an ad-hoc agent. "+instead {
			t.Errorf("%s: %v", instead, err)
		}
	}
	if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateRunning.String() || row.State != apigen.AgentStateActive.String() {
		t.Fatalf("row %+v", row)
	}
	// Others see that it exists.
	v, err := e.svc.Get(ctx, id)
	if err != nil || !enum.Or(v.Adhoc) || v.Leader != alice || v.Slot.String() != "HELD" {
		t.Fatalf("view %+v %v", v, err)
	}
}

func errOf[T any](_ T, err error) error { return err }

func TestTwoAgentsOfOneNameInTwoProjects(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.adhoc("fox")
	e.projects.mu.Lock()
	e.projects.decls = append(e.projects.decls, agents.ProjectDecl{Slug: "ledger"})
	e.projects.repos = []lifecycle.Repository{{ID: "other", Name: "ledger-ledger"}}
	e.projects.mu.Unlock()
	b := e.adhoc("fox", func(r *agents.AdhocRequest) { r.ProjectID = "ledger" })
	_, err := e.svc.AdhocAgent(context.Background(), agents.AdhocPerson(alice), "fox")
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocNameUnclear {
		t.Fatalf("%+v", r)
	}
	if got := e.adhocOf(b.AgentID); got.AgentID != b.AgentID || got.AgentID == a.AgentID {
		t.Fatalf("%+v", got)
	}
	// A workspace holds the agents of one project.
	_, err = e.svc.CreateAdhoc(context.Background(), agents.AdhocRequest{Caller: agents.AdhocPerson(alice), ProjectID: "ledger", Name: "owl", Workspace: a.Workspace.WorkspaceID})
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocOtherRepo {
		t.Fatalf("%+v", r)
	}
}

// The first agent's directory stays when its daemon was away, and the daemon still counts it (qits-5499).
func TestTheLastAdhocAgentAnswersForTheWorkspaceDespiteAForgottenOne(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	one := e.runningAdhoc("fox")
	e.runningAdhoc("owl", inWorkspace(one.Workspace.WorkspaceID))
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		switch {
		case !strings.HasSuffix(c.path, "/cleanup-check"):
			return nil, nil
		case c.query == "whole=true":
			return answer(200, `{"clean":false,"dirty":["/workspace/base/nodes"],"unpushed":[],"whole":true}`), nil
		}
		return answer(200, `{"clean":true,"dirty":[],"unpushed":[]}`), nil // it knows another agent
	})
	e.daemon.setLive(one.Workspace.ID, false)
	if out, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "fox", true, "alice"); err != nil || out.WorkspaceRemoved {
		t.Fatalf("%+v %v", out, err)
	}
	e.daemon.setLive(one.Workspace.ID, true)
	out, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "owl", false, "alice")
	if err == nil {
		t.Fatalf("the work in the base clones is not looked for: %+v", out)
	}
	if r := refusal(t, err, 409); r.Code != agents.CodeLeftoverWork || !strings.Contains(r.Message, "/workspace/base/nodes") {
		t.Fatalf("%+v", r)
	}
	if w := e.workspace(one.Workspace.ID); w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("%+v", w)
	}
	if out, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "owl", true, "alice"); err != nil || !out.WorkspaceRemoved {
		t.Fatalf("by force: %+v %v", out, err)
	}
}

func TestARemovedAdhocAgent(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	one := e.runningAdhoc("fox")
	e.runningAdhoc("owl", inWorkspace(one.Workspace.WorkspaceID))
	dirty := true
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if strings.HasSuffix(c.path, "/cleanup-check") && dirty {
			return answer(200, `{"clean":false,"dirty":["qits-ci-service"],"unpushed":[]}`), nil
		}
		return nil, nil
	})
	_, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "fox", false, "alice")
	if r := refusal(t, err, 409); r.Code != agents.CodeLeftoverWork || !strings.HasSuffix(r.Message, ". Remove with force to throw it away.") {
		t.Fatalf("%+v", r)
	}
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "owl", "", "alice"); err != nil || len(e.payloads(agents.EventRemoved)) != 0 {
		t.Fatalf("a refusal or a stop would free the items: %v", err)
	}
	out, err := e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "fox", true, "alice")
	if err != nil || out.WorkspaceRemoved || out.WorkspaceID != one.Workspace.WorkspaceID {
		t.Fatalf("%+v %v", out, err)
	}
	if e.row(one.AgentID).State != apigen.AgentStateRemoved.String() || e.workspace(one.Workspace.ID).Status != apigen.WorkspaceStatusActive.String() {
		t.Fatal("the workspace went with an agent left in it")
	}
	// A machine that is off cannot be asked, so it takes force.
	e.daemon.setLive(one.Workspace.ID, false)
	_, err = e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "owl", false, "alice")
	if r := refusal(t, err, 409); r.Code != agents.CodeUnreachable || !strings.HasSuffix(r.Message, "; remove with force to remove the agent anyway.") {
		t.Fatalf("%+v", r)
	}
	out, err = e.svc.RemoveAdhoc(ctx, agents.AdhocPerson(alice), "owl", true, "alice")
	if err != nil || !out.WorkspaceRemoved {
		t.Fatalf("%+v %v", out, err)
	}
	if w := e.workspace(one.Workspace.ID); w.Status != apigen.WorkspaceStatusAbandoned.String() || w.LeaseID != nil || w.RemovedByLeaderAt == nil {
		t.Fatalf("%+v", w)
	}
	if len(e.life.removed) != 1 {
		t.Fatalf("removed %v", e.life.removed)
	}
	// By these qits-projects unassigns the open items of each.
	said := e.payloads(agents.EventRemoved)
	if len(said) != 2 || said[0]["agentId"] != one.AgentID {
		t.Fatalf("AgentRemoved %v", said)
	}
	for _, p := range said {
		if p["reason"] != agents.RemovedDiscarded || p["discardedBy"] != "alice" {
			t.Fatalf("AgentRemoved %v", p)
		}
	}
}

// --- what the scheduler leaves alone ---------------------------------------------------------------

func TestTheSchedulerNeverPlacesAWorkAgentOnAPersonsMachine(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.runningAdhoc("fox")
	d := e.dispatch("work-1", "do it")
	if d.Agent.WorkspaceRowID != nil && *d.Agent.WorkspaceRowID == a.Workspace.ID {
		t.Fatal("a work agent on a person's machine")
	}
	e.pass()
	if row := e.row(d.Agent.AgentID); row.WorkspaceID != nil && *row.WorkspaceID == a.Workspace.ID {
		t.Fatal("a work agent on a person's machine after a pass")
	}
	// Nor when the ad-hoc one is QUEUED, STOPPED or FAILED and stands idle.
	for _, runtime := range []string{apigen.WorkspaceRuntimeStatusQueued.String(), apigen.WorkspaceRuntimeStatusStopped.String(), apigen.WorkspaceRuntimeStatusFailed.String()} {
		e.setWorkspace(a.Workspace.ID, func(w *store.Workspace) { w.RuntimeStatus = runtime })
		n := e.dispatch("work-"+runtime, "do it")
		e.pass()
		if row := e.row(n.Agent.AgentID); row.WorkspaceID != nil && *row.WorkspaceID == a.Workspace.ID {
			t.Fatalf("a work agent on a %s ad-hoc workspace", runtime)
		}
	}
}

func TestAStoppedMachineMovesNoAdhocAgent(t *testing.T) {
	for name, down := range map[string]func(w *store.Workspace){
		"stopped": func(w *store.Workspace) {
			w.RuntimeStatus, w.LeaseID = apigen.WorkspaceRuntimeStatusStopped.String(), nil
		},
		"failed": func(w *store.Workspace) {
			w.RuntimeStatus, w.LeaseID, w.RuntimeError = apigen.WorkspaceRuntimeStatusFailed.String(), nil, ptr("The container exited.")
		},
		"abandoned": func(w *store.Workspace) { w.Status = apigen.WorkspaceStatusAbandoned.String() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newAdhocEnv(t)
			a := e.runningAdhoc("fox")
			e.daemon.forget()
			e.daemon.setLive(a.Workspace.ID, false)
			e.setWorkspace(a.Workspace.ID, down)
			e.pass()
			e.pass()
			row := e.row(a.AgentID)
			if row.RunState != apigen.AgentRunStateStopped.String() || row.State != apigen.AgentStateActive.String() || row.WorkspaceID == nil || *row.WorkspaceID != a.Workspace.ID ||
				row.SessionID == nil {
				t.Fatalf("row %+v", row)
			}
			if len(e.daemon.starts()) != 0 || len(e.life.starts) != 0 || len(e.life.adhocStarts) != 1 || len(e.life.created) != 0 {
				t.Fatalf("something was started: %+v", e.life)
			}
			// A turn waits, and starts nothing.
			d, err := e.svc.Deliver(context.Background(), uuid.MustParse(a.AgentID), "are you there?", false, "admin")
			if err != nil || !d.Delivered || !strings.Contains(d.Detail, "when its leader starts it") {
				t.Fatalf("%+v %v", d, err)
			}
			e.pass()
			if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateStopped.String() || row.PendingText == nil {
				t.Fatalf("row %+v", row)
			}
			if len(e.life.adhocStarts) != 1 || len(e.life.starts) != 0 {
				t.Fatal("a turn started a workspace")
			}
		})
	}
}

func TestATurnThatWaitedIsSaidOnTheNextStart(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Deliver(ctx, uuid.MustParse(a.AgentID), "the build is green", false, ""); err != nil {
		t.Fatal(err)
	}
	e.idle()
	if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	e.pass()
	said := strings.Join(e.daemon.turns(), "\n") + fmt.Sprint(e.daemon.starts()[1].body["instruction"])
	if strings.Count(said, "the build is green") != 1 {
		t.Fatalf("said %q", said)
	}
}

func TestAnAdhocHarnessThatEndsIsNotStartedAgain(t *testing.T) {
	for name, by := range map[string]*string{"by itself": ptr(agents.StoppedBySelf), "killed": ptr(agents.StoppedByKilled), "unsaid": nil} {
		t.Run(name, func(t *testing.T) {
			e := newAdhocEnv(t)
			a := e.runningAdhoc("fox")
			command := *e.adhocOf("fox").CommandID
			e.sent(a.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &a.AgentID, CommandID: ptr("an-older-one"), StoppedBy: by})
			if e.row(a.AgentID).RunState != apigen.AgentRunStateRunning.String() {
				t.Fatal("an older command's end stopped the agent")
			}
			e.sent(a.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &a.AgentID, CommandID: &command, StoppedBy: by})
			e.pass()
			if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateStopped.String() {
				t.Fatalf("row %+v", row)
			}
			if len(e.daemon.starts()) != 1 || !slices.Equal(e.life.adhocStops, []int64{a.Workspace.ID}) {
				t.Fatalf("starts %d, stops %v", len(e.daemon.starts()), e.life.adhocStops)
			}
		})
	}
}

func TestAnAdhocHarnessThatEndsBeforeItsStartIsAnswered(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.adhoc("fox")
	e.daemon.on(func(c call) (*daemonhostAnswer, error) {
		if c.method == http.MethodPost && strings.HasSuffix(c.path, "agent-worktrees") {
			e.svc.Listener().DaemonFrame(c.row, daemonproto.AgentHarnessExit{AgentID: &a.AgentID, CommandID: ptr("quick")})
			time.Sleep(300 * time.Millisecond) // the frame is handled beside the call
			return answer(200, `{"commandId":"quick","sessionId":"s","launched":true}`), nil
		}
		return nil, nil
	})
	e.claimed(a.Workspace.ID)
	e.pass()
	if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("row %+v", row)
	}
	if n := len(e.daemon.starts()); n != 1 {
		t.Fatalf("%d starts", n)
	}
}

// After a restart of this service, or a new connection of the daemon, the
// harness is followed when it runs and never launched.
func TestAReconnectNeverLaunchesAnAdhocHarness(t *testing.T) {
	for name, c := range map[string]struct {
		answer *daemonhostAnswer
		err    error
		run    string
		calls  bool
	}{
		"it runs":        {answer(200, `{"harnessRunning":true,"commandId":"cmd-new","sessionId":"s-new"}`), nil, apigen.AgentRunStateRunning.String(), true},
		"it ended":       {answer(200, `{"harnessRunning":false}`), nil, apigen.AgentRunStateStopped.String(), false},
		"unknown":        {answer(404, `{"message":"No such agent","code":"NO_SUCH_AGENT"}`), nil, apigen.AgentRunStateStopped.String(), false},
		"not started":    {answer(404, `{"message":"Not started","code":"AGENT_NOT_STARTED"}`), nil, apigen.AgentRunStateStopped.String(), false},
		"no answer":      {nil, errors.New("reset"), apigen.AgentRunStateRunning.String(), false},
		"not an answer":  {answer(200, `what`), nil, apigen.AgentRunStateRunning.String(), false},
		"a server error": {answer(500, `{}`), nil, apigen.AgentRunStateRunning.String(), false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAdhocEnv(t)
			a := e.runningAdhoc("fox")
			e.daemon.on(func(k call) (*daemonhostAnswer, error) {
				if k.method == http.MethodGet {
					return c.answer, c.err
				}
				return nil, nil
			})
			e.svc.Forget(uuid.MustParse(a.AgentID))
			e.pass()
			row := e.row(a.AgentID)
			if row.RunState != c.run {
				t.Fatalf("row %+v", row)
			}
			if e.svc.IsStarted(uuid.MustParse(a.AgentID)) != c.calls {
				t.Fatal("followed wrongly")
			}
			if c.calls && (*row.CommandID != "cmd-new" || *row.SessionID != "s-new") {
				t.Fatalf("row %+v", row)
			}
			if n := len(e.daemon.starts()); n != 1 {
				t.Fatalf("%d starts", n)
			}
		})
	}
}

func TestAnAdhocAgentIsNeverNudgedOrCleanedUp(t *testing.T) {
	e := newAdhocEnv(t, func(c *config.Agents) {
		c.NudgeAfter, c.StaleIdleAfter, c.CleanupIdle, c.AttentionIdleAfter = time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond
	})
	a := e.runningAdhoc("fox", func(r *agents.AdhocRequest) { r.WorkID = "qits-101" })
	e.daemon.forget()
	old := time.Now().Add(-240 * time.Hour)
	e.setAgent(a.AgentID, func(r *store.AgentWorktree) {
		r.LastActivityAt, r.StartedAt, r.PlacedAt, r.WaitingSince = &old, &old, &old, &old
	})
	if _, err := e.db.Exec(context.Background(), "update workspace set created_at = $1", old); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.pass()
	}
	row := e.row(a.AgentID)
	if row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateRunning.String() || row.NudgeCount != 0 || row.PendingText != nil {
		t.Fatalf("row %+v", row)
	}
	if n := e.daemon.turns(); len(n) != 0 {
		t.Fatalf("turns %v", n)
	}
	if v, err := e.svc.Get(context.Background(), row.ID); err != nil || v.Attention != nil {
		t.Fatalf("attention %+v %v", v.Attention, err)
	}
	if len(e.life.stops)+len(e.life.discards)+len(e.life.adhocStops)+len(e.life.adhocDiscards) != 0 {
		t.Fatalf("lifecycle %+v", e.life)
	}
	// Its branch's release or its item's end removes nothing either.
	if _, err := e.svc.ResolveReleasedBranch(context.Background(), repoID, "external/fox", nil, nil); err != nil {
		t.Fatal(err)
	}
	if row := e.row(a.AgentID); row.State != apigen.AgentStateActive.String() || row.BranchConsumedAt != nil {
		t.Fatalf("row %+v", row)
	}
}

func TestAnEmptyAdhocWorkspaceGoes(t *testing.T) {
	e := newAdhocEnv(t)
	w, err := e.q.InsertAdhocSlot(context.Background(), store.InsertAdhocSlotParams{RepositoryID: repoID, Leader: alice})
	if err != nil {
		t.Fatal(err)
	}
	e.pass()
	if e.workspace(w.ID).Status != apigen.WorkspaceStatusActive.String() {
		t.Fatal("a new workspace went before its agent came")
	}
	if _, err := e.db.Exec(context.Background(), "update workspace set created_at = now() - interval '1 day'"); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if e.workspace(w.ID).Status != apigen.WorkspaceStatusAbandoned.String() || len(e.life.discards) != 0 {
		t.Fatal("an empty ad-hoc workspace stays")
	}
	if e.workspace(w.ID).RemovedByLeaderAt != nil {
		t.Fatal("the sweep counts as a removal by the leader")
	}
}

// --- claims, notices and refs ------------------------------------------------------------------------

func TestAnAdhocAgentFollowsTheWorkAssignedToItsName(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	e.projects.mu.Lock()
	e.projects.assigned["fox"] = []agents.WorkItem{adhocItem}
	e.projects.mu.Unlock()
	now := time.Now()
	if err := e.svc.OnStandingEntityAssigned(ctx, "ev-1", agents.EntityAssignedEvent{EntityID: adhocItem.ID, ProjectID: projectID,
		QualifiedID: "qits-101", Archetype: "TICKET", Title: "Fix the login", Assignee: ptr("fox"), ChangedByName: ptr("bob"), AssignedAt: &now}, now); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.pass()
	if said := strings.Join(e.daemon.turns(), "\n"); !strings.Contains(said, "assigned qits-101 to you") {
		t.Fatalf("turns %q", said)
	}
	got := e.adhocOf("fox")
	if len(got.WorkItems) != 1 || got.WorkItems[0].QualifiedID != "qits-101" {
		t.Fatalf("work %+v", got.WorkItems)
	}
	refs := e.tokens.minted[*e.row(a.AgentID).CommissionedTokenID]
	for _, want := range []string{"refs/heads/external/fox", "refs/heads/external/fox-*", "refs/heads/ticket/qits-101"} {
		if !slices.Contains(refs, want) {
			t.Errorf("refs %v lack %s", refs, want)
		}
	}
	// The next start names the only item assigned.
	if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), "fox", "", "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	if b := e.daemon.starts()[1].body; b["workId"] != adhocItem.ID || b["entityId"] != "qits-101" {
		t.Fatalf("start %v", b)
	}
	// The standing reconcile keeps the agent and takes the claim back once it is assigned elsewhere.
	e.projects.mu.Lock()
	e.projects.assigned["fox"] = nil
	e.projects.mu.Unlock()
	if _, err := e.db.Exec(ctx, "update standing_agent_claim set claimed_at = now() - interval '1 day'"); err != nil {
		t.Fatal(err)
	}
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	if row := e.row(a.AgentID); row.State != apigen.AgentStateActive.String() || row.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("row %+v", row)
	}
	if got := e.adhocOf("fox"); len(got.WorkItems) != 0 {
		t.Fatalf("work %+v", got.WorkItems)
	}
	if refs := e.tokens.minted[*e.row(a.AgentID).CommissionedTokenID]; slices.Contains(refs, "refs/heads/ticket/qits-101") ||
		!slices.Contains(refs, "refs/heads/external/fox") {
		t.Fatalf("refs %v", refs)
	}
}

func TestANewAdhocAgentReadsTheGuideBeforeATextThatWaits(t *testing.T) {
	e := newAdhocEnv(t)
	a := e.adhoc("fox")
	if _, err := e.svc.Deliver(context.Background(), uuid.MustParse(a.AgentID), "the build is green", false, ""); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	e.pass()
	if first := fmt.Sprint(e.daemon.starts()[0].body["instruction"]); !strings.Contains(first, "qits help guide") || strings.Contains(first, "green") {
		t.Fatalf("first turn %q", first)
	}
	if n := strings.Count(strings.Join(e.daemon.turns(), "\n"), "the build is green"); n != 1 {
		t.Fatalf("the text that waited was said %d times", n)
	}
}

func TestAnAdhocAgentCreatedForAnItem(t *testing.T) {
	e := newAdhocEnv(t)
	e.projects.assigned["fox"] = []agents.WorkItem{adhocItem}
	a := e.runningAdhoc("fox", func(r *agents.AdhocRequest) { r.WorkID = "qits-101" })
	if a.EntityID == nil || *a.EntityID != "qits-101" || e.row(a.AgentID).WorkID != nil || len(a.WorkItems) != 1 {
		t.Fatalf("agent %+v", a)
	}
	if b := e.daemon.starts()[0].body; b["workId"] != adhocItem.ID || b["entityId"] != "qits-101" ||
		!strings.Contains(fmt.Sprint(b["instruction"]), "start on qits-101") {
		t.Fatalf("start %v", b)
	}
}

func TestATokenThatCouldNotBeMintedComesLater(t *testing.T) {
	e := newAdhocEnv(t)
	e.tokens.mu.Lock()
	e.tokens.fail = true
	e.tokens.mu.Unlock()
	a := e.adhoc("fox")
	if e.row(a.AgentID).CommissionedTokenID != nil {
		t.Fatal("a token from nowhere")
	}
	e.tokens.mu.Lock()
	e.tokens.fail = false
	e.tokens.mu.Unlock()
	e.svc.ReconcileStandingAgents(context.Background())
	e.idle()
	if e.row(a.AgentID).CommissionedTokenID == nil {
		t.Fatal("no token after the reconcile")
	}
}

// --- a daemon is believed only about its own agents ----------------------------------------------------

func TestAnotherMachinesDaemonIsNotBelieved(t *testing.T) {
	e := newAdhocEnv(t)
	mine := e.runningAdhoc("fox")
	work, slot := e.placed("work-1", "do it")
	command := *e.row(work).CommandID

	e.sent(mine.Workspace.ID, daemonproto.AgentBranchPushed{AgentID: &work, Repository: ptr("invoices"), Branch: ptr("main"), SHA: ptr("beef")})
	branches, err := e.q.ListAgentBranches(context.Background(), uuid.MustParse(work))
	if err != nil || len(branches) != 0 {
		t.Fatalf("branches %+v %v", branches, err)
	}
	e.sent(mine.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &work, CommandID: &command, StoppedBy: ptr(agents.StoppedBySelf)})
	if n := len(e.payloads(agents.EventHarnessExited)); n != 0 || e.row(work).RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("%d exits announced, run state %s", n, e.row(work).RunState)
	}
	e.sent(mine.Workspace.ID, daemonproto.AgentActivity{AgentID: &work, CommandID: &command, State: ptr("WAITING"), At: time.Now().UnixMilli()})
	if v, err := e.svc.Get(context.Background(), uuid.MustParse(work)); err != nil || (v.Activity != nil && v.Activity.String() == "WAITING") {
		t.Fatalf("activity %+v %v", v.Activity, err)
	}
	// Its own daemon is.
	e.sent(slot, daemonproto.AgentBranchPushed{AgentID: &work, Repository: ptr("invoices"), Branch: ptr("ticket/x"), SHA: ptr("beef")})
	if branches, _ := e.q.ListAgentBranches(context.Background(), uuid.MustParse(work)); len(branches) != 1 {
		t.Fatalf("branches %+v", branches)
	}
}

func asAdmin(r *agents.AdhocRequest) { r.Admin = true }

// mintedAdmin is the admin choice of the agent's last commission; the fake forgets it.
func (e *env) mintedAdmin(id string) bool {
	e.t.Helper()
	e.tokens.mu.Lock()
	defer e.tokens.mu.Unlock()
	admin, ok := e.tokens.admin[id]
	if !ok {
		e.t.Fatalf("no token was minted for %s", id)
	}
	delete(e.tokens.admin, id)
	return admin
}

// Every commission of an agent's token follows its row.
func TestEveryTokenOfAnAdminAgentHasTheRole(t *testing.T) {
	ctx := context.Background()
	for _, admin := range []bool{true, false} {
		t.Run(fmt.Sprint(admin), func(t *testing.T) {
			e := newAdhocEnv(t)
			a := e.adhoc("fox", func(r *agents.AdhocRequest) { r.Admin = admin })
			id := uuid.MustParse(a.AgentID)
			if a.Admin != admin || e.workspace(a.Workspace.ID).AdminAgents != admin || e.mintedAdmin(a.AgentID) != admin {
				t.Fatalf("created %+v", a)
			}
			if v, err := e.svc.Get(ctx, id); err != nil || v.Admin != admin {
				t.Fatalf("the agents' view: %+v %v", v, err)
			}
			lost := func() {
				e.setAgent(a.AgentID, func(r *store.AgentWorktree) {
					r.CommissionedTokenID, r.CommissionedToken, r.CommissionedTokenSubject = nil, nil, nil
				})
			}
			lost()
			e.claimed(a.Workspace.ID)
			e.pass()
			if e.mintedAdmin(a.AgentID) != admin {
				t.Error("the start of the harness")
			}
			if _, err := e.svc.StopAdhoc(ctx, agents.AdhocPerson(alice), a.AgentID, "", "alice"); err != nil {
				t.Fatal(err)
			}
			lost()
			back, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), a.AgentID, "alice")
			if err != nil || back.Admin != admin || e.mintedAdmin(a.AgentID) != admin {
				t.Errorf("the restore: %+v %v", back, err)
			}
			lost()
			e.svc.ReconcileStandingAgents(ctx)
			if e.mintedAdmin(a.AgentID) != admin {
				t.Error("the reconcile")
			}
		})
	}
}

// The role stays with the agent it was asked for, whoever made the workspace (qits-5390).
func TestAdminAgentsShareAWorkspaceWithOthers(t *testing.T) {
	e := newAdhocEnv(t)
	first, second := e.adhoc("fox", asAdmin).Workspace, e.adhoc("owl").Workspace
	joins := func(name string, admin bool, to agents.AdhocWorkspace) {
		t.Helper()
		a := e.adhoc(name, func(r *agents.AdhocRequest) { r.Admin = admin }, inWorkspace(to.WorkspaceID))
		if a.Admin != admin || a.Workspace.ID != to.ID || e.mintedAdmin(a.AgentID) != admin {
			t.Errorf("%s, admin %v: %+v", name, admin, a)
		}
	}
	joins("crow", false, first)
	joins("hen", true, second)
	joins("jay", true, first)
	joins("kite", false, second)
}

// A project is named by its UUID or its slug, and the agent's row holds the slug (qits-5404).
func TestAnAdhocAgentsProjectByEitherID(t *testing.T) {
	e := newAdhocEnv(t)
	for name, ref := range map[string]string{"fox": "QITS", "owl": strings.ToUpper(projectID)} {
		a := e.adhoc(name, func(r *agents.AdhocRequest) { r.ProjectID = ref })
		if row := e.row(a.AgentID); deref(row.ProjectSlug) != "qits" {
			t.Errorf("by %s: %q", ref, deref(row.ProjectSlug))
		}
	}
	create := func(ref string) error {
		return errOf(e.svc.CreateAdhoc(t.Context(), agents.AdhocRequest{Caller: agents.AdhocPerson(alice), ProjectID: ref, Name: "elk"}))
	}
	for _, ref := range []string{"nowhere", uuid.NewString(), "ledger"} { // no project declares ledger here
		refusal(t, create(ref), 404)
	}
	e.projects.mu.Lock()
	e.projects.slugsDown = true
	e.projects.mu.Unlock()
	refusal(t, create(projectID), 503)
	// Named by the slug it needs nobody.
	if row := e.row(e.adhoc("elk").AgentID); deref(row.ProjectSlug) != "qits" {
		t.Errorf("away: %q", deref(row.ProjectSlug))
	}
}

// Its leader's terminal ends with the harness, so a renewal stops the agent; its next start has the new token.
func TestARenewalStopsAnAdhocAgentAndItsNextStartHasTheNewToken(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()
	a := e.runningAdhoc("fox")
	id, before := uuid.MustParse(a.AgentID), e.row(a.AgentID)
	if r := refusal(t, errOf(e.svc.RenewToken(ctx, id, false, "alice")), 409); r.Code != agents.CodeBusy {
		t.Fatalf("mid-turn: %+v", r)
	}
	r, err := e.svc.RenewToken(ctx, id, true, "alice")
	if err != nil || !r.OldTokenDeleted || r.RunState.String() != apigen.AgentRunStateStopped.String() {
		t.Fatalf("answer %+v %v", r, err)
	}
	after := e.row(a.AgentID)
	if deref(after.CommissionedToken) != "secret-"+a.AgentID+"-2" || deref(after.GitRefs) == "" || deref(after.GitRefs) != deref(before.GitRefs) {
		t.Fatalf("token %q, refs %q, before %q", deref(after.CommissionedToken), deref(after.GitRefs), deref(before.GitRefs))
	}
	if got := e.tokens.revokedIDs(); !slices.Equal(got, []string{deref(before.CommissionedTokenID)}) {
		t.Fatalf("revoked %v", got)
	}
	e.sent(a.Workspace.ID, daemonproto.AgentHarnessExit{AgentID: &a.AgentID, CommandID: before.CommandID})
	e.pass()
	if n := len(e.daemon.starts()); n != 1 {
		t.Fatalf("%d starts: only its leader starts it", n)
	}
	if _, err := e.svc.StartAdhoc(ctx, agents.AdhocPerson(alice), "fox", "alice"); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.claimed(a.Workspace.ID)
	e.pass()
	env, session := e.lastStart()
	if len(e.daemon.starts()) != 2 || env["QITS_TOKEN"] != "secret-"+a.AgentID+"-2" || session != "session-1" {
		t.Fatalf("the next start: token %v, session %v", env["QITS_TOKEN"], session)
	}
}

// A node-placed ad-hoc agent exposes its node name in host, refuses admin=true and workspace-home
// mismatches, and is not prematurely stopped by driveAdhoc while its node placement is in flight.
func TestNodePlacedAdhocAgent(t *testing.T) {
	e := newAdhocEnv(t)
	ctx := context.Background()

	// Admin=true is refused for node-placed ad-hoc agents.
	_, err := e.svc.CreateAdhoc(ctx, agents.AdhocRequest{
		Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits",
		Name: "boss", Admin: true, Home: apigen.WorkspaceHomeNodes.String(),
	})
	if r := refusal(t, err, 403); r.Code != agents.CodeAdhocAdminOnly {
		t.Fatalf("node admin create: %+v", r)
	}

	// Non-admin node-placed creation succeeds and exposes slot.Node as host in both AdhocAgent and Agent views.
	a, err := e.svc.CreateAdhoc(ctx, agents.AdhocRequest{
		Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits",
		Name: "cloud-fox", Home: apigen.WorkspaceHomeNodes.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if a.Admin || a.Host != "ws-proof" || a.Workspace.Host == nil || *a.Workspace.Host != "ws-proof" || a.Workspace.LeaseID != nil {
		t.Fatalf("created node adhoc: host=%q ws=%+v", a.Host, a.Workspace)
	}
	view, err := e.svc.Get(ctx, uuid.MustParse(a.AgentID))
	if err != nil {
		t.Fatal(err)
	}
	if view.Host != "ws-proof" || !enum.Or(view.Adhoc) {
		t.Fatalf("agent view host: %+v", view)
	}
	ok, err := e.svc.IsNodeNonAdminAdhoc(ctx, agents.AdhocPerson(alice), a.AgentID)
	if err != nil || !ok {
		t.Fatalf("IsNodeNonAdminAdhoc: %v %v", ok, err)
	}

	// Reusing a local-leased workspace with home=nodes (and vice versa) is refused with 409.
	local := e.adhoc("local-owl")
	_, err = e.svc.CreateAdhoc(ctx, agents.AdhocRequest{
		Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits",
		Name: "mismatch-one", Workspace: local.Workspace.WorkspaceID, Home: apigen.WorkspaceHomeNodes.String(),
	})
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocOtherHome {
		t.Fatalf("local ws with home=nodes: %+v", r)
	}
	_, err = e.svc.CreateAdhoc(ctx, agents.AdhocRequest{
		Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits",
		Name: "mismatch-two", Workspace: a.Workspace.WorkspaceID,
	})
	if r := refusal(t, err, 409); r.Code != agents.CodeAdhocOtherHome {
		t.Fatalf("node ws with lease default: %+v", r)
	}

	// While a node-placed workspace is placing asynchronously (STOPPED + CommissionedTokenID != nil,
	// or STOPPED + QueuedAt != nil, or PROVISIONING before ContainerID is written), driveAdhoc must
	// NOT prematurely mark the agent STOPPED.
	for name, mutate := range map[string]func(*store.Workspace){
		"in-flight token before RecordContainer": func(w *store.Workspace) {
			w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
			w.ContainerID, w.QueuedAt = nil, nil
			w.CommissionedTokenID = ptr("tok-in-flight")
		},
		"waiting for room": func(w *store.Workspace) {
			w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
			w.ContainerID, w.CommissionedTokenID = nil, nil
			w.QueuedAt = ptr(time.Now())
		},
		"provisioning without ContainerID": func(w *store.Workspace) {
			w.RuntimeStatus = apigen.WorkspaceRuntimeStatusProvisioning.String()
			w.ContainerID, w.QueuedAt = nil, nil
			w.CommissionedTokenID = ptr("tok-prov")
		},
	} {
		w, err := e.q.GetWorkspace(ctx, a.Workspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		mutate(&w)
		if _, err := e.q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
			t.Fatal(err)
		}
		e.pass()
		row := e.row(a.AgentID)
		if row.RunState != apigen.AgentRunStateRunning.String() {
			t.Fatalf("%s: driveAdhoc prematurely stopped agent: runState=%s", name, row.RunState)
		}
	}

	// Once placement fails/stops (no token, no queued_at, STOPPED), driveAdhoc marks the agent STOPPED.
	w, err := e.q.GetWorkspace(ctx, a.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String()
	w.ContainerID, w.CommissionedTokenID, w.QueuedAt = nil, nil, nil
	if _, err := e.q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if row := e.row(a.AgentID); row.RunState != apigen.AgentRunStateStopped.String() {
		t.Fatalf("after stop: expected STOPPED, got %s", row.RunState)
	}
}

// A node-placed ad-hoc agent (home="nodes", daemon_api_token IS NULL) launches its harness over a
// real daemonhost reverse tunnel once the workspace connects and is RUNNING, transitioning phase
// from PROVISIONING/STARTING to READY with sessionId and commandId recorded (qits-6194).
func TestNodePlacedAdhocAgentStartsThroughReadyPhase(t *testing.T) {
	srv := testkit.Start(t)
	ctx := context.Background()
	q := store.New(srv.Deps.DB)
	projects := newProjects()
	projects.decls = []agents.ProjectDecl{{Slug: "qits"}}
	projects.repos = []lifecycle.Repository{{ID: repoID, Name: "qits-qits"}}
	projects.assigned = map[string][]agents.WorkItem{}
	repos := &lt.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
		repoID: {ID: repoID, Name: "qits-qits", ProjectID: projectID, ProjectSlug: "qits", MainBranch: "main"},
	}}
	settings := config.AgentDefaults()
	settings.SweepInterval = time.Hour
	settings.ActivitySweepInterval = time.Hour
	settings.StandingReconcileInterval = time.Hour
	settings.SettleBeforeTurn = 0
	svc := agents.New(&agents.Service{
		Settings:     settings,
		Domain:       "example.test",
		DB:           srv.Deps.DB,
		Lifecycle:    &fakeLife{q: q, room: 100},
		Repositories: repos,
		Projects:     projects,
		Daemon:       agents.DaemonHost{Host: srv.Deps.Daemons},
		Tokens:       &fakeTokens{},
		Bus:          srv.Bus,
	})
	srv.Deps.Daemons.Registry.Listen(svc.Listener())
	runCtx, cancel := context.WithCancel(ctx)
	svc.Run(runCtx)
	t.Cleanup(func() {
		cancel()
		svc.Wait()
	})
	if !svc.AwaitIdle(10 * time.Second) {
		t.Fatal("scheduler never went idle")
	}

	created, err := svc.CreateAdhoc(ctx, agents.AdhocRequest{
		Caller: agents.AdhocPerson(alice), By: "alice", ProjectID: "qits",
		Name: "cyan-panda", Harness: apigen.AgentHarnessClaude.String(),
		Home: apigen.WorkspaceHomeNodes.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.MustParse(created.AgentID)
	if view, err := svc.Get(ctx, id); err != nil || phase(view) != apigen.AgentPhaseProvisioning.String() {
		t.Fatalf("before daemon connects: phase=%q err=%v", phase(view), err)
	}

	// Simulate lifecycle minting the workspace token (without a per-workspace daemon_api_token,
	// matching node-placed composeSpec) and the workspace daemon connecting over /workspaces/daemon/{id}.
	const wsSubject = "tok-workspace-node-adhoc"
	if _, err := srv.Deps.DB.Exec(ctx,
		"update workspace set commissioned_token_id = 'tok-ws', commissioned_token_subject = $2 where id = $1",
		created.Workspace.ID, wsSubject); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var startReqs []agents.StartRequest
	var startAuth []string
	d := &daemontest.Daemon{
		Base:           srv.URL,
		WorkspaceID:    strconv.FormatInt(created.Workspace.ID, 10),
		Bearer:         srv.Idp.MintSubject(t, wsSubject, "qits:agent"),
		DialBackBearer: srv.Idp.MintSubject(t, wsSubject, "qits:agent"),
		API: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/"+daemonhost.AgentWorktrees) {
				var req agents.StartRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				startReqs = append(startReqs, req)
				startAuth = append(startAuth, r.Header.Get("Authorization"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"commandId":"cmd-node-1","sessionId":"sess-node-1","launched":true,"resumed":false}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}),
	}
	if code := d.Connect(t); code != 101 {
		t.Fatalf("daemon connect: %d", code)
	}
	d.Next(t) // ack
	if !svc.AwaitIdle(10 * time.Second) {
		t.Fatal("scheduler never went idle after connect")
	}

	// Workspace finishes provisioning and becomes RUNNING; scheduler pass must launch the harness.
	w, err := q.GetWorkspace(ctx, created.Workspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.RuntimeStatus = apigen.WorkspaceRuntimeStatusRunning.String()
	if _, err := q.UpdateWorkspace(ctx, updateOf(w)); err != nil {
		t.Fatal(err)
	}
	// Before the pass runs, the view is in STARTING (workspace RUNNING + daemon connected, not yet started).
	if view, err := svc.Get(ctx, id); err != nil || phase(view) != apigen.AgentPhaseStarting.String() {
		t.Fatalf("before launch pass: phase=%q err=%v", phase(view), err)
	}

	svc.Reconcile(ctx)
	if !svc.AwaitIdle(10 * time.Second) {
		t.Fatal("scheduler never went idle after reconcile")
	}

	mu.Lock()
	reqs := append([]agents.StartRequest(nil), startReqs...)
	auths := append([]string(nil), startAuth...)
	mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 harness launch over tunnel, got %d", len(reqs))
	}
	if auths[0] != "Bearer "+srv.Deps.Config.DaemonAPIToken {
		t.Fatalf("daemon auth=%q, want service token", auths[0])
	}
	if !reqs[0].Adhoc || reqs[0].AgentID != created.AgentID || reqs[0].Harness != apigen.AgentHarnessClaude.String() {
		t.Fatalf("unexpected start request: %+v", reqs[0])
	}

	ready, err := svc.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if ready.RunState.String() != apigen.AgentRunStateRunning.String() ||
		phase(ready) != apigen.AgentPhaseReady.String() ||
		ready.SessionID == nil || *ready.SessionID != "sess-node-1" {
		t.Fatalf("after launch: runState=%s phase=%q sessionId=%v", ready.RunState, phase(ready), ready.SessionID)
	}
	adhocView, err := svc.AdhocAgent(ctx, agents.AdhocPerson(alice), created.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	if adhocView.CommandID == nil || *adhocView.CommandID != "cmd-node-1" || !adhocView.Workspace.DaemonConnected {
		t.Fatalf("adhoc view after launch: commandId=%v connected=%v", adhocView.CommandID, adhocView.Workspace.DaemonConnected)
	}
}
