package readapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/branches"
	bt "qits.wohlben.eu/qits-workspaces-goservice/internal/branches/branchestest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/gitmirror"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/readapi"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/testkit"
)

func TestMain(m *testing.M) {
	bt.IsolateGit()
	testkit.Main(m)
}

// The Java fixtures' repositories.
const (
	wrapperRepo = lt.RepoID                              // ...0013, invoices
	sweptRepo   = "00000000-0000-4000-8000-000000000016" // contract-service
	historyRepo = "00000000-0000-4000-8000-000000000019" // the history's repository
	otherProj   = "00000000-0000-4000-8000-0000000000ff" // a project no fixture repository is in
	agentA1     = "00000000-0000-4000-8000-0000000000a1" // the fixtures' agent
	imageVer    = "2026.101.120000"
)

type server struct {
	url   string
	pool  *db.Pool
	idp   *testkit.Idp
	admin string
	bares *bt.Bares
	repos *lt.Repos
	reads *readapi.Reads
}

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// start serves the read routes and the branch routes through the route
// table, as the service does.
func start(t *testing.T) *server {
	t.Helper()
	s := &server{pool: testkit.Database(t), idp: testkit.NewIdp(t), bares: &bt.Bares{},
		repos: &lt.Repos{Byid: map[string]lifecycle.Repository{
			wrapperRepo: {ID: wrapperRepo, Name: "invoices", ProjectID: lt.ProjectID, MainBranch: "master"},
			sweptRepo:   {ID: sweptRepo, Name: "contract-service", ProjectID: lt.ProjectID, MainBranch: "master"},
			historyRepo: {ID: historyRepo, Name: "history", ProjectID: lt.ProjectID, MainBranch: "main"},
		}}}
	s.reads = &readapi.Reads{DB: s.pool, Repositories: s.repos, ImageRepo: "registry.qits.example.test/qits/workspace",
		ImageVersion: imageVer, Log: discard()}
	b := &branches.Service{DB: s.pool, Mirrors: bt.Mirrors(t, s.bares), Repositories: s.repos, Bus: &testkit.Bus{},
		Identity: gitmirror.Identity{Name: "qits", Email: "qits@local"}, Log: discard()}
	handlers := readapi.Handlers(s.reads)
	maps.Copy(handlers, branches.Handlers(b))
	mux := http.NewServeMux()
	api.Register(mux, s.idp.Validator(), handlers, api.Tables...)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.admin = s.idp.MintWith(t, map[string]any{"preferred_username": "alice"}, api.Admin)
	return s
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

// row writes a workspace row with the given columns.
type row struct {
	repo, label, status, runtime string
	preamble, result             *string
	resolved                     bool
}

func (s *server) row(t *testing.T, r row) int64 {
	t.Helper()
	ctx := context.Background()
	w, err := store.New(s.pool).InsertSlot(ctx, store.InsertSlotParams{RepositoryID: r.repo})
	if err != nil {
		t.Fatal(err)
	}
	var resolved *time.Time
	if r.resolved {
		now := time.Now()
		resolved = &now
	}
	if r.runtime == "" {
		r.runtime = store.RuntimeStopped
	}
	if _, err := s.pool.Exec(ctx, `update workspace set workspace_id = $1, status = $2, runtime_status = $3,
		preamble = $4, result = $5, resolved_at = $6 where id = $7`,
		r.label, r.status, r.runtime, r.preamble, r.result, resolved, w.ID); err != nil {
		t.Fatal(err)
	}
	return w.ID
}

// agent writes an agent of a work item placed in a workspace row, in a
// state: ACTIVE, OBSOLETE (obsolete_at set) or REMOVED (removed_at set, and
// obsolete_at when obsoleteFirst).
type agent struct {
	id, workID, entity, branch, state, entityStatus string
	workspace                                       int64
	created                                         time.Time
	obsoleteFirst                                   bool
}

func (s *server) agent(t *testing.T, a agent) {
	t.Helper()
	ctx := context.Background()
	if a.id == "" {
		a.id = uuid.NewString()
	}
	if a.created.IsZero() {
		a.created = time.Now()
	}
	var status *string
	if a.entityStatus != "" {
		status = &a.entityStatus
	}
	if _, err := store.New(s.pool).InsertAgent(ctx, store.InsertAgentParams{ID: uuid.MustParse(a.id), RepositoryID: wrapperRepo,
		WorkID: a.workID, EntityID: &a.entity, WrapperBranch: a.branch, Harness: store.HarnessClaude, EntityStatus: status,
		CreatedAt: a.created}); err != nil {
		t.Fatal(err)
	}
	var ws *int64
	if a.workspace != 0 {
		ws = &a.workspace
	}
	q := `update agent_worktree set workspace_id = $1, state = $2::varchar,
		obsolete_at = case when $2::varchar = 'OBSOLETE' or $3::boolean then now() end,
		removed_at = case when $2::varchar = 'REMOVED' then now() end where id = $4`
	if _, err := s.pool.Exec(ctx, q, ws, a.state, a.obsoleteFirst, a.id); err != nil {
		t.Fatal(err)
	}
}

func ptr(s string) *string { return &s }

// The ids of the Java fixtures' work items.
const (
	bugID     = "00000000-0000-4000-8000-000000000001"
	epicID    = "00000000-0000-4000-8000-000000000005"
	featureID = "00000000-0000-4000-8000-000000000006"
	taskID    = "00000000-0000-4000-8000-000000000010"
	bugBranch = "ticket/invoice-totals-are-off-by-one-cent"
)

// boundToWorkItems is the Java state as agents: the bug ticket abandoned,
// integrated and open, and an open epic, feature and task.
func boundToWorkItems(t *testing.T, s *server) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, w := range []struct {
		workID, entity, branch, state, runtime string
	}{
		{bugID, "contract-00000001-9", bugBranch, store.AgentRemoved, store.RuntimeStopped},
		{bugID, "contract-00000001-9", bugBranch, store.AgentObsolete, store.RuntimeStopped},
		{epicID, "contract-00000001-1", "epic/export-invoices-for-the-accountants", store.AgentActive, store.RuntimeRunning},
		{featureID, "contract-00000001-5", "feature/pdf-export", store.AgentActive, store.RuntimeStopped},
		{taskID, "contract-00000001-4", "task/download-button-on-the-invoice-list", store.AgentActive, store.RuntimeRunning},
		{bugID, "contract-00000001-9", bugBranch, store.AgentActive, store.RuntimeRunning},
	} {
		label := regexp.MustCompile(`[^A-Za-z0-9_-]`).ReplaceAllString(w.branch, "-")
		id := s.row(t, row{repo: wrapperRepo, label: label, status: store.WorkspaceActive, runtime: w.runtime})
		s.agent(t, agent{workID: w.workID, entity: w.entity, branch: w.branch, state: w.state, workspace: id,
			created: base.Add(time.Duration(i) * time.Minute)})
	}
	// A hand-made workspace bound to nothing: in no list.
	s.row(t, row{repo: wrapperRepo, label: "hand-made", status: store.WorkspaceActive})
}

