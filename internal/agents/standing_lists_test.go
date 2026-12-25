package agents_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/agents"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
)

// listedProjects reads the two lists of a reconcile pass with the real client, so a test answers
// them as qits-projects would.
type listedProjects struct {
	*fakeProjects
	client *agents.ProjectsClient
}

func (p *listedProjects) ListProjects(ctx context.Context) ([]agents.ProjectDecl, error) {
	return p.client.ListProjects(ctx)
}

func (p *listedProjects) ListAssignedWork(ctx context.Context, project string, agentID uuid.UUID, name string) ([]agents.WorkItem, error) {
	return p.client.ListAssignedWork(ctx, project, agentID, name)
}

func (p *listedProjects) Repositories(context.Context, string) ([]lifecycle.Repository, error) {
	return []lifecycle.Repository{{ID: repoID, Name: "qits-qits", MainBranch: "main"}}, nil
}

type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(b)
}

func (l *lockedLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.buf.Reset()
	return l.buf.String()
}

// qits-4380: a pass whose lists are not whole retires no agent and releases no claim, and warns.
// A real empty list does both.
func TestAStandingPassActsOnWholeListsOnly(t *testing.T) {
	const (
		project  = `{"project":{"id":"` + projectID + `","slug":"qits","standingAgents":[{"name":"developer"}]}}`
		declared = `{"entries":[` + project + `]}`
		item     = `{"id":"item-1","qualifiedId":"qits-10","archetype":"TICKET","status":"IMPLEMENTING"}`
		assigned = `{"entities":[` + item + `]}`
	)
	var mu sync.Mutex
	projects, work := declared, assigned
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/work") {
			_, _ = io.WriteString(w, work)
			return
		}
		_, _ = io.WriteString(w, projects)
	}))
	defer srv.Close()
	e := newEnv(t)
	// The passes run only when asked for: the fixture's service, whose startup pass lists no
	// project, ends first, and the one under test has no loop.
	e.cancel()
	e.svc.Wait()
	log := &lockedLog{}
	svc := agents.New(&agents.Service{Settings: e.svc.Settings, Domain: "example.test", DB: e.db, Lifecycle: e.life,
		Repositories: e.repos, Daemon: e.daemon, Tokens: e.tokens, Bus: e.bus, Log: slog.New(slog.NewTextHandler(log, nil)),
		Projects: &listedProjects{e.projects, &agents.ProjectsClient{URL: srv.URL}}})
	ctx := context.Background()
	pass := func(listed, held string) string {
		mu.Lock()
		projects, work = listed, held
		mu.Unlock()
		log.take()
		svc.ReconcileStandingAgents(ctx)
		return log.take()
	}
	pass(declared, assigned)
	active, err := e.q.ListActiveStandingAgents(ctx)
	if err != nil || len(active) != 1 || active[0].CommissionedTokenID == nil {
		t.Fatalf("the agent: %+v %v", active, err)
	}
	agent, token := active[0].ID, *active[0].CommissionedTokenID
	kept := func(what, logs, warning string) {
		t.Helper()
		if a, err := e.q.GetAgent(ctx, agent); err != nil || a.State != apigen.AgentStateActive.String() {
			t.Fatalf("%s retired the agent: %s %v", what, a.State, err)
		}
		if claims, err := e.q.ListOpenStandingClaimsByAgent(ctx, agent); err != nil || len(claims) != 1 {
			t.Fatalf("%s released the claim: %v %v", what, claims, err)
		}
		if slices.Contains(e.tokens.deletedIDs(), token) {
			t.Fatalf("%s deleted the token", what)
		}
		if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, warning) {
			t.Fatalf("%s: logs %q", what, logs)
		}
	}
	for what, body := range map[string]string{
		"an empty body":              ``,
		"no entries":                 `{}`,
		"null entries":               `{"entries":null}`,
		"no project":                 `{"entries":[{}]}`,
		"a project without agents":   `{"entries":[{"project":{"id":"` + projectID + `","slug":"qits"}}]}`,
		"an agent without its name":  `{"entries":[{"project":{"id":"` + projectID + `","slug":"qits","standingAgents":[{}]}}]}`,
		"a project without its slug": `{"entries":[{"project":{"id":"` + projectID + `","standingAgents":[{"name":"developer"}]}}]}`,
	} {
		kept(what, pass(body, assigned), "could not list projects")
	}
	for what, body := range map[string]string{
		"an empty work body":      ``,
		"no entities":             `{}`,
		"null entities":           `{"entities":null}`,
		"an item without its ids": `{"entities":[{"title":"x"}]}`,
	} {
		kept(what, pass(declared, body), "claim settle failed")
	}

	pass(declared, `{"entities":[]}`)
	if claims, err := e.q.ListOpenStandingClaimsByAgent(ctx, agent); err != nil || len(claims) != 0 {
		t.Fatalf("no assigned work left the claim open: %v %v", claims, err)
	}
	pass(`{"entries":[]}`, assigned)
	if a, err := e.q.GetAgent(ctx, agent); err != nil || a.State != apigen.AgentStateRemoved.String() {
		t.Fatalf("no projects left the agent %s %v", a.State, err)
	}
	if !slices.Contains(e.tokens.deletedIDs(), token) {
		t.Fatal("no projects left the agent's token")
	}
}

