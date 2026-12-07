package workspaceapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-system-golib/leases"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/workspaceapi"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The ids the Java fixtures use.
var (
	leaseID  = uuid.MustParse("00000000-0000-4000-8000-000000000023")
	targetID = uuid.MustParse("00000000-0000-4000-8000-000000000020")
	agentID  = uuid.MustParse("00000000-0000-4000-8000-0000000000a1")
)

const entity = "contract-00000001-9"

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
	api.RegisterWith(mux, idp.Validator(), workspaceapi.Handlers(env.Service, nil), api.Tables...)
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

// The provider states of the golden masters this package answers.
var states = map[string]func(t *testing.T, s *server){
	"a-project-with-workspace-slots-hosting-agents": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeRunning, &leaseID, &targetID)
		s.env.Agent(t, agentID, w.ID, entity, true)
	},
	"a-workspace-slot-hosting-agents": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeRunning, &leaseID, &targetID)
		s.env.Agent(t, agentID, w.ID, entity, true)
	},
	"an-agent-whose-workspace-is-starting": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeProvisioning, &leaseID, &targetID)
		s.env.Agent(t, agentID, w.ID, entity, true)
		s.env.Service.Processes.Begin(w.ID)
	},
	"a-stopped-workspace-slot": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeStopped, nil, nil)
		s.env.Agent(t, agentID, w.ID, entity, false)
	},
	"a-workspace-slot-qits-system-cannot-be-asked-about": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeStopped, &leaseID, nil)
		s.env.Agent(t, agentID, w.ID, entity, false)
	},
	"a-workspace-slot-running-on-a-target": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeRunning, &leaseID, &targetID)
		s.env.Agent(t, agentID, w.ID, entity, false)
		s.env.System.Add(leases.Lease{ID: leaseID.String(), SlotType: leases.SlotWorkspace, OwnerApp: lifecycle.OwnerApp,
			OwnerRef: "1", State: leases.StateRunning, TargetID: targetID.String(), RequestedAt: time.Now()})
		s.env.System.Ending = -1
	},
	"an-agent-whose-workspace-daemon-is-not-connected": func(t *testing.T, s *server) {
		w := s.slot(t, store.RuntimeRunning, &leaseID, &targetID)
		s.env.Agent(t, agentID, w.ID, entity, true)
	},
}

type golden struct {
	States []struct {
		Slug       string            `json:"slug"`
		Params     map[string]string `json:"params"`
		Operations []struct {
			OperationID string            `json:"operationId"`
			Method      string            `json:"method"`
			Path        string            `json:"path"`
			Query       map[string]string `json:"query"`
			Body        json.RawMessage   `json:"body"`
			Status      int               `json:"status"`
			File        string            `json:"file"`
			Frozen      struct {
				IDs     []string `json:"ids"`
				Numbers []string `json:"numbers"`
			} `json:"frozen"`
		} `json:"operations"`
	} `json:"states"`
}

var param = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// TestGoldenMasters answers every recorded request of the Java service's
// golden masters for these routes (testdata/golden-masters, copied from
// qits-workspaces-service) with the same status and body: ids the Java
// recorder froze and instants compare as present or null.
func TestGoldenMasters(t *testing.T) {
	dir := filepath.Join("testdata", "golden-masters")
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index golden
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, state := range index.States {
		setup, ok := states[state.Slug]
		if !ok {
			t.Errorf("no setup for the state %s", state.Slug)
			continue
		}
		for _, op := range state.Operations {
			n++
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				systemURL := ""
				if strings.Contains(state.Slug, "cannot-be-asked") {
					systemURL = lt.DownURL(t)
				}
				s := start(t, systemURL)
				setup(t, s)
				expand := func(v string) string {
					return param.ReplaceAllStringFunc(v, func(m string) string { return state.Params[m[1:len(m)-1]] })
				}
				path := expand(op.Path)
				if len(op.Query) > 0 {
					var q []string
					for k, v := range op.Query {
						q = append(q, k+"="+expand(v))
					}
					path += "?" + strings.Join(q, "&")
				}
				var body []byte
				if len(op.Body) > 0 && string(op.Body) != "null" {
					body = op.Body
				}
				code, got := s.do(t, op.Method, path, s.bearer, body)
				if code != op.Status {
					t.Fatalf("%d, want %d: %s", code, op.Status, got)
				}
				want, err := os.ReadFile(filepath.Join(dir, op.File))
				if err != nil {
					t.Fatal(err)
				}
				frozen := append(op.Frozen.IDs, op.Frozen.Numbers...)
				g, w := normalise(t, got, frozen), normalise(t, want, frozen)
				if g != w {
					t.Fatalf("body\n%s\nwant\n%s", g, w)
				}
			})
		}
	}
	if n != 12 {
		t.Fatalf("%d recorded requests, want 12", n)
	}
}