// The provider states of the golden masters this package answers.
var states = map[string]func(t *testing.T, s *server){
	"a-configured-workspace-image":                  func(*testing.T, *server) {},
	"a-project-with-workspaces-bound-to-work-items": boundToWorkItems,
	"a-work-item-with-no-workspaces":                func(*testing.T, *server) {},
	"no-work-item-has-an-open-workspace":            func(*testing.T, *server) {},
	"a-repository-with-workspace-history": func(t *testing.T, s *server) {
		s.row(t, row{repo: historyRepo, label: "ticket-invoice-totals-are-off-by-one-cent", status: store.WorkspaceIntegrated,
			preamble: ptr("Fix the rounding in the invoice totals."), result: ptr("Rounded each line before summing; integrated."),
			resolved: true})
	},
	"a-resolved-workspace-slot-with-an-archived-agent-session": func(t *testing.T, s *server) {
		s.row(t, row{repo: wrapperRepo, label: "ws-contract", status: store.WorkspaceAbandoned,
			result: ptr("Removed: its last agent was removed (qits-1152, D2)."), resolved: true})
	},
	"an-agent-owning-a-released-branch": func(t *testing.T, s *server) {
		id := s.row(t, row{repo: wrapperRepo, label: "ws-contract", status: store.WorkspaceActive, runtime: store.RuntimeQueued})
		s.agent(t, agent{id: agentA1, workID: bugID, entity: "contract-00000001-9", branch: "ticket/contract-00000001-9",
			state: store.AgentActive, entityStatus: "VERIFIED", workspace: id})
	},
	"repositories-with-merged-branches": func(t *testing.T, s *server) {
		s.bares.Register(sweptRepo, bt.Origin(t, "contract-service"))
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
				IDs            []string `json:"ids"`
				Strings        []string `json:"strings"`
				Numbers        []string `json:"numbers"`
				ListFilteredTo *string  `json:"listFilteredTo"`
			} `json:"frozen"`
		} `json:"operations"`
	} `json:"states"`
}

