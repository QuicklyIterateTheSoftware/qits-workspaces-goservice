package workspaceapi_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workspaceapi"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The ids the Java fixtures use.
var ()

type server struct {
	env    *lt.Env
	url    string
	idp    *testkit.Idp
	bearer string
}

func start(t *testing.T, systemURL string) *server {
	t.Helper()
	env := lt.New(t, systemURL)
	idp := testkit.NewIdp(t)
	mux := http.NewServeMux()
	// The operation of the tag that another package serves.
	type others struct {
		apigen.WorkspaceControllerEndpoints
	}
	apigen.RegisterWorkspaceController(mux, struct {
		workspaceapi.API
		others
	}{API: workspaceapi.API{Lifecycle: env.Service}}, apitest.Gate(idp.Validator()), apitest.Failed)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &server{env: env, url: srv.URL, idp: idp,
		bearer: idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)}
}

func (s *server) do(t *testing.T, method, path, bearer string, body []byte) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, _ := http.NewRequest(method, s.url+path, r)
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
	return res.StatusCode, out
}

// slot is the Java fixture's slot: row 1, ws-contract, of the fixture's
// repository.
func (s *server) slot(t *testing.T, runtime string, lease, target *uuid.UUID) store.Workspace {
	t.Helper()
	w, err := store.New(s.env.Service.DB).InsertSlot(t.Context(), store.InsertSlotParams{RepositoryID: lt.RepoID})
	if err != nil {
		t.Fatal(err)
	}
	if w.ID != 1 {
		t.Fatalf("the slot is row %d", w.ID)
	}
	w.WorkspaceID, w.RuntimeStatus, w.LeaseID, w.TargetID = "ws-contract", runtime, lease, target
	s.env.Row(t, w)
	return w
}

// The built routes check roles as the table says: no bearer 401, a role the
// route does not name 403, and an admitted role reaches the handler.
func TestBuiltRoutesCheckTheirRoles(t *testing.T) {
	s := start(t, "")
	s.slot(t, apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil)
	stranger := s.idp.Mint(t, "qits:ci-run")
	agent := s.idp.Mint(t, api.Agent)
	built := apitest.Served(workspaceapi.API{})
	n := 0
	for _, r := range built {
		n++
		path := strings.ReplaceAll(r.Path, "{id}", "1")
		if r.Path == "/workspaces/api/workspaces" {
			path += "?repositoryId=" + lt.RepoID
		}
		if code, _ := s.do(t, r.Method, path, "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s with no bearer: %d", r.Key(), code)
		}
		if code, _ := s.do(t, r.Method, path, stranger, nil); code != http.StatusForbidden {
			t.Errorf("%s as a stranger: %d", r.Key(), code)
		}
		code, body := s.do(t, r.Method, path, agent, nil)
		admitted := false
		for _, role := range r.Roles {
			admitted = admitted || role == api.Agent
		}
		if admitted == (code == http.StatusForbidden) || code == http.StatusNotImplemented {
			t.Errorf("%s as an agent (admitted %v): %d %s", r.Key(), admitted, code, body)
		}
	}
	if n != 8 {
		t.Fatalf("%d built routes, want 8", n)
	}
}

// A delivery desk acts only within its own project.
func TestTheDeskIsBoundToItsProject(t *testing.T) {
	s := start(t, "")
	s.slot(t, apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil)
	other := s.idp.MintWith(t, map[string]any{"project": uuid.NewString()}, api.Desk)
	code, body := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/stop-container", other, nil)
	if code != http.StatusForbidden || !strings.Contains(string(body), "The delivery desk may act only within its own project.") {
		t.Fatalf("another project's desk: %d %s", code, body)
	}
	own := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Desk)
	if code, body := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/stop-container", own, nil); code != http.StatusOK {
		t.Fatalf("its own project's desk: %d %s", code, body)
	}
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/77/stop-container", other, nil); code != http.StatusNotFound {
		t.Fatalf("an unknown row: %d", code)
	}
	s.env.Repos.ProjectsDown = true
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/stop-container", own, nil); code != http.StatusOK {
		t.Fatalf("its own project's desk, without the project's UUID: %d", code)
	}
	s.env.Repos.Down = true
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/stop-container", other, nil); code != http.StatusForbidden {
		t.Fatalf("a project that cannot be read: %d", code)
	}
}

// Bad ids and bodies are refused plainly.
func TestBadInput(t *testing.T) {
	s := start(t, "")
	s.slot(t, apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil)
	if code, body := s.do(t, http.MethodGet, "/workspaces/api/workspaces/abc", s.bearer, nil); code != http.StatusNotFound ||
		!strings.Contains(string(body), "Workspace not found: abc") {
		t.Fatalf("a bad id: %d %s", code, body)
	}
	if code, _ := s.do(t, http.MethodGet, "/workspaces/api/workspaces/99999999999999999999", s.bearer, nil); code != http.StatusNotFound {
		t.Fatalf("an id past int64: %d", code)
	}
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/discard", s.bearer, []byte("{")); code != http.StatusBadRequest {
		t.Fatalf("a broken body: %d", code)
	}
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/discard", s.bearer, bytes.Repeat([]byte(" "), 2<<20)); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a huge body: %d", code)
	}
	if code, body := s.do(t, http.MethodGet, "/workspaces/api/workspaces?repositoryId=nope", s.bearer, nil); code != http.StatusNotFound ||
		!strings.Contains(string(body), "Repository not found: nope") {
		t.Fatalf("an unknown repository: %d %s", code, body)
	}
	s.env.Repos.Down = true
	if code, body := s.do(t, http.MethodGet, "/workspaces/api/workspaces?repositoryId="+lt.RepoID, s.bearer, nil); code != http.StatusInternalServerError ||
		strings.Contains(string(body), "connection refused") {
		t.Fatalf("qits-projects down: %d %s", code, body)
	}
}