var instant = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)

// normalise is the body as indented JSON with its key order, instants and the
// values at the frozen paths replaced by a marker (null stays null).
func normalise(t *testing.T, raw []byte, frozen []string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("no JSON: %s", raw)
	}
	for _, p := range frozen {
		v = freeze(v, strings.Split(strings.TrimPrefix(p, "$."), "."))
	}
	v = instants(v)
	// Keys in the order the answer has them: compare the raw key order too.
	order := keyOrder(raw)
	out, _ := json.MarshalIndent(v, "", "  ")
	return order + "\n" + string(out)
}

func freeze(v any, path []string) any {
	if len(path) == 0 {
		if v == nil {
			return nil
		}
		return "<frozen>"
	}
	key, all := strings.CutSuffix(path[0], "[*]")
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	child, ok := m[key]
	if !ok {
		return v
	}
	if all {
		list, ok := child.([]any)
		if !ok {
			return v
		}
		for i := range list {
			list[i] = freeze(list[i], path[1:])
		}
		return v
	}
	m[key] = freeze(child, path[1:])
	return v
}

func instants(v any) any {
	switch t := v.(type) {
	case string:
		if instant.MatchString(t) {
			return "<instant>"
		}
	case []any:
		for i := range t {
			t[i] = instants(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = instants(t[k])
		}
	}
	return v
}

// keyOrder is every object key of the body in the order it appears.
func keyOrder(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var keys []string
	var walk func() bool
	walk = func() bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		d, ok := tok.(json.Delim)
		if !ok {
			return true
		}
		for dec.More() {
			if d == '{' {
				k, err := dec.Token()
				if err != nil {
					return false
				}
				keys = append(keys, k.(string))
			}
			if !walk() {
				return false
			}
		}
		_, err = dec.Token()
		return err == nil
	}
	walk()
	return strings.Join(keys, ",")
}

// The built routes check roles as the table says: no bearer 401, a role the
// route does not name 403, and an admitted role reaches the handler.
func TestBuiltRoutesCheckTheirRoles(t *testing.T) {
	s := start(t, "")
	s.slot(t, store.RuntimeStopped, nil, nil)
	stranger := s.idp.Mint(t, "qits:ci-run")
	agent := s.idp.Mint(t, api.Agent)
	built := workspaceapi.Handlers(s.env.Service, nil)
	n := 0
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			if _, ok := built[r.Pattern()]; !ok {
				continue
			}
			n++
			path := strings.ReplaceAll(r.Path, "{id}", "1")
			if r.Path == "/workspaces/api/workspaces" {
				path += "?repositoryId=" + lt.RepoID
			}
			if code, _ := s.do(t, r.Method, path, "", nil); code != http.StatusUnauthorized {
				t.Errorf("%s with no bearer: %d", r.Pattern(), code)
			}
			if code, _ := s.do(t, r.Method, path, stranger, nil); code != http.StatusForbidden {
				t.Errorf("%s as a stranger: %d", r.Pattern(), code)
			}
			code, body := s.do(t, r.Method, path, agent, nil)
			admitted := false
			for _, role := range r.Roles {
				admitted = admitted || role == api.Agent
			}
			if admitted == (code == http.StatusForbidden) || code == http.StatusNotImplemented {
				t.Errorf("%s as an agent (admitted %v): %d %s", r.Pattern(), admitted, code, body)
			}
		}
	}
	if n != 8 {
		t.Fatalf("%d built routes, want 8", n)
	}
}

// A delivery desk acts only within its own project.
func TestTheDeskIsBoundToItsProject(t *testing.T) {
	s := start(t, "")
	s.slot(t, store.RuntimeStopped, nil, nil)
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
	s.env.Repos.Down = true
	if code, _ := s.do(t, http.MethodPost, "/workspaces/api/workspaces/1/stop-container", other, nil); code != http.StatusForbidden {
		t.Fatalf("a project that cannot be read: %d", code)
	}
}

// Bad ids and bodies are refused plainly.
func TestBadInput(t *testing.T) {
	s := start(t, "")
	s.slot(t, store.RuntimeStopped, nil, nil)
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
