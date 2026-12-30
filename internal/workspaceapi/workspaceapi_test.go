package workspaceapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api/apitest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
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
	if n != 12 {
		t.Fatalf("%d built routes, want 12", n)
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

// The delivery desk asks for a new container of its own workspace from inside its turn, and gets its
// answer (qits-5215); a person is refused meanwhile, and a plain agent's token never may.
func TestTheDeskRecreatesItsOwnWorkspace(t *testing.T) {
	s := start(t, "")
	lease := uuid.New()
	s.slot(t, apigen.WorkspaceRuntimeStatusRunning.String(), &lease, nil)
	desk, subject := s.env.ProjectAgent(t, 1, "desk")
	s.env.Daemons.Connect(lifecycle.DaemonInfo{RowID: 1})
	s.env.Daemons.Answers = map[string]lifecycle.CleanupAnswer{desk.String(): {Found: true, Check: lifecycle.CleanupCheck{Clean: true, Busy: true}}}
	s.env.Agents.Read(func(a *lt.Agents) { a.Works = map[uuid.UUID]lifecycle.Work{desk: lifecycle.WorkTurn} })
	const path = "/workspaces/api/workspaces/1/recreate-container"

	if code, body := s.do(t, http.MethodPost, path, s.bearer, nil); code != http.StatusBadRequest ||
		!strings.Contains(string(body), "AGENT_BUSY") || !strings.Contains(string(body), "standing agent desk is in a turn") {
		t.Fatalf("a person: %d %s", code, body)
	}
	if code, _ := s.do(t, http.MethodPost, path, s.idp.MintSubject(t, subject, api.Agent), nil); code != http.StatusForbidden {
		t.Fatalf("qits:agent: %d", code)
	}
	// Its name is no proof: the subject decides.
	named := s.idp.MintWith(t, map[string]any{"preferred_username": subject, "project": lt.ProjectID}, api.DeskAdmin)
	if code, body := s.do(t, http.MethodPost, path, named, nil); code != http.StatusBadRequest {
		t.Fatalf("somebody with the desk's name: %d %s", code, body)
	}
	bearer := s.idp.MintWith(t, map[string]any{"sub": subject, "preferred_username": "the desk", "project": lt.ProjectID}, api.DeskAdmin)
	read := func(raw []byte) (out struct {
		Workspace struct {
			RuntimeStatus       string
			LeaseID             string
			RecreateRequestedAt *time.Time
		}
		TechnicalProcessID *string
		AffectedAgentIDs   []string
	}) {
		t.Helper()
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return out
	}
	code, body := s.do(t, http.MethodPost, path, bearer, nil)
	got := read(body)
	if code != http.StatusOK || got.TechnicalProcessID != nil || got.Workspace.RecreateRequestedAt == nil ||
		got.Workspace.RuntimeStatus != "RUNNING" || got.Workspace.LeaseID != lease.String() || !slices.Equal(got.AffectedAgentIDs, []string{desk.String()}) {
		t.Fatalf("the desk: %d %s", code, body)
	}
	code, body = s.do(t, http.MethodGet, "/workspaces/api/workspaces/1", bearer, nil)
	if shown := read(body); code != http.StatusOK || shown.Workspace.RecreateRequestedAt == nil ||
		!shown.Workspace.RecreateRequestedAt.Equal(*got.Workspace.RecreateRequestedAt) {
		t.Fatalf("shown: %d %s", code, body)
	}
	w, err := store.New(s.env.Service.DB).GetWorkspace(t.Context(), 1)
	if err != nil || w.RecreateRequestedBy == nil || *w.RecreateRequestedBy != "the desk" {
		t.Fatalf("%+v %v", w, err)
	}
}

// The placement nodes (qits-5341): anyone reads them; a person, the system or the platform's desk sets
// them, a name nodes-control does not have is refused, and another project's desk may not.
func TestThePlacementNodes(t *testing.T) {
	s := start(t, "")
	s.env.WithNodes(t)
	const path = "/workspaces/api/placement-nodes"
	agent := s.idp.Mint(t, api.Agent)
	if code, body := s.do(t, http.MethodGet, path, agent, nil); code != http.StatusOK || strings.TrimSpace(string(body)) != `{"nodes":[]}` {
		t.Fatalf("an empty list: %d %s", code, body)
	}
	set := []byte(`{"nodes":["` + lt.NodeNas + `","` + lt.NodeLab + `"]}`)
	if code, _ := s.do(t, http.MethodPut, path, agent, set); code != http.StatusForbidden {
		t.Fatalf("qits:agent set it: %d", code)
	}
	other := s.idp.MintWith(t, map[string]any{"project": uuid.NewString()}, api.Desk, api.DeskAdmin)
	if code, body := s.do(t, http.MethodPut, path, other, set); code != http.StatusForbidden || !strings.Contains(string(body), "platform's delivery desk") {
		t.Fatalf("another project's desk: %d %s", code, body)
	}
	if code, body := s.do(t, http.MethodPut, path, s.bearer, []byte(`{"nodes":["moon"]}`)); code != http.StatusBadRequest ||
		!strings.Contains(string(body), "INVALID_PLACEMENT_NODES") || !strings.Contains(string(body), "moon") {
		t.Fatalf("an unknown node: %d %s", code, body)
	}
	code, body := s.do(t, http.MethodPut, path, s.bearer, set)
	var got apigen.PlacementNodes
	if code != http.StatusOK || json.Unmarshal(body, &got) != nil || len(got.Nodes) != 2 || got.Nodes[0].Name != lt.NodeNas ||
		got.Nodes[1].Position != 2 || got.Nodes[0].AddedBy == nil || *got.Nodes[0].AddedBy != "alice" {
		t.Fatalf("set: %d %s", code, body)
	}
	platform := s.idp.MintWith(t, map[string]any{"project": lt.PlatformProjectID, "preferred_username": "desk"}, api.Desk, api.DeskAdmin)
	if code, body := s.do(t, http.MethodPut, path, platform, []byte(`{"nodes":[]}`)); code != http.StatusOK || strings.TrimSpace(string(body)) != `{"nodes":[]}` {
		t.Fatalf("the platform's desk emptied it: %d %s", code, body)
	}
}

// Who may say that a node is the machine of an earlier one (qits-5997), and what the answers are.
func TestTheSameMachine(t *testing.T) {
	s := start(t, "")
	s.env.WithNodes(t)
	const path = "/workspaces/api/placement-nodes/same-machine"
	if _, err := s.env.Service.DB.Exec(t.Context(), "insert into placement_node (name, position, added_at) values ('gone', 1, now())"); err != nil {
		t.Fatal(err)
	}
	said := []byte(`{"node":"` + lt.NodeNas + `","before":"gone"}`)
	if code, _ := s.do(t, http.MethodPost, path, s.idp.Mint(t, api.Agent), said); code != http.StatusForbidden {
		t.Fatalf("qits:agent said it: %d", code)
	}
	other := s.idp.MintWith(t, map[string]any{"project": uuid.NewString()}, api.Desk, api.DeskAdmin)
	if code, body := s.do(t, http.MethodPost, path, other, said); code != http.StatusForbidden || !strings.Contains(string(body), "platform's delivery desk") {
		t.Fatalf("another project's desk: %d %s", code, body)
	}
	if code, body := s.do(t, http.MethodPost, path, s.bearer, said); code != http.StatusOK || strings.TrimSpace(string(body)) != `{"node":"nas","before":"gone","changed":1}` {
		t.Fatalf("said: %d %s", code, body)
	}
	if code, body := s.do(t, http.MethodPost, path, s.bearer, said); code != http.StatusBadRequest || !strings.Contains(string(body), "INVALID_SAME_MACHINE") {
		t.Fatalf("said again: %d %s", code, body)
	}
}

// The desk's capacity (qits-5341): qits-system's service token and every reader may read it; a
// placement node is a row of its own, with its free memory; qits-system away without placement nodes
// is 503 CAPACITY_UNKNOWN.
func TestTheWorkspaceCapacity(t *testing.T) {
	s := start(t, "")
	s.env.WithNodes(t)
	s.env.PlaceOn(t, lt.NodeNas)
	s.env.System.Capacity = leases.Capacity{Held: 2, Queued: 1, Grantable: 3, Targets: []leases.TargetCapacity{
		{Name: lt.NodeLab, Held: 1, Grantable: 2}, {Name: lt.NodeNas, Held: 1, Grantable: 1, Detail: ""}}}
	const path = "/workspaces/api/capacity"
	for _, role := range []string{api.System, api.Agent, api.Desk, api.Admin} {
		code, body := s.do(t, http.MethodGet, path, s.idp.Mint(t, role), nil)
		want := `{"slotType":"WORKSPACE","memoryMb":6144,"grantable":2,"held":2,"queued":1,"targets":[` +
			`{"name":"lab","home":"lease","held":1,"grantable":2,"freeMb":null,"releaseReserveMb":null,"partitionMb":null,"detail":"not used for new workspaces while placement nodes are listed"},` +
			`{"name":"nas","home":"node","held":1,"grantable":2,"freeMb":16384,"releaseReserveMb":null,"partitionMb":null,"detail":""}]}`
		if code != http.StatusOK || strings.TrimSpace(string(body)) != want {
			t.Fatalf("%s: %d %s", role, code, body)
		}
	}
	if code, _ := s.do(t, http.MethodGet, path, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d", code)
	}
	s.env.PlaceOn(t)
	s.env.System.RefuseCapacity = true
	if code, body := s.do(t, http.MethodGet, path, s.bearer, nil); code != http.StatusServiceUnavailable || !strings.Contains(string(body), "CAPACITY_UNKNOWN") {
		t.Fatalf("qits-system away: %d %s", code, body)
	}
}

// A start no node has the space for (qits-5341) is 409 NO_SPACE_AVAILABLE over HTTP, whose message
// begins "no space available"; nothing is queued.
func TestAStartRefusedForSpaceIs409(t *testing.T) {
	s := start(t, "")
	nodes := s.env.WithNodes(t)
	s.env.PlaceOn(t, lt.NodeNas)
	nodes.NoSpace[lt.NodeNas] = 512
	s.slot(t, apigen.WorkspaceRuntimeStatusStopped.String(), nil, nil)
	code, body := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/ensure-container", s.bearer, nil)
	var got struct{ Code, Message string }
	if err := json.Unmarshal(body, &got); err != nil || code != http.StatusConflict || got.Code != "NO_SPACE_AVAILABLE" ||
		!strings.HasPrefix(got.Message, "no space available") {
		t.Fatalf("%d %s", code, body)
	}
}
