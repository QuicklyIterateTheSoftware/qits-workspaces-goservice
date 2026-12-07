package waits_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/store"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/waits"
)

// The ids and fixtures of the Java provider states (ProviderStates).
const (
	gmAgentID         = "00000000-0000-4000-8000-0000000000a1"
	gmReleaseRequest  = "00000000-0000-4000-8000-0000000000c1"
	gmOpenWaitID      = "00000000-0000-4000-8000-0000000000b1"
	gmDeskWaitID      = "00000000-0000-4000-8000-0000000000b6"
	gmContractCaller  = "contract-caller"
	gmProjectAgent    = "tok-project-agent-qits-developer"
	gmProjectAgentPrj = "00000000-0000-4000-8000-000000000001"
	gmProjectWaitID   = "00000000-0000-4000-8000-0000000000bb"
	gmWorkID          = "00000000-0000-4000-8000-0000000000d2"
	gmWork            = "qits-123"
	gmProjectBearer   = "Bearer contract-project-agent-token"
)

// gmSetup seeds a state; the bearer of a request comes from its callerRole
// or its Authorization header.
type gmSetup func(t *testing.T, s *apiServer)

func gmAgent(t *testing.T, s *apiServer) {
	s.agent(t, uuid.MustParse(gmAgentID), lifecycletest.RepoID, gmContractCaller)
}

func gmProjectAgentState(open bool) gmSetup {
	return func(t *testing.T, s *apiServer) {
		s.items.add(waits.WorkItem{ID: gmWorkID, QualifiedID: gmWork, Archetype: "TICKET", ProjectID: gmProjectAgentPrj})
		if !open {
			return
		}
		sel := releaseRequestSelection(t, gmReleaseRequest)
		s.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(gmProjectWaitID), ProjectAgentSubject: ptr(gmProjectAgent),
			ProjectAgentProjectID: ptr(uuid.MustParse(gmProjectAgentPrj)), WorkID: ptr(uuid.MustParse(gmWorkID)),
			WorkQualifiedID: ptr(gmWork), WaiterSubject: ptr(gmProjectAgent), Label: "release-request " + gmReleaseRequest,
			Selection: &sel, EventName: ptr("ReleaseRequestStateChanged"), SubjectKind: ptr(waits.KindReleaseRequest),
			SubjectRef: ptr(gmReleaseRequest), TargetStates: ptr(`["FINALIZED"]`)})
	}
}

var gmStates = map[string]gmSetup{
	"an-agent-with-an-open-wait": func(t *testing.T, s *apiServer) {
		gmAgent(t, s)
		sel := releaseRequestSelection(t, gmReleaseRequest)
		s.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(gmOpenWaitID), AgentID: ptr(uuid.MustParse(gmAgentID)),
			Label: "release-request " + gmReleaseRequest, Selection: &sel, EventName: ptr("ReleaseRequestStateChanged")})
	},
	"an-agent-declaring-a-wait-on-a-release-request": gmAgent,
	"an-agent-declaring-a-wait-on-a-ci-run":          gmAgent,
	"an-agent-declaring-a-timer":                     gmAgent,
	"a-project-desk-with-an-open-wait": func(t *testing.T, s *apiServer) {
		sel := releaseRequestSelection(t, gmReleaseRequest)
		s.seedWait(t, store.InsertWaitParams{ID: uuid.MustParse(gmDeskWaitID), DeskProjectID: ptr(uuid.MustParse(lifecycletest.ProjectID)),
			WaiterSubject: ptr(gmContractCaller), Label: "release-request " + gmReleaseRequest, Selection: &sel,
			EventName: ptr("ReleaseRequestStateChanged")})
	},
	"a-project-agent-declaring-a-wait-for-a-work-item": gmProjectAgentState(false),
	"a-project-agent-with-an-open-wait":                gmProjectAgentState(true),
}

type gmIndex struct {
	States []struct {
		Slug       string            `json:"slug"`
		Params     map[string]string `json:"params"`
		Operations []struct {
			OperationID string            `json:"operationId"`
			Method      string            `json:"method"`
			Path        string            `json:"path"`
			Query       map[string]string `json:"query"`
			Headers     map[string]string `json:"headers"`
			Body        json.RawMessage   `json:"body"`
			CallerRole  string            `json:"callerRole"`
			Status      int               `json:"status"`
			File        string            `json:"file"`
			Frozen      struct {
				IDs []string `json:"ids"`
			} `json:"frozen"`
		} `json:"operations"`
	} `json:"states"`
}