// qits-4964: a standing agent is found and kept by its project's slug. Whether its row has the slug or only
// the UUID, it is neither retired nor made anew, and its token stays, while qits-projects cannot tell the
// one from the other; and a new agent waits for the UUID that its token names.
func TestAStandingAgentStaysWhileItsProjectCannotBeLookedUp(t *testing.T) {
	declared := []agents.ProjectDecl{{Slug: "qits", StandingAgents: []agents.StandingAgentDecl{{Name: "developer", Description: "dev"}}}}
	undeclared := []agents.ProjectDecl{{Slug: "qits"}}
	start := func(t *testing.T) (*env, *standingProjects, *agents.Service) {
		e := newEnvWith(t, func(s *agents.Service) { s.Projects = nil }) // the test runs the passes
		sp := &standingProjects{fakeProjects: e.projects, projects: declared,
			repos: map[string][]lifecycle.Repository{"qits": {{ID: repoID, Name: "qits-qits"}}}}
		return e, sp, e.process(sp)
	}
	set := func(sp *standingProjects, projects []agents.ProjectDecl, down bool, slugs map[string]string) {
		sp.mu.Lock()
		sp.projects = projects
		sp.mu.Unlock()
		sp.fakeProjects.mu.Lock()
		sp.slugsDown, sp.slugs = down, slugs
		sp.fakeProjects.mu.Unlock()
	}
	known := map[string]string{projectID: "qits"}
	for name, c := range map[string]struct {
		slug     any
		projects []agents.ProjectDecl
		down     bool
		slugs    map[string]string
	}{
		"away":                                 {"qits", declared, true, known},
		"away, the row without a slug":         {nil, declared, true, known},
		"unknown to qits-projects by its UUID": {"qits", declared, false, nil},
		"there, the row without a slug":        {nil, declared, false, known},
		"not declared, but away":               {"qits", undeclared, true, known},
		"not declared, away, without a slug":   {nil, undeclared, true, known},
	} {
		t.Run(name, func(t *testing.T) {
			e, sp, svc := start(t)
			svc.ReconcileStandingAgents(t.Context())
			dev := e.onlyStanding()
			if deref(dev.ProjectID) != projectID || deref(dev.ProjectSlug) != "qits" || dev.CommissionedTokenID == nil {
				t.Fatalf("the agent: %+v", dev)
			}
			e.exec(`update agent_worktree set project_slug = $2 where id = $1`, dev.ID, c.slug)
			set(sp, c.projects, c.down, c.slugs)
			svc.ReconcileStandingAgents(t.Context())
			after := e.onlyStanding() // no token deleted, no slot stopped
			if after.ID != dev.ID || deref(after.CommissionedTokenID) != *dev.CommissionedTokenID || after.RunState != dev.RunState {
				t.Errorf("the agent was %+v\nis %+v", dev, after)
			}
		})
	}
	t.Run("the git host does not list the wrapper, the row without a slug", func(t *testing.T) {
		e, sp, svc := start(t)
		svc.ReconcileStandingAgents(t.Context())
		dev := e.onlyStanding()
		e.exec(`update agent_worktree set project_slug = null where id = $1`, dev.ID)
		sp.mu.Lock()
		sp.repos = nil
		sp.mu.Unlock()
		set(sp, declared, false, known)
		svc.ReconcileStandingAgents(t.Context())
		if after := e.onlyStanding(); after.ID != dev.ID || deref(after.CommissionedTokenID) != deref(dev.CommissionedTokenID) {
			t.Errorf("the agent was %+v\nis %+v", dev, after)
		}
	})
	t.Run("a new agent", func(t *testing.T) {
		e, sp, svc := start(t)
		for _, down := range []bool{true, false} {
			set(sp, declared, down, nil)
			svc.ReconcileStandingAgents(t.Context())
			if active, err := e.q.ListActiveStandingAgents(t.Context()); err != nil || len(active) != 0 || len(e.tokens.projects) != 0 {
				t.Fatalf("made without its project's UUID: %+v %v, tokens %q", active, err, e.tokens.projects)
			}
		}
		set(sp, declared, false, known)
		svc.ReconcileStandingAgents(t.Context())
		if dev := e.onlyStanding(); deref(dev.ProjectID) != projectID || !slices.Equal(e.tokens.projects, []string{projectID}) ||
			!slices.Equal(e.tokens.named, []string{dev.ID.String()}) {
			t.Errorf("the agent %+v, tokens for %q of %q", dev, e.tokens.projects, e.tokens.named)
		}
	})
	t.Run("declared no more", func(t *testing.T) {
		e, sp, svc := start(t)
		svc.ReconcileStandingAgents(t.Context())
		dev := e.onlyStanding()
		set(sp, undeclared, false, known)
		svc.ReconcileStandingAgents(t.Context())
		if got := e.row(dev.ID.String()).State; got != apigen.AgentStateRemoved.String() {
			t.Errorf("the agent is %s", got)
		}
	})
}
