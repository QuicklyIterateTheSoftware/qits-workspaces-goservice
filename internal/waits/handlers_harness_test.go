package waits_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/selection"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// fakeItems is qits-projects' work items, as Java FakeWorkItemLookup.
type fakeItems struct {
	mu    sync.Mutex
	items []waits.WorkItem
}

func (f *fakeItems) add(i waits.WorkItem) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items = append(f.items, i)
}

func (f *fakeItems) FindWorkItem(_ context.Context, ref string) (waits.WorkItem, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, i := range f.items {
		if i.ID == ref || i.QualifiedID == ref {
			return i, true, nil
		}
	}
	return waits.WorkItem{}, false, nil
}

func (f *fakeItems) Lifecycles(context.Context) (map[string][]string, error) {
	return map[string][]string{"TICKET": {"REPORTED", "VERIFIED", "DONE", "DROPPED"}, "ISSUE": {"OPEN", "RESOLVED", "OBSOLETE"}}, nil
}

// api is the wait routes over a fresh database, behind the route table's role
// checks and a fake idp.
type apiServer struct {
	url   string
	idp   *testkit.Idp
	svc   *waits.Service
	q     *store.Queries
	items *fakeItems
	repos *lifecycletest.Repos
	// projectsDown: qits-projects cannot tell a project's other id.
	projectsDown atomic.Bool
}

func startAPI(t *testing.T) *apiServer {
	t.Helper()
	pool := testkit.Database(t)
	repos := &lifecycletest.Repos{Byid: map[string]lifecycle.RepositoryWithProject{
		lifecycletest.RepoID: {ID: lifecycletest.RepoID, Name: "invoices", ProjectID: lifecycletest.ProjectID, MainBranch: "master"}}}
	items := &fakeItems{}
	s := &apiServer{items: items, repos: repos, q: store.New(pool)}
	svc := waits.New(&waits.Service{DB: pool, Bus: &testkit.Bus{}, Repositories: repos, WorkItems: items, Lifecycles: items, ProjectID: s.projectID, ProjectSlug: s.projectSlug,
		Settings: waits.DefaultSettings, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	served, gate := waits.API{Service: svc}, apitest.Gate(idp.Validator())
	apigen.RegisterWaitController(mux, served, gate, apitest.Failed)
	apigen.RegisterAgentWaitController(mux, served, gate, apitest.Failed)
	apigen.RegisterDeskWaitController(mux, served, gate, apitest.Failed)
	apigen.RegisterProjectAgentWaitController(mux, served, gate, apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url, s.idp, s.svc = srv.URL, idp, svc
	return s
}

func (s *apiServer) projectID(_ context.Context, slug string) (string, bool, error) {
	if s.projectsDown.Load() {
		return "", false, errors.New("connection refused")
	}
	if slug != "qits" {
		return "", false, nil
	}
	return lifecycletest.PlatformProjectID, true, nil
}

func (s *apiServer) projectSlug(_ context.Context, id string) (string, error) {
	if s.projectsDown.Load() {
		return "", errors.New("connection refused")
	}
	return lifecycletest.SlugOf(id), nil
}

// bearer is a token for subject (its preferred_username) with roles and more
// claims, as Java's ContractBearers.caller and DaemonMachineTokens.tokenWithClaims.
func (s *apiServer) bearer(t *testing.T, subject string, claims map[string]any, roles ...string) string {
	t.Helper()
	more := map[string]any{"sub": subject, "preferred_username": subject}
	for k, v := range claims {
		more[k] = v
	}
	return s.idp.MintWith(t, more, roles...)
}

type answer struct {
	status int
	body   []byte
}

func (a answer) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(a.body, &m); err != nil {
		t.Fatalf("not a JSON object (%d): %s", a.status, a.body)
	}
	return m
}

func (a answer) message(t *testing.T) string {
	t.Helper()
	m, _ := a.json(t)["message"].(string)
	return m
}

func (a answer) waits(t *testing.T) []any {
	t.Helper()
	l, ok := a.json(t)["waits"].([]any)
	if !ok {
		t.Fatalf("no waits: %s", a.body)
	}
	return l
}

func (s *apiServer) raw(t *testing.T, method, path, bearer string, body []byte, header http.Header) answer {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, s.url+path, r)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return answer{res.StatusCode, out}
}

func (s *apiServer) do(t *testing.T, method, path, bearer string, body any) answer {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	return s.raw(t, method, path, bearer, raw, nil)
}

// agent inserts an ACTIVE agent of repository repo whose credential's subject is subject.
func (s *apiServer) agent(t *testing.T, id uuid.UUID, repo, subject string) {
	t.Helper()
	ctx := context.Background()
	w, b := "w-wait-access-"+id.String(), "ticket/w-wait-access"
	if _, err := s.q.InsertAgent(ctx, store.InsertAgentParams{ID: id, RepositoryID: repo, WorkID: &w,
		WrapperBranch: &b, Harness: apigen.AgentHarnessClaude.String(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if subject != "" {
		s.exec(t, "update agent_worktree set commissioned_token_subject = $2 where id = $1", id, subject)
	}
}

func (s *apiServer) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.svc.DB.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// releaseRequestSelection is the JSON form of a wait on release request rr reaching FINALIZED.
func releaseRequestSelection(t *testing.T, rr string) string {
	t.Helper()
	id, _ := selection.NewCondition("releaseRequestId", selection.Exact, rr)
	st, _ := selection.NewCondition("state", selection.Exact, "FINALIZED")
	sel, err := selection.New("ReleaseRequestStateChanged", [][]selection.Condition{{id, st}})
	if err != nil {
		t.Fatal(err)
	}
	return sel.JSON()
}

// seedWait inserts an OPEN wait as the Java provider states do.
func (s *apiServer) seedWait(t *testing.T, p store.InsertWaitParams) {
	t.Helper()
	now := time.Now()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.ExpiresAt == nil {
		e := p.CreatedAt.Add(2 * time.Hour)
		p.ExpiresAt = &e
	}
	if _, err := s.q.InsertWait(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

func contains(t *testing.T, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Errorf("%q does not contain %q", got, want)
	}
}

func ptr[T any](v T) *T { return &v }