var param = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// TestGoldenMasters answers every recorded request of the Java service's
// golden masters for these routes (testdata/golden-masters, copied from
// qits-workspaces-service) with the same status and body: values the Java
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
				s := start(t)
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
					body = []byte(expand(string(op.Body)))
				}
				code, got := s.do(t, op.Method, path, s.admin, body)
				if code != op.Status {
					t.Fatalf("%d, want %d: %s", code, op.Status, got)
				}
				want, err := os.ReadFile(filepath.Join(dir, op.File))
				if err != nil {
					t.Fatal(err)
				}
				frozen := slices.Concat(op.Frozen.IDs, op.Frozen.Strings, op.Frozen.Numbers)
				var values []string
				for _, v := range state.Params {
					values = append(values, v)
				}
				g := normalise(t, got, frozen, op.Frozen.ListFilteredTo, values)
				w := normalise(t, want, frozen, op.Frozen.ListFilteredTo, values)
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

// normalise is the body as indented JSON with its key order, instants and
// the values at the frozen paths replaced by a marker (null stays null). A
// filtered list keeps only the entries that mention one of the state's
// params, as the Java recorder kept them.
func normalise(t *testing.T, raw []byte, frozen []string, filtered *string, params []string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("no JSON: %s", raw)
	}
	if filtered != nil {
		v = filterList(v, strings.TrimPrefix(*filtered, "$."), params)
	}
	for _, p := range frozen {
		v = freeze(v, strings.Split(strings.TrimPrefix(p, "$."), "."))
	}
	v = instants(v)
	out, _ := json.MarshalIndent(v, "", "  ")
	return keyOrder(raw) + "\n" + string(out)
}

func filterList(v any, key string, params []string) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	list, _ := m[key].([]any)
	kept := []any{}
	for _, e := range list {
		raw, _ := json.Marshal(e)
		if slices.ContainsFunc(params, func(p string) bool { return p != "" && strings.Contains(string(raw), p) }) {
			kept = append(kept, e)
		}
	}
	m[key] = kept
	return m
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

// --- the history (Java WorkspaceHistoryController) ---

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	v := map[string]any{}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("no JSON object: %s", raw)
	}
	return v
}

func TestTheHistoryListsARepositorysRowsNewestFirst(t *testing.T) {
	s := start(t)
	first := s.row(t, row{repo: historyRepo, label: "one", status: store.WorkspaceIntegrated, resolved: true})
	second := s.row(t, row{repo: historyRepo, label: "two", status: store.WorkspaceActive})
	s.row(t, row{repo: wrapperRepo, label: "elsewhere", status: store.WorkspaceActive})
	code, raw := s.do(t, "GET", "/workspaces/api/history?repositoryId="+historyRepo, s.admin, nil)
	entries := decode(t, raw)["entries"].([]any)
	if code != 200 || len(entries) != 2 {
		t.Fatalf("%d %s", code, raw)
	}
	ids := []float64{entries[0].(map[string]any)["workspace"].(map[string]any)["id"].(float64),
		entries[1].(map[string]any)["workspace"].(map[string]any)["id"].(float64)}
	if ids[0] != float64(second) || ids[1] != float64(first) {
		t.Fatalf("order %v", ids)
	}
	// No repository, or one too long to be an id, is an empty list.
	for _, q := range []string{"", "?repositoryId=" + strings.Repeat("x", 300)} {
		code, raw := s.do(t, "GET", "/workspaces/api/history"+q, s.admin, nil)
		if code != 200 || string(bytes.TrimSpace(raw)) != `{"entries":[]}` {
			t.Fatalf("%q: %d %s", q, code, raw)
		}
	}
}

