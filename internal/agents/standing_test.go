package agents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/daemonproto"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/notify"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
)

func TestStandingGitRefs(t *testing.T) {
	now := time.Now()
	tooLong := "qits-" + strings.Repeat("a", 250)
	claims := []store.StandingAgentClaim{
		{QualifiedID: "qits-2", Archetype: "ticket"},
		{QualifiedID: "qits-1", Archetype: "EPIC"},
		{QualifiedID: "qits-2", Archetype: "TICKET"}, // duplicate
		{QualifiedID: "qits-3", Archetype: "TICKET", ReleasedAt: &now},
		{QualifiedID: "qits-4", Archetype: "FEATURE"},
		{QualifiedID: "qits-5", Archetype: "TASK"},
		{QualifiedID: "qits 6", Archetype: "TICKET"},
		{QualifiedID: "qits..7", Archetype: "TICKET"},
		{QualifiedID: "qits@{8}", Archetype: "TICKET"},
		{QualifiedID: "qits*9", Archetype: "TICKET"},
		{QualifiedID: "qits\t10", Archetype: "TICKET"},
		{QualifiedID: "", Archetype: "TICKET"},
		{QualifiedID: tooLong, Archetype: "TICKET"},
	}
	got := agents.StandingGitRefs(claims)
	want := []string{
		"refs/heads/epic/qits-1",
		"refs/heads/epic/qits-1-*",
		"refs/heads/ticket/qits-2",
		"refs/heads/ticket/qits-2-*",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("StandingGitRefs = %v, want %v", got, want)
	}

	var many []store.StandingAgentClaim
	for i := range 300 {
		many = append(many, store.StandingAgentClaim{
			QualifiedID: fmt.Sprintf("qits-%04d", i),
			Archetype:   "TICKET",
		})
	}
	if capped := agents.StandingGitRefs(many); len(capped) != 500 {
		t.Fatalf("expected 500 capped entries, got %d", len(capped))
	}
}

type standingProjects struct {
	*fakeProjects
	mu       sync.Mutex
	projects []agents.ProjectDecl
	repos    map[string][]lifecycle.Repository
	assigned map[string][]agents.WorkItem
}

func (p *standingProjects) ListProjects(context.Context) ([]agents.ProjectDecl, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agents.ProjectDecl(nil), p.projects...), nil
}

func (p *standingProjects) Repositories(_ context.Context, projID string) ([]lifecycle.Repository, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]lifecycle.Repository(nil), p.repos[projID]...), nil
}

func (p *standingProjects) ListAssignedWork(_ context.Context, projID string, _ uuid.UUID, assignee string) ([]agents.WorkItem, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agents.WorkItem(nil), p.assigned[projID+":"+assignee]...), nil
}

type fakeAgentConfigs struct {
	prompt string
}

// failingConfigs fails until it is given a configuration.
type failingConfigs struct {
	mu    sync.Mutex
	asked int
	found lifecycle.AgentConfigurations
}

func (c *failingConfigs) Fetch(ctx context.Context) (lifecycle.AgentConfigurationResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if c.found == nil {
		return lifecycle.AgentConfigurationResult{}, errors.New("qits-projects is away")
	}
	return c.found.Fetch(ctx)
}

