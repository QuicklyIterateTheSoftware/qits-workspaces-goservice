package agentapi_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-workspaces-goservice/internal/api"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/apigen"
	"qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle"
	lt "qits.wohlben.eu/qits-workspaces-goservice/internal/lifecycle/lifecycletest"
)

const workersPath = "/workspaces/api/workers"

func startWorkers(t *testing.T) *server {
	s := start(t)
	s.svc.Settings.Workers = true
	s.items.repos = []lifecycle.Repository{{ID: wrapperRepo, Name: "qits-qits", MainBranch: "main"}}
	return s
}

func (s *server) platform() string {
	return s.idp.MintWith(s.t, map[string]any{"sub": "qits-projects"}, api.System)
}

func TestTheWorkersDoors(t *testing.T) {
	s := startWorkers(t)
	code, raw := s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go"}`))
	var w apigen.Worker
	if err := json.Unmarshal(raw, &w); err != nil || code != 200 || w.State != apigen.WorkerStateStarted || w.CreatedBy != "qits-projects" {
		t.Fatalf("%d %s", code, raw)
	}
	reader := s.idp.MintWith(t, map[string]any{"sub": "tok-1", "context_kind": "workspace"}, api.Agent)
	if code, raw = s.do(http.MethodGet, workersPath, reader, nil); code != 200 || !strings.Contains(string(raw), w.ID) || !strings.Contains(string(raw), `"enabled":true`) {
		t.Fatalf("%d %s", code, raw)
	}
	if code, raw = s.do(http.MethodPost, workersPath+"/"+w.ID+"/end", s.platform(), []byte(`{"reason":"ten items"}`)); code != 200 || !strings.Contains(string(raw), `"endingReason":"ten items"`) {
		t.Fatalf("%d %s", code, raw)
	}
	for path, want := range map[string]int{
		workersPath + "/00000000-0000-4000-8000-0000000000ee/end": 404,
		workersPath + "/worker-1/end":                             404,
	} {
		if code, raw = s.do(http.MethodPost, path, s.platform(), []byte(`{}`)); code != want {
			t.Errorf("%s: %d %s", path, code, raw)
		}
	}
	if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"`+strings.Repeat("x", 65537)+`"}`)); code != 400 {
		t.Errorf("a long prompt: %d %s", code, raw)
	}
	s.svc.Settings.Workers = false
	if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{}`)); code != 409 || !strings.Contains(string(raw), "WORKERS_OFF") {
		t.Errorf("switched off: %d %s", code, raw)
	}
	if code, raw = s.do(http.MethodPost, workersPath+"/"+w.ID+"/end", s.platform(), []byte(`{"force":true}`)); code != 200 {
		t.Errorf("a worker cannot be ended while they are off: %d %s", code, raw)
	}
}

func TestOnlyThePlatformsDeskHasWorkers(t *testing.T) {
	s := startWorkers(t)
	desk := func(project any) string {
		return s.idp.MintWith(t, map[string]any{"sub": "desk", "context_kind": "desk-delivery", "project": project}, api.Agent, api.Desk, api.DeskAdmin)
	}
	for name, c := range map[string]struct {
		bearer string
		want   int
	}{
		"the platform's desk":  {desk(lt.PlatformProjectID), 200},
		"a desk of no project": {desk(nil), 200},
		"a project's desk":     {desk(otherProjectID), 403},
	} {
		if code, raw := s.do(http.MethodPost, workersPath, c.bearer, []byte(`{}`)); code != c.want {
			t.Errorf("%s creates: %d %s", name, code, raw)
		}
	}
	_, raw := s.do(http.MethodGet, workersPath, s.platform(), nil)
	var all apigen.WorkerList
	if err := json.Unmarshal(raw, &all); err != nil || len(all.Workers) != 2 {
		t.Fatalf("%s", raw)
	}
	if code, raw := s.do(http.MethodPost, workersPath+"/"+all.Workers[0].ID+"/end", desk(otherProjectID), []byte(`{"force":true}`)); code != 403 {
		t.Errorf("a project's desk ends one: %d %s", code, raw)
	}
}