func TestTheHistoryDetailCarriesTheEvents(t *testing.T) {
	s := start(t)
	id := s.row(t, row{repo: historyRepo, label: "one", status: store.WorkspaceActive})
	if _, err := s.pool.Exec(context.Background(), `insert into workspace_event (workspace_id_fk, type, branch, note, at)
		values ($1, 'CREATED', 'ticket/x', 'made', now())`, id); err != nil {
		t.Fatal(err)
	}
	code, raw := s.do(t, "GET", "/workspaces/api/history/1", s.admin, nil)
	events := decode(t, raw)["workspace"].(map[string]any)["events"].([]any)
	if code != 200 || len(events) != 1 {
		t.Fatalf("%d %s", code, raw)
	}
	e := events[0].(map[string]any)
	if e["type"] != "CREATED" || e["branch"] != "ticket/x" || e["note"] != "made" || e["commit"] != nil {
		t.Fatalf("event %v", e)
	}
}

func TestAnUnknownOrMalformedHistoryRowIsNotFound(t *testing.T) {
	s := start(t)
	for _, id := range []string{"7", "abc", "-1", "99999999999999999999"} {
		for _, method := range []string{"GET", "PATCH"} {
			code, raw := s.do(t, method, "/workspaces/api/history/"+id, s.admin, []byte(`{}`))
			if code != 404 || !strings.HasPrefix(decode(t, raw)["message"].(string), "Workspace not found: ") {
				t.Fatalf("%s %s: %d %s", method, id, code, raw)
			}
		}
	}
}