// A named agent's first turn waits for the configuration (qits-5154): no default text, nothing claimed.
func TestAStandingAgentStartsOnceItsConfigurationIsFetched(t *testing.T) {
	for configured, want := range map[string]string{
		"configured first prompt": notify.WrapNotification("configured first prompt"),
		"":                        notify.WrapNotification(agents.DefaultStandingInitialPrompt),
	} {
		sp := &standingProjects{fakeProjects: newProjects(),
			projects: []agents.ProjectDecl{{Slug: "qits", Name: "Qits", StandingAgents: []agents.StandingAgentDecl{
				{Name: "developer", Description: "dev"}, {Name: "reviewer", Description: "rev"}}}},
			repos: map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}}}}
		configs := &failingConfigs{}
		e := newEnvWith(t, func(s *agents.Service) { s.Projects, s.AgentConfigs = sp, configs })
		ctx := context.Background()
		e.pass()
		rows, err := e.q.ListActiveStandingAgents(ctx)
		if err != nil || len(rows) != 2 || rows[0].WorkspaceID == nil || rows[1].WorkspaceID == nil {
			t.Fatalf("agents: %+v %v", rows, err)
		}
		e.up(*rows[0].WorkspaceID)
		e.up(*rows[1].WorkspaceID)
		e.pass()
		e.pass()
		if n := len(e.daemon.starts()); n != 0 {
			t.Fatalf("%d starts without the configuration", n)
		}
		// One failed fetch stands for both agents and for the passes right after it.
		if configs.asked != 1 {
			t.Fatalf("asked %d times", configs.asked)
		}
		for _, a := range rows {
			got := e.agentRow(a.ID)
			if got.RunState != apigen.AgentRunStateRunning.String() || got.StartedAt != nil || got.SaidID != nil || got.PendingText != nil || got.StartRefusal != nil {
				t.Fatalf("not started: %+v", got)
			}
		}

		configs.mu.Lock()
		configs.found = fakeAgentConfigs{prompt: configured}
		configs.mu.Unlock()
		later := time.Now().Add(31 * time.Second)
		e.svc.SetClock(func() time.Time { return later })
		e.pass()
		starts := e.daemon.starts()
		if len(starts) != 2 {
			t.Fatalf("%d starts with the configuration", len(starts))
		}
		for _, c := range starts {
			raw, _ := json.Marshal(c.body)
			var req agents.StartRequest
			if err := json.Unmarshal(raw, &req); err != nil || deref(req.Instruction) != want {
				t.Fatalf("first turn %q, want %q (%v)", deref(req.Instruction), want, err)
			}
		}
	}
}

func (c fakeAgentConfigs) Fetch(context.Context) (lifecycle.AgentConfigurationResult, error) {
	return lifecycle.AgentConfigurationResult{
		Document: lifecycle.AgentConfigurationDocument{
			Version: 2,
			Surfaces: []lifecycle.AgentSurfaceDocumentEntry{{
				Configuration: lifecycle.AgentSurfaceConfiguration{
					Surface:       "project.agent",
					InitialPrompt: c.prompt,
				},
			}},
		},
	}, nil
}

