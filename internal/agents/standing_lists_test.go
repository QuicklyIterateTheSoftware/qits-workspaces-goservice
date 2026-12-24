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
		"a project without its id":   `{"entries":[{"project":{"slug":"qits","standingAgents":[]}}]}`,
		"a project without agents":   `{"entries":[{"project":{"id":"` + projectID + `","slug":"qits"}}]}`,
		"an agent without its name":  `{"entries":[{"project":{"id":"` + projectID + `","slug":"qits","standingAgents":[{}]}}]}`,
		"a project without its slug": `{"entries":[{"project":{"id":"` + projectID + `","standingAgents":[{"name":"developer"}]}}]}`,
	} {
		kept(what, pass(body, assigned), "could not list projects")
	}
	for what, body := range map[string]string{
		"an empty work body":     ``,
		"no entities":            `{}`,
		"null entities":          `{"entities":null}`,
		"an item without its id": `{"entities":[{"qualifiedId":"qits-10"}]}`,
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