var gmParam = regexp.MustCompile(`\{([A-Za-z]+)\}`)

// TestGoldenMasters answers every recorded request of the Java service's golden masters for the
// wait APIs (testdata/golden-masters, copied from qits-workspaces-service) with the same status
// and body: ids the Java recorder froze and instants compare as present or null.
func TestGoldenMasters(t *testing.T) {
	dir := filepath.Join("testdata", "golden-masters")
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index gmIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, state := range index.States {
		setup, ok := gmStates[state.Slug]
		if !ok {
			t.Errorf("no setup for the state %s", state.Slug)
			continue
		}
		for _, op := range state.Operations {
			n++
			t.Run(state.Slug+"/"+op.OperationID, func(t *testing.T) {
				s := startAPI(t)
				setup(t, s)
				fill := func(v string) string {
					return gmParam.ReplaceAllStringFunc(v, func(m string) string { return state.Params[m[1:len(m)-1]] })
				}
				path := fill(op.Path)
				if len(op.Query) > 0 {
					q := url.Values{}
					for k, v := range op.Query {
						q.Set(k, fill(v))
					}
					path += "?" + q.Encode()
				}
				var body []byte
				if len(op.Body) > 0 && string(op.Body) != "null" {
					body = []byte(fill(string(op.Body)))
				}
				bearer := s.bearer(t, "alice", nil, "qits:admin")
				switch {
				case fill(op.Headers["Authorization"]) == gmProjectBearer:
					bearer = s.bearer(t, gmProjectAgent, map[string]any{"context_kind": "project-agent", "project": gmProjectAgentPrj}, "qits:agent")
				case op.CallerRole != "":
					bearer = s.bearer(t, gmContractCaller, nil, op.CallerRole)
				}
				got := s.raw(t, op.Method, path, bearer, body, nil)
				if got.status != op.Status {
					t.Fatalf("%d, want %d: %s", got.status, op.Status, got.body)
				}
				if op.File == "" {
					if len(got.body) != 0 {
						t.Fatalf("a body: %s", got.body)
					}
					return
				}
				want, err := os.ReadFile(filepath.Join(dir, op.File))
				if err != nil {
					t.Fatal(err)
				}
				if g, w := gmNormalise(t, got.body, op.Frozen.IDs), gmNormalise(t, want, op.Frozen.IDs); g != w {
					t.Fatalf("body\n%s\nwant\n%s", g, w)
				}
			})
		}
	}
	if n != 12 {
		t.Fatalf("%d recorded requests, want 12", n)
	}
	_ = http.MethodGet
}

var gmInstant = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?(Z|[+-]\d{2}:\d{2})$`)

// gmNormalise is the body as indented JSON with its key order, instants and the values at the
// frozen paths replaced by a marker (null stays null).
func gmNormalise(t *testing.T, raw []byte, frozen []string) string {
	t.Helper()
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("no JSON: %s", raw)
	}
	for _, p := range frozen {
		v = gmFreeze(v, gmSegments(strings.TrimPrefix(p, "$.")))
	}
	v = gmInstants(v)
	out, _ := json.MarshalIndent(v, "", "  ")
	return gmKeyOrder(raw) + "\n" + string(out)
}

// gmSegments splits a JSONPath such as waits[*].selection.when[*][*].value.
func gmSegments(p string) []string {
	var out []string
	for _, part := range strings.Split(p, ".") {
		name, rest, _ := strings.Cut(part, "[")
		out = append(out, name)
		for rest != "" {
			out = append(out, "*")
			_, rest, _ = strings.Cut(rest, "[")
		}
	}
	return out
}

func gmFreeze(v any, path []string) any {
	if len(path) == 0 {
		if v == nil {
			return nil
		}
		return "<frozen>"
	}
	if path[0] == "*" {
		if list, ok := v.([]any); ok {
			for i := range list {
				list[i] = gmFreeze(list[i], path[1:])
			}
		}
		return v
	}
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	if child, ok := m[path[0]]; ok {
		m[path[0]] = gmFreeze(child, path[1:])
	}
	return v
}

func gmInstants(v any) any {
	switch t := v.(type) {
	case string:
		if gmInstant.MatchString(t) {
			return "<instant>"
		}
	case []any:
		for i := range t {
			t[i] = gmInstants(t[i])
		}
	case map[string]any:
		for k := range t {
			t[k] = gmInstants(t[k])
		}
	}
	return v
}

// gmKeyOrder is every object key of the body in the order it appears.
func gmKeyOrder(raw []byte) string {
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