func TestStandingReconcileLifecycleAndSlotIsolation(t *testing.T) {
	sp := &standingProjects{
		fakeProjects: newProjects(),
		projects: []agents.ProjectDecl{{
			Slug: "qits",
			Name: "Qits",
			StandingAgents: []agents.StandingAgentDecl{{
				Name:        "developer",
				Description: "Standing dev",
				Surface:     "",
			}},
		}},
		repos: map[string][]lifecycle.Repository{
			"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}},
		},
		assigned: map[string][]agents.WorkItem{
			"qits:developer": {
				{ID: "item-open", QualifiedID: "qits-10", Archetype: "TICKET", Status: "IMPLEMENTING", Title: "Open item"},
				{ID: "item-verified", QualifiedID: "qits-11", Archetype: "TICKET", Status: "VERIFIED", Title: "Verified item"},
				{ID: "item-done", QualifiedID: "qits-12", Archetype: "TICKET", Status: "DONE", Title: "Done item"},
			},
		},
	}
	// Set before the service runs: its startup pass reads the same declarations as the test's passes.
	e := newEnvWith(t, func(s *agents.Service) {
		s.Projects = sp
		s.AgentConfigs = fakeAgentConfigs{prompt: "configured initial prompt"}
	})

	ctx := context.Background()
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()

	active, err := e.q.ListActiveStandingAgents(ctx)
	if err != nil || len(active) != 1 {
		t.Fatalf("expected 1 active standing agent, got %d (err=%v)", len(active), err)
	}
	sa := active[0]
	if deref(sa.AgentName) != "developer" || deref(sa.Surface) != agents.DefaultStandingSurface || deref(sa.Description) != "Standing dev" {
		t.Fatalf("unexpected standing agent metadata: %+v", sa)
	}
	if sa.CommissionedTokenID == nil || deref(sa.CommissionedTokenSubject) != "tok-project-agent-qits-developer" {
		t.Fatalf("standing agent token not commissioned: %+v", sa)
	}

	// Claims: open + verified should be open; done should not.
	claims, err := e.q.ListOpenStandingClaimsByAgent(ctx, sa.ID)
	if err != nil || len(claims) != 2 {
		t.Fatalf("expected 2 open claims (open + verified), got %d (err=%v)", len(claims), err)
	}
	wantRefs := []string{
		"refs/heads/ticket/qits-10", "refs/heads/ticket/qits-10-*",
		"refs/heads/ticket/qits-11", "refs/heads/ticket/qits-11-*",
	}
	if got := e.tokens.minted["qits-developer"]; !slices.Equal(got, wantRefs) {
		t.Fatalf("commissioned gitRefs = %v, want %v", got, wantRefs)
	}

	// Me lookup works.
	me, err := e.svc.Me(ctx, *sa.CommissionedTokenSubject)
	if err != nil || me.ID != sa.ID.String() || me.Kind.String() != apigen.AgentKindStanding.String() || me.Name != "developer" ||
		me.Project != "qits" {
		t.Fatalf("Me = %+v, err=%v", me, err)
	}
	if _, err := e.svc.Me(ctx, "nobody"); err == nil {
		t.Fatalf("expected 404 for unknown subject")
	}

	// Discard without force refuses (409).
	if _, err := e.svc.Discard(ctx, sa.ID, false, "alice"); err == nil {
		t.Fatalf("expected Discard without force to refuse active standing agent")
	} else if r, ok := lifecycle.AsRefusal(err); !ok || r.Status != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %v", err)
	}

	// Standing agent placed into its dedicated standing=true slot by Reconcile.
	e.pass()
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if sa.WorkspaceID == nil {
		t.Fatalf("standing agent was not placed")
	}
	slot, _ := e.q.GetWorkspace(ctx, *sa.WorkspaceID)
	if !slot.Standing {
		t.Fatalf("standing agent placed in non-standing slot %d", slot.ID)
	}

	// A WORK agent must NEVER place into the standing=true slot.
	d := e.dispatch("work-1", "do work")
	if d.Agent.WorkspaceRowID != nil && *d.Agent.WorkspaceRowID == slot.ID {
		t.Fatalf("WORK agent was placed into standing slot %d", slot.ID)
	}

	// Start request sends standing=true, surface, initialPrompt, omits workId/wrapperBranch.
	e.daemon.setLive(slot.ID, true)
	e.pass()
	var startReq agents.StartRequest
	foundStart := false
	for _, c := range e.daemon.starts() {
		if c.row == slot.ID {
			raw, _ := json.Marshal(c.body)
			if err := json.Unmarshal(raw, &startReq); err == nil && startReq.AgentID == sa.ID.String() {
				foundStart = true
				break
			}
		}
	}
	if !foundStart {
		t.Fatalf("expected POST agent-worktrees for standing agent")
	}
	if !startReq.Standing || startReq.Surface != "project.agent" || startReq.WorkID != "" || startReq.WrapperBranch != "" {
		t.Fatalf("unexpected standing StartRequest: %+v", startReq)
	}
	if deref(startReq.Instruction) != notify.WrapNotification("configured initial prompt") {
		t.Fatalf("unexpected initialPrompt: %q", deref(startReq.Instruction))
	}

	// Auto-resume: containerStopped keeps standing agent RUNNING.
	e.svc.Port().ContainerStopped(ctx, slot.ID, repoID, "system", "container crashed")
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if sa.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("containerStopped changed standing agent runState to %s, want RUNNING", sa.RunState)
	}

	// Auto-resume: harness killed keeps standing agent RUNNING.
	exitCode := 137
	e.svc.Listener().DaemonFrame(slot.ID, daemonproto.AgentHarnessExit{
		AgentID:   ptr(sa.ID.String()),
		StoppedBy: ptr(agents.StoppedByKilled),
		ExitCode:  &exitCode,
	})
	e.idle()
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if sa.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("diedUnasked changed standing agent runState to %s, want RUNNING", sa.RunState)
	}

	// Sweeps skip standing agents and standing slots.
	future := time.Now().Add(48 * time.Hour)
	e.svc.SetClock(func() time.Time { return future })
	e.pass()
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if sa.State != apigen.AgentStateActive.String() || sa.RunState != apigen.AgentRunStateRunning.String() {
		t.Fatalf("sweeps disturbed standing agent: state=%s runState=%s", sa.State, sa.RunState)
	}

	// Update metadata and close an item -> git-refs sync.
	sp.mu.Lock()
	sp.projects[0].StandingAgents[0].Description = "Updated dev"
	sp.assigned["qits:developer"][0].Status = "DONE"
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(ctx)
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if deref(sa.Description) != "Updated dev" {
		t.Fatalf("description not updated: %q", deref(sa.Description))
	}
	wantAfter := []string{"refs/heads/ticket/qits-11", "refs/heads/ticket/qits-11-*"}
	if got := e.tokens.minted[*sa.CommissionedTokenID]; !slices.Equal(got, wantAfter) {
		t.Fatalf("synced gitRefs = %v, want %v", got, wantAfter)
	}

	// Retire undeclared agent: REMOVED, harness yielded, IDP token deleted, clean slot checked with whole=true and discarded.
	tokID := *sa.CommissionedTokenID
	e.daemon.forget()
	sp.mu.Lock()
	sp.projects[0].StandingAgents = nil
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(ctx)
	e.idle()
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if sa.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("expected REMOVED after retirement, got %s", sa.State)
	}
	if len(e.daemon.callsTo(http.MethodPost, sa.ID.String()+"/yield")) == 0 {
		t.Fatalf("expected retired standing agent's harness to be yielded")
	}
	checks := e.daemon.callsTo(http.MethodGet, sa.ID.String()+"/cleanup-check")
	if len(checks) == 0 || checks[0].query != "whole=true" {
		t.Fatalf("expected whole=true cleanup check on retirement, got %+v", checks)
	}
	var discards []int64
	var announced []string
	e.life.read(func(f *fakeLife) {
		discards, announced = append([]int64(nil), f.discards...), append([]string(nil), f.removed...)
	})
	if !slices.Contains(discards, slot.ID) {
		t.Fatalf("expected clean dedicated slot %d to be discarded on retirement, got %v", slot.ID, discards)
	}
	if !slices.Contains(announced, fmt.Sprintf("%d:%s", slot.ID, lifecycle.RemovedNoAgentLeft)) {
		t.Fatalf("expected WorkspaceRemoved announcement for slot %d, got %v", slot.ID, announced)
	}
	if !slices.Contains(e.tokens.deletedIDs(), tokID) {
		t.Fatalf("expected token %s to be deleted on retirement", tokID)
	}
}