func TestPatchingTheHistoryLeavesAnAbsentFieldAlone(t *testing.T) {
	s := start(t)
	s.row(t, row{repo: historyRepo, label: "one", status: store.WorkspaceIntegrated, preamble: ptr("before"),
		result: ptr("kept"), resolved: true})
	code, raw := s.do(t, "PATCH", "/workspaces/api/history/1", s.admin, []byte(`{"preamble":"after","result":null}`))
	w := decode(t, raw)["workspace"].(map[string]any)
	if code != 200 || w["preamble"] != "after" || w["result"] != "kept" {
		t.Fatalf("%d %s", code, raw)
	}
	// An empty body changes nothing.
	code, raw = s.do(t, "PATCH", "/workspaces/api/history/1", s.admin, []byte{})
	if w := decode(t, raw)["workspace"].(map[string]any); code != 200 || w["preamble"] != "after" {
		t.Fatalf("%d %s", code, raw)
	}
	for name, body := range map[string][]byte{
		"not JSON":     []byte(`{"preamble":`),
		"a wrong type": []byte(`{"preamble":7}`),
	} {
		if code, raw := s.do(t, "PATCH", "/workspaces/api/history/1", s.admin, body); code != 400 {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	big := []byte(`{"preamble":"` + strings.Repeat("a", 2<<20) + `"}`)
	if code, _ := s.do(t, "PATCH", "/workspaces/api/history/1", s.admin, big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("a body over the cap: %d", code)
	}
}

// A desk edits only rows of its own project's repositories (DeskBinding).
func TestPatchingTheHistoryBindsTheDesk(t *testing.T) {
	s := start(t)
	s.row(t, row{repo: historyRepo, label: "one", status: store.WorkspaceActive})
	s.row(t, row{repo: "00000000-0000-4000-8000-0000000000ee", label: "unknown-repo", status: store.WorkspaceActive})
	own := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.Desk)
	other := s.idp.MintWith(t, map[string]any{"project": otherProj}, api.Desk)
	body := []byte(`{"result":"done"}`)
	if code, raw := s.do(t, "PATCH", "/workspaces/api/history/1", other, body); code != 403 ||
		decode(t, raw)["message"] != "The delivery desk may act only within its own project." {
		t.Fatalf("another project's desk: %d %s", code, raw)
	}
	if code, raw := s.do(t, "PATCH", "/workspaces/api/history/1", own, body); code != 200 {
		t.Fatalf("its own desk: %d %s", code, raw)
	}
	if code, _ := s.do(t, "PATCH", "/workspaces/api/history/2", own, body); code != 403 {
		t.Fatalf("a row of a repository no project knows: %d", code)
	}
	s.repos.Down = true
	if code, _ := s.do(t, "PATCH", "/workspaces/api/history/1", own, body); code != 403 {
		t.Fatalf("a registry that does not answer: %d", code)
	}
	if code, _ := s.do(t, "PATCH", "/workspaces/api/history/1", s.admin, body); code != 200 {
		t.Fatalf("a person, with the registry down: %d", code)
	}
	if code, _ := s.do(t, "PATCH", "/workspaces/api/history/1", s.idp.Mint(t, api.Agent), body); code != 403 {
		t.Fatalf("an agent: %d", code)
	}
}

// --- the workspaces of work items ---

func views(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range decode(t, raw)["entries"].([]any) {
		out = append(out, e.(map[string]any)["workspace"].(map[string]any))
	}
	return out
}

func TestAWorkItemsWorkspacesComeFromItsAgents(t *testing.T) {
	s := start(t)
	// REMOVED after OBSOLETE reads INTEGRATED; an agent never placed is left out.
	id := s.row(t, row{repo: wrapperRepo, label: "late", status: store.WorkspaceActive})
	s.agent(t, agent{workID: bugID, entity: "contract-00000001-9", branch: bugBranch, state: store.AgentRemoved,
		workspace: id, obsoleteFirst: true, created: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	s.agent(t, agent{workID: bugID, entity: "contract-00000001-9", branch: bugBranch, state: store.AgentRemoved})
	// Written before the fixture's ACTIVE agent: one work item has one ACTIVE agent.
	boundToWorkItems(t, s)
	for _, ref := range []string{bugID, "contract-00000001-9"} {
		code, raw := s.do(t, "GET", "/workspaces/api/work/"+ref+"/workspaces", s.admin, nil)
		got := views(t, raw)
		var statuses []string
		for _, v := range got {
			statuses = append(statuses, v["status"].(string))
		}
		if code != 200 || !slices.Equal(statuses, []string{"INTEGRATED", "ACTIVE", "INTEGRATED", "ABANDONED"}) {
			t.Fatalf("%s: %d %v", ref, code, statuses)
		}
		if got[1]["resolvedAt"] != nil || got[0]["resolvedAt"] == nil || got[1]["runtimeStatus"] != "RUNNING" ||
			got[1]["branch"] != bugBranch || got[1]["qualifiedId"] != "contract-00000001-9" {
			t.Fatalf("%s: %v", ref, got)
		}
	}
	// A reference too long to be an id names nothing.
	if code, raw := s.do(t, "GET", "/workspaces/api/work/"+strings.Repeat("x", 300)+"/workspaces", s.admin, nil); code != 200 ||
		len(views(t, raw)) != 0 {
		t.Fatalf("a long reference: %d %s", code, raw)
	}
}

func TestTheOpenWorkspacesAreTheActiveAgentsOldestFirst(t *testing.T) {
	s := start(t)
	boundToWorkItems(t, s)
	code, raw := s.do(t, "GET", "/workspaces/api/work/workspaces", s.idp.Mint(t, api.System), nil)
	var ids []string
	for _, v := range views(t, raw) {
		ids = append(ids, v["workId"].(string))
	}
	if code != 200 || !slices.Equal(ids, []string{epicID, featureID, taskID, bugID}) {
		t.Fatalf("%d %v", code, ids)
	}
}

// --- the pins (Java PinsControllerTest) ---

func TestTheLaunchImageAnswersRegistryRelative(t *testing.T) {
	s := start(t)
	code, raw := s.do(t, "GET", "/workspaces/api/pins", s.idp.Mint(t, api.Agent), nil)
	if code != 200 {
		t.Fatalf("%d %s", code, raw)
	}
	var got struct {
		GeneratedAt time.Time           `json:"generatedAt"`
		Pins        []readapi.LaunchPin `json:"pins"`
	}
	_ = json.Unmarshal(raw, &got)
	want := []readapi.LaunchPin{{Image: "qits/workspace", Version: imageVer, Launches: "workspace"}}
	if !slices.Equal(got.Pins, want) || time.Since(got.GeneratedAt) > time.Minute {
		t.Fatalf("%s", raw)
	}
}

func TestABlankVersionOmitsTheRowAndAnEmptyAnswerIsValid(t *testing.T) {
	s := start(t)
	s.reads.ImageVersion = "  "
	code, raw := s.do(t, "GET", "/workspaces/api/pins", s.admin, nil)
	if code != 200 || !strings.Contains(string(raw), `"pins":[]`) {
		t.Fatalf("%d %s", code, raw)
	}
}

func TestOnlyALeadingHostSegmentIsStripped(t *testing.T) {
	for in, want := range map[string]string{
		"registry.qits.example.test/qits/workspace": "qits/workspace",
		"localhost:5000/qits/workspace":             "qits/workspace",
		"qits/workspace":                            "qits/workspace",
		"workspace":                                 "workspace",
		"qits/registry.example/workspace":           "qits/registry.example/workspace",
	} {
		if got := readapi.RegistryRelative(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

// --- roles ---

// The read routes check roles as the table says: no bearer 401, a role the
// route does not name 403, and an admitted role reaches the handler.
func TestTheReadRoutesCheckTheirRoles(t *testing.T) {
	s := start(t)
	s.row(t, row{repo: historyRepo, label: "one", status: store.WorkspaceActive})
	stranger := s.idp.Mint(t, "qits:ci-run")
	built := readapi.Handlers(s.reads)
	n := 0
	for _, table := range api.Tables {
		for _, r := range table.Routes {
			if _, ok := built[r.Pattern()]; !ok {
				continue
			}
			n++
			path := strings.NewReplacer("{id}", "1", "{workRef}", bugID).Replace(r.Path)
			body := []byte(`{}`)
			if code, _ := s.do(t, r.Method, path, "", body); code != 401 {
				t.Fatalf("%s without a bearer: %d", r.Pattern(), code)
			}
			if code, _ := s.do(t, r.Method, path, stranger, body); code != 403 {
				t.Fatalf("%s with a stranger: %d", r.Pattern(), code)
			}
			for _, role := range r.Roles {
				bearer := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, role)
				if code, raw := s.do(t, r.Method, path, bearer, body); code != 200 {
					t.Fatalf("%s as %s: %d %s", r.Pattern(), role, code, raw)
				}
			}
		}
	}
	if n != len(built) {
		t.Fatalf("%d routes checked, %d built", n, len(built))
	}
}

// A desk reads the history and the work-item workspaces of its own project
// only.
func TestTheReadsBindTheDesk(t *testing.T) {
	s := start(t)
	other := "00000000-0000-4000-8000-0000000000ee"
	s.repos.Byid[other] = lifecycle.Repository{ID: other, Name: "elsewhere", ProjectID: otherProj, MainBranch: "main"}
	s.row(t, row{repo: historyRepo, label: "mine", status: store.WorkspaceActive})
	theirs := s.row(t, row{repo: other, label: "theirs", status: store.WorkspaceActive})
	s.agent(t, agent{workID: bugID, entity: "contract-00000001-9", branch: bugBranch, state: store.AgentActive, workspace: theirs})
	if _, err := s.pool.Exec(context.Background(), "update agent_worktree set repository_id = $1", other); err != nil {
		t.Fatal(err)
	}
	desk := s.idp.MintWith(t, map[string]any{"project": lt.ProjectID}, api.DeskAdmin)
	for _, c := range []struct {
		path string
		code int
	}{
		{"/workspaces/api/history?repositoryId=" + historyRepo, 200},
		{"/workspaces/api/history?repositoryId=" + other, 403},
		{"/workspaces/api/history?repositoryId=00000000-0000-4000-8000-000000000099", 403},
		{"/workspaces/api/history/1", 200},
		{"/workspaces/api/history/2", 403},
	} {
		if code, raw := s.do(t, "GET", c.path, desk, nil); code != c.code {
			t.Fatalf("%s: %d %s", c.path, code, raw)
		}
	}
	for _, path := range []string{"/workspaces/api/work/workspaces", "/workspaces/api/work/" + bugID + "/workspaces"} {
		if code, raw := s.do(t, "GET", path, desk, nil); code != 200 || len(views(t, raw)) != 0 {
			t.Fatalf("a desk sees another project's agent on %s: %s", path, raw)
		}
		if code, raw := s.do(t, "GET", path, s.admin, nil); code != 200 || len(views(t, raw)) != 1 {
			t.Fatalf("a person on %s: %s", path, raw)
		}
	}
}
