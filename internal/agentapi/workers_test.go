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
	for _, body := range []string{`{}`, `{"prompt":null}`, `{"prompt":"  "}`, `{"prompt":"go","requestKey":"` + strings.Repeat("x", 201) + `"}`} {
		if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(body)); code != 400 {
			t.Errorf("%.60s: %d %s", body, code, raw)
		}
	}
	for n, want := range map[string]int{"0": 400, "11": 400, "1.5": 400, `"2"`: 400, "null": 200, "1": 200, "2": 200} {
		if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go","workersPerWorkspace":`+n+`}`)); code != want {
			t.Errorf("%s workers in a workspace: %d %s", n, code, raw)
		}
	}
	for harness, want := range map[string]int{`"GEMINI"`: 400, "1": 400, "null": 200, `"AGY"`: 200} {
		if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go","harness":`+harness+`}`)); code != want {
			t.Errorf("the harness %s: %d %s", harness, code, raw)
		}
		if is := map[string]string{"null": "CLAUDE", `"AGY"`: "AGY"}[harness]; code == 200 && !strings.Contains(string(raw), `"harness":"`+is+`"`) {
			t.Errorf("the harness %s: %s", harness, raw)
		}
	}
	create := func(more string) (w apigen.Worker) {
		if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go"`+more+`}`)); code != 200 || json.Unmarshal(raw, &w) != nil {
			t.Fatalf("%d %s", code, raw)
		}
		return w
	}
	for range 2 { // the second finds a free place at the latest: beside the first
		if alone := create(""); alone.WorkspaceID != nil {
			t.Errorf("without the number it joined the workspace %d", *alone.WorkspaceID)
		}
	}
	if joined := create(`,"workersPerWorkspace":2`); joined.WorkspaceID == nil {
		t.Error("with 2 it joined none")
	}
	keyed := func() (w apigen.Worker) {
		if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go","requestKey":"queue-7"}`)); code != 200 || json.Unmarshal(raw, &w) != nil {
			t.Fatalf("%d %s", code, raw)
		}
		return w
	}
	if a, b := keyed(), keyed(); a.ID != b.ID {
		t.Errorf("a request sent again made a second worker: %s and %s", a.ID, b.ID)
	}
	s.svc.Settings.Workers = false
	if code, raw = s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go"}`)); code != 409 || !strings.Contains(string(raw), "WORKERS_OFF") {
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
		if code, raw := s.do(http.MethodPost, workersPath, c.bearer, []byte(`{"prompt":"go"}`)); code != c.want {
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

func TestWorkerMemoryEndpoints(t *testing.T) {
	s := startWorkers(t)
	s.svc.WorkerMemoryMb = 10240
	code, raw := s.do(http.MethodPost, workersPath, s.platform(), []byte(`{"prompt":"go"}`))
	var w apigen.Worker
	if err := json.Unmarshal(raw, &w); err != nil || code != 200 {
		t.Fatalf("%d %s", code, raw)
	}

	// Bind a token subject and an open standing claim to this worker.
	const workerSub = "worker-mem-sub"
	if _, err := s.svc.DB.Exec(t.Context(), `update agent_worktree set commissioned_token_subject = $1 where id = $2`, workerSub, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.DB.Exec(t.Context(),
		`insert into standing_agent_claim (id, agent_id, entity_id, qualified_id, archetype, title, claimed_by, claimed_at, entity_status)
		 values (gen_random_uuid(), $1, 'ent-5869', 'qits-5869', 'TICKET', 'mem', 'desk', now(), 'IMPLEMENTING')`, w.ID); err != nil {
		t.Fatal(err)
	}

	workerTok := s.idp.MintWith(t, map[string]any{"sub": workerSub, "context_kind": "workspace"}, api.Agent)
	otherAgentTok := s.idp.MintWith(t, map[string]any{"sub": "other-agent-sub", "context_kind": "project-agent"}, api.Agent)
	platformDesk := s.idp.MintWith(t, map[string]any{"sub": "desk", "context_kind": "desk-delivery", "project": lt.PlatformProjectID}, api.Agent, api.Desk, api.DeskAdmin)
	projectDesk := s.idp.MintWith(t, map[string]any{"sub": "proj-desk", "context_kind": "desk-delivery", "project": otherProjectID}, api.Agent, api.Desk, api.DeskAdmin)

	// Non-worker agent is refused 403 NOT_A_WORKER.
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/requests", otherAgentTok, []byte(`{"gb":8,"item":"qits-5869","reason":"suite"}`)); code != 403 || !strings.Contains(string(raw), "NOT_A_WORKER") {
		t.Fatalf("non-worker request: %d %s", code, raw)
	}

	// Live worker requests 12 GB (> 10 GB initial) -> 200 cappedToInitial=true.
	code, raw = s.do(http.MethodPost, workersPath+"/memory/requests", workerTok, []byte(`{"gb":12,"item":"qits-5869","reason":"suite"}`))
	var reqRes apigen.WorkerMemoryRequestResult
	if err := json.Unmarshal(raw, &reqRes); err != nil || code != 200 || !reqRes.CappedToInitial || reqRes.Request.RequestedMb != 10240 {
		t.Fatalf("worker request: %d %s", code, raw)
	}

	// Worker can inspect its own memory status without --worker.
	if code, raw = s.do(http.MethodGet, workersPath+"/memory/status", workerTok, nil); code != 200 || !strings.Contains(string(raw), w.Name) {
		t.Fatalf("worker status: %d %s", code, raw)
	}

	// List requests shows PENDING request.
	if code, raw = s.do(http.MethodGet, workersPath+"/memory/requests", platformDesk, nil); code != 200 || !strings.Contains(string(raw), reqRes.Request.ID) {
		t.Fatalf("list requests: %d %s", code, raw)
	}

	// Project's own desk cannot grant or refuse (403).
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/requests/"+reqRes.Request.ID+"/grant", projectDesk, []byte(`{"gb":8}`)); code != 403 {
		t.Fatalf("project desk grant: %d %s", code, raw)
	}
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/requests/"+reqRes.Request.ID+"/refuse", projectDesk, []byte(`{"reason":"no"}`)); code != 403 {
		t.Fatalf("project desk refuse: %d %s", code, raw)
	}

	// Platform desk granting > initial (12 GB > 10 GB) is refused 400 EXCEEDS_INITIAL_MEMORY.
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/requests/"+reqRes.Request.ID+"/grant", platformDesk, []byte(`{"gb":12}`)); code != 400 || !strings.Contains(string(raw), "EXCEEDS_INITIAL_MEMORY") {
		t.Fatalf("exceeds initial grant: %d %s", code, raw)
	}

	// Platform desk grants 8 GB -> 200.
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/requests/"+reqRes.Request.ID+"/grant", platformDesk, []byte(`{"gb":8,"reason":"ok"}`)); code != 200 || !strings.Contains(string(raw), `"grantedMb":8192`) {
		t.Fatalf("grant 8gb: %d %s", code, raw)
	}

	// Worker releases its grant -> 200 released=1.
	if code, raw = s.do(http.MethodPost, workersPath+"/memory/release", workerTok, []byte(`{"item":"qits-5869"}`)); code != 200 || !strings.Contains(string(raw), `"released":1`) {
		t.Fatalf("release: %d %s", code, raw)
	}
}