// A newly declared standing agent never receives a removed standing agent's workspace (qits-5680).
func TestNewlyDeclaredStandingAgentNeverReusesRetiredSlot(t *testing.T) {
	sp := &standingProjects{
		fakeProjects: newProjects(),
		projects: []agents.ProjectDecl{{
			Slug: "qits",
			Name: "Qits",
			StandingAgents: []agents.StandingAgentDecl{{
				Name:        "developer",
				Description: "Standing dev",
			}},
		}},
		repos: map[string][]lifecycle.Repository{
			"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}},
		},
	}
	e := newEnvWith(t, func(s *agents.Service) {
		s.Projects = sp
		s.AgentConfigs = fakeAgentConfigs{prompt: "init"}
	})
	ctx := context.Background()
	e.svc.ReconcileStandingAgents(ctx)
	e.pass()

	active, err := e.q.ListActiveStandingAgents(ctx)
	if err != nil || len(active) != 1 || active[0].WorkspaceID == nil {
		t.Fatalf("expected 1 placed standing agent, got %+v (%v)", active, err)
	}
	dev := active[0]
	oldSlot := *dev.WorkspaceID
	e.up(oldSlot)
	e.pass()

	// Stop the workspace (daemon disconnected) before retiring developer so oldSlot stays ACTIVE/STOPPED.
	e.daemon.setLive(oldSlot, false)
	e.setWorkspace(oldSlot, func(w *store.Workspace) { w.RuntimeStatus = apigen.WorkspaceRuntimeStatusStopped.String() })

	sp.mu.Lock()
	sp.projects[0].StandingAgents = nil
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(ctx)
	e.pass()

	if w := e.workspace(oldSlot); w.Status != apigen.WorkspaceStatusActive.String() {
		t.Fatalf("stopped retired slot %d should stay ACTIVE unchecked, got %s", oldSlot, w.Status)
	}

	// Declare a new standing agent (and also verify re-declaring the same name gets a fresh slot).
	sp.mu.Lock()
	sp.projects[0].StandingAgents = []agents.StandingAgentDecl{{Name: "reviewer", Description: "New standing agent"}}
	sp.mu.Unlock()
	e.svc.ReconcileStandingAgents(ctx)
	e.pass()

	active, err = e.q.ListActiveStandingAgents(ctx)
	if err != nil || len(active) != 1 || active[0].WorkspaceID == nil {
		t.Fatalf("expected 1 new standing agent, got %+v (%v)", active, err)
	}
	if *active[0].WorkspaceID == oldSlot {
		t.Fatalf("new standing agent %s reused retired standing slot %d", active[0].ID, oldSlot)
	}
	if w := e.workspace(*active[0].WorkspaceID); !w.Standing {
		t.Fatalf("new standing agent placed in non-standing slot %d", w.ID)
	}
}

// heldProjects answers one ListProjects with what sp declares when it is
// asked, but only once release is closed; read is closed when the list is taken.
type heldProjects struct {
	*standingProjects
	read, release chan struct{}
}

func (p *heldProjects) ListProjects(ctx context.Context) ([]agents.ProjectDecl, error) {
	list, err := p.standingProjects.ListProjects(ctx)
	close(p.read)
	<-p.release
	return list, err
}

// stalePass is a standing reconcile pass of one process that has read a
// project list declaring nobody and is held before it acts on it.
type stalePass struct {
	e *env
	// declared are the declarations a pass reads from now on: "developer".
	declared *standingProjects
	held     *heldProjects
	done     chan struct{}
}

func newStalePass(t *testing.T, before func(e *env)) *stalePass {
	t.Helper()
	// The env's own service runs no standing pass: the test runs them all.
	e := newEnvWith(t, func(s *agents.Service) { s.Projects = nil })
	if before != nil {
		before(e)
	}
	repos := map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits", MainBranch: "main"}}}
	project := agents.ProjectDecl{Slug: "qits", Name: "Qits"}
	old := &standingProjects{fakeProjects: e.projects, repos: repos, projects: []agents.ProjectDecl{project}}
	project.StandingAgents = []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}
	p := &stalePass{e: e, done: make(chan struct{}),
		declared: &standingProjects{fakeProjects: e.projects, repos: repos, projects: []agents.ProjectDecl{project}},
		held:     &heldProjects{standingProjects: old, read: make(chan struct{}), release: make(chan struct{})}}
	svc := e.process(p.held)
	go func() { defer close(p.done); svc.ReconcileStandingAgents(context.Background()) }()
	await(t, p.held.read, "the pass never read the project list")
	return p
}

// finish lets the held pass act on its old list and waits for its end.
func (p *stalePass) finish(t *testing.T) {
	t.Helper()
	close(p.held.release)
	await(t, p.done, "the held pass never ended")
}

// process is another process of the service on the same database, as during a
// start-first deploy; it runs no loops.
func (e *env) process(projects agents.Projects) *agents.Service {
	return agents.New(&agents.Service{Settings: e.svc.Settings, Domain: e.svc.Domain, DB: e.db, Lifecycle: e.life,
		Repositories: e.repos, Projects: projects, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus, Log: e.svc.Log})
}

func await(t *testing.T, done <-chan struct{}, failure string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal(failure)
	}
}

// standingLock is the key of the passes' advisory lock in the test's schema, as pg_locks shows it.
const standingLock = `locktype = 'advisory' and database = (select oid from pg_database where datname = current_database())
	and (classid::bigint << 32 | objid::bigint) = hashtextextended('standing-reconcile:' || current_schema(), 0)`

func (e *env) onlyStanding() store.AgentWorktree {
	e.t.Helper()
	active, err := e.q.ListActiveStandingAgents(context.Background())
	if err != nil || len(active) != 1 {
		e.t.Fatalf("expected 1 active standing agent, got %d (err=%v)", len(active), err)
	}
	if len(e.life.stops) != 0 || len(e.tokens.deletedIDs()) != 0 {
		e.t.Fatalf("slots %v stopped, tokens %v deleted", e.life.stops, e.tokens.deletedIDs())
	}
	return active[0]
}

func (e *env) insertStanding() store.AgentWorktree {
	e.t.Helper()
	now := time.Now().Truncate(time.Microsecond)
	a, err := e.q.InsertStandingAgent(context.Background(), store.InsertStandingAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID,
		ProjectSlug: ptr("qits"), AgentName: ptr("developer"),
		Surface: ptr(agents.DefaultStandingSurface), Description: ptr("dev"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

// qits-4377: a pass that read the project list before an agent was declared
// retired the agent the next pass created. Now the next pass waits for it.
func TestStandingPassesOfTwoProcessesDoNotOverlap(t *testing.T) {
	p := newStalePass(t, nil)
	next := p.e.process(p.declared)
	done := make(chan struct{})
	go func() { defer close(done); next.ReconcileStandingAgents(context.Background()) }()

	// Until the next pass waits for the lock, or, without one, is through.
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(20 * time.Second)
	overlapped := false
	for waiting := false; !waiting && !overlapped; {
		select {
		case <-done:
			overlapped = true
		case <-deadline:
			t.Fatal("the next pass neither waits nor ends")
		case <-tick.C:
			if err := p.e.db.QueryRow(context.Background(),
				"select exists (select from pg_locks where not granted and "+standingLock+")").Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	p.finish(t)
	await(t, done, "the next pass never ended")
	p.e.onlyStanding()
	if overlapped {
		t.Error("a pass ran while another was under way")
	}
}

// An agent that appears after a pass read its project list is not judged by
// that list, whoever created it.
func TestAStandingPassSparesAnAgentNewerThanItsProjectList(t *testing.T) {
	p := newStalePass(t, nil)
	a := p.e.insertStanding()
	p.finish(t)
	if got := p.e.onlyStanding(); got.ID != a.ID {
		t.Fatalf("agent %s is ACTIVE, want %s", got.ID, a.ID)
	}
}

// A pass that lost its lock (its connection broke) retires nobody: another
// pass may have confirmed the agent since.
func TestAStandingPassThatLostItsLockRetiresNobody(t *testing.T) {
	var a store.AgentWorktree
	p := newStalePass(t, func(e *env) { a = e.insertStanding() })
	if _, err := p.e.db.Exec(context.Background(),
		"select pg_terminate_backend(pid, 10000) from pg_locks where granted and "+standingLock); err != nil {
		t.Fatal(err)
	}
	p.e.process(p.declared).ReconcileStandingAgents(context.Background()) // confirms the agent
	p.finish(t)
	if got := p.e.onlyStanding(); got.ID != a.ID {
		t.Fatalf("agent %s is ACTIVE, want %s", got.ID, a.ID)
	}
}

func TestStandingOperationalEvents(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	slot, err := e.q.InsertStandingSlot(ctx, store.InsertStandingSlotParams{RepositoryID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Microsecond)
	sa, err := e.q.InsertStandingAgent(ctx, store.InsertStandingAgentParams{
		ID: uuid.Must(uuid.NewV7()), RepositoryID: repoID,
		ProjectSlug: ptr("qits"), AgentName: ptr("developer"),
		Surface: ptr(agents.DefaultStandingSurface), Description: ptr("dev"),
		Harness: apigen.AgentHarnessClaude.String(), CreatedAt: now, QueuedAt: &now,
	})
	if err != nil {
		t.Fatal(err)
	}
	sa.WorkspaceID = &slot.ID
	sa.RunState = apigen.AgentRunStateRunning.String()
	sa.CommissionedTokenID = ptr("tok-dev")
	sa.CommissionedTokenSubject = ptr("tok-project-agent-qits-developer")
	sa.CommissionedToken = ptr("secret")
	if _, err := e.q.UpdateAgent(ctx, agents.Params(sa)); err != nil {
		t.Fatal(err)
	}

	// 1. EntityAssigned opens claim, syncs git-refs, queues ASSIGNED turn.
	assignAt := now.Add(time.Second)
	if err := e.svc.OnStandingEntityAssigned(ctx, "ev-assign-1", agents.EntityAssignedEvent{
		EntityID: "01a250f3-0000-7000-8000-0000000e0001", ProjectID: projectID, Number: 100, QualifiedID: "qits-100",
		Archetype: "TICKET", Title: "Do thing", Assignee: ptr("developer"),
		ChangedBy: ptr("alice"), ChangedByName: ptr("Alice"), AssignedAt: &assignAt,
	}, assignAt); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if !strings.Contains(deref(sa.PendingText), "(Alice has assigned qits-100 to you)") {
		t.Fatalf("missing ASSIGNED turn: %q", deref(sa.PendingText))
	}
	if !slices.Equal(e.tokens.minted["tok-dev"], []string{"refs/heads/ticket/qits-100", "refs/heads/ticket/qits-100-*"}) {
		t.Fatalf("unexpected gitRefs after assign: %v", e.tokens.minted["tok-dev"])
	}

	// An assignment that does not say to whom releases nothing (qits-4382); one that says null does,
	// further down.
	var standing eventstream.Listener
	for _, l := range e.svc.Listeners() {
		if l.ConsumerID == agents.StandingAgentsID {
			standing = l
		}
	}
	assigned := func(id, assignee string) {
		t.Helper()
		if err := standing.Handle(ctx, nil, eventstream.Frame{ID: id, Name: agents.NameEntityAssigned, OccurredAt: assignAt.Add(time.Millisecond),
			Payload: `{"entityId":"01a250f3-0000-7000-8000-0000000e0001","projectId":"` + projectID + `","number":100,"qualifiedId":"qits-100","changedBy":"tok-project-agent-qits-developer","previousAssignee":"developer"` +
				assignee + `}`}); err != nil {
			t.Fatal(err)
		}
	}
	open := func() int {
		t.Helper()
		claims, err := e.q.ListOpenStandingClaimsByEntity(ctx, store.ListOpenStandingClaimsByEntityParams{EntityID: "01a250f3-0000-7000-8000-0000000e0001"})
		if err != nil {
			t.Fatal(err)
		}
		return len(claims)
	}
	assigned("ev-assign-unsaid", "")
	if open() != 1 {
		t.Fatal("an assignment without an assignee released the claim")
	}
	assigned("ev-assign-null", `,"assignee":null`)
	if open() != 0 {
		t.Fatal("an unassigned item kept its claim")
	}
	assigned("ev-assign-again", `,"assignee":"developer"`)
	if open() != 1 {
		t.Fatal("the item was not claimed again")
	}
	// The stream leaves out what is null, so an unassignment has no assignee but says claimed false (qits-5073).
	assigned("ev-assign-claimed", `,"claimed":true`)
	if open() != 1 {
		t.Fatal("an assignment that names nobody released the claim")
	}
	assigned("ev-assign-nobody", `,"claimed":false`)
	if open() != 0 {
		t.Fatal("an item unassigned on the stream kept its claim")
	}
	assignAt = assignAt.Add(10 * time.Millisecond)
	assigned("ev-assign-back", `,"assignee":"developer"`)
	if open() != 1 {
		t.Fatal("the item was not claimed again")
	}

	// Self-assignment opens claim silently.
	if err := e.svc.OnStandingEntityAssigned(ctx, "ev-assign-self", agents.EntityAssignedEvent{
		EntityID: "01a250f3-0000-7000-8000-0000000e0002", ProjectID: projectID, Number: 101, QualifiedID: "qits-101",
		Archetype: "EPIC", Title: "Self epic", Assignee: ptr("developer"),
		ChangedBy: sa.CommissionedTokenSubject, AssignedAt: ptr(assignAt.Add(time.Second)),
	}, assignAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if strings.Contains(deref(sa.PendingText), "qits-101") {
		t.Fatalf("self-assignment should not queue turn: %q", deref(sa.PendingText))
	}

	// 2. EntityCommented appends (never overwrites) and deduplicates redelivery.
	evComment := agents.EntityCommentedEvent{
		EntityID: "01a250f3-0000-7000-8000-0000000e0001", ProjectID: projectID, Number: 100, QualifiedID: "qits-100",
		Author: "bob", AuthorName: ptr("Bob"), ChangedBy: ptr("bob"),
	}
	if err := e.svc.OnStandingEntityCommented(ctx, "ev-comment-1", evComment); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.OnStandingEntityCommented(ctx, "ev-comment-1", evComment); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if strings.Count(deref(sa.PendingText), "(Bob just commented on qits-100)") != 1 {
		t.Fatalf("expected exactly one COMMENTED turn, got: %q", deref(sa.PendingText))
	}
	if !strings.Contains(deref(sa.PendingText), "<q.n>(Alice has assigned qits-100 to you)</q.n>\n\n<q.n>(Bob just commented on qits-100)</q.n>") {
		t.Fatalf("expected turns joined with \\n\\n, got: %q", deref(sa.PendingText))
	}

	// 3. EntityBlockChanged delivers BLOCK turn to neededBy holder.
	if err := e.svc.OnStandingEntityBlockChanged(ctx, "ev-block-1", agents.EntityBlockChangedEvent{
		EntityID: "01a250f3-0000-7000-8000-0000000d0001", ProjectID: projectID, Number: 50, QualifiedID: "qits-50",
		Blocked: true, Reason: ptr("waiting on API"), ChangedBy: ptr("carol"), ChangedByName: ptr("Carol"),
		NeededBy: []string{"01a250f3-0000-7000-8000-0000000e0001"},
	}); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if !strings.Contains(deref(sa.PendingText), "(qits-50, which qits-100 needs, was blocked by Carol: waiting on API)") {
		t.Fatalf("missing BLOCK turn: %q", deref(sa.PendingText))
	}

	// 4. EntityTransitioned delivers NEED turn and releases closed claim.
	if err := e.svc.OnStandingEntityTransitioned(ctx, "ev-trans-1", agents.EntityTransitionedEvent{
		TransitionedAt: ptr(assignAt.Add(10 * time.Second)),
		Entities: []agents.EntityTransitionedEntity{
			{EntityID: "01a250f3-0000-7000-8000-0000000d0001", Number: 50, QualifiedID: "qits-50", Status: "DONE", StatusBefore: ptr("IMPLEMENTING"),
				ChangedBy: ptr("dave"), ChangedByName: ptr("Dave"), NeededBy: []string{"01a250f3-0000-7000-8000-0000000e0001"}},
			{EntityID: "01a250f3-0000-7000-8000-0000000e0001", Number: 100, QualifiedID: "qits-100", Status: "DONE", StatusBefore: ptr("IMPLEMENTING"),
				ChangedBy: ptr("dave"), ChangedByName: ptr("Dave")},
		},
	}, assignAt.Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if !strings.Contains(deref(sa.PendingText), "(qits-50, which qits-100 needs, moved to DONE by Dave)") {
		t.Fatalf("missing NEED turn: %q", deref(sa.PendingText))
	}
	if !slices.Equal(e.tokens.minted["tok-dev"], []string{"refs/heads/epic/qits-101", "refs/heads/epic/qits-101-*"}) {
		t.Fatalf("expected only ent-2 refs left after ent-1 DONE, got %v", e.tokens.minted["tok-dev"])
	}

	// 5. ReleaseRequestThreadCommented delivers THREAD turn to standing agent by @mention.
	var tc agents.ThreadCommented
	tc.ProjectSlug = "qits"
	tc.ReleaseRequestQualifiedID = "qits-rr-9"
	tc.ThreadID = "thr-1"
	tc.CommentID = "cmt-1"
	tc.Revision = 1
	tc.Author = "reviewer"
	tc.Mentions = []string{"developer"}
	if err := e.svc.OnThreadCommented(ctx, tc, now); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if !strings.Contains(deref(sa.PendingText), "(reviewer commented on review thread thr-1 of qits-rr-9;") {
		t.Fatalf("missing THREAD turn: %q", deref(sa.PendingText))
	}

	// 6. BranchDeliveryChanged delivers failure turn to standing agent holding open claim for qits-101.
	sha := "abc123"
	fail := "CI"
	if err := e.svc.OnBranchDeliveryChanged(ctx, "ev-del-1", agents.BranchDeliveryChanged{
		ProjectSlug: "qits",
		Repository:  "qits-qits",
		Branch:      "epic/qits-101",
		QualifiedID: "qits-rr-1",
		FoldSha:     &sha,
		Step:        "FAILED",
		Failure:     &fail,
	}, now); err != nil {
		t.Fatal(err)
	}
	sa, _ = e.q.GetAgent(ctx, sa.ID)
	if !strings.Contains(deref(sa.PendingText), "fyi: your epic/qits-101 failed its build in qits-rr-1") {
		t.Fatalf("missing BranchDeliveryChanged turn: %q", deref(sa.PendingText))
	}
}
